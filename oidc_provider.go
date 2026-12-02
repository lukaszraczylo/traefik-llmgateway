package traefikllmgateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// oidcMaxBody caps every IdP response the gateway reads.
	oidcMaxBody = 1 << 20
	// oidcHTTPTimeout bounds one IdP round trip on the request path.
	oidcHTTPTimeout = 5 * time.Second
	// oidcKidRefetchAfter throttles JWKS refetches triggered by an unknown
	// kid, so forged kids cannot turn every request into an IdP call.
	oidcKidRefetchAfter = 60 * time.Second
	// oidcFetchRetryAfter holds a failed discovery or JWKS fetch error, so
	// an IdP outage does not turn every request into a new IdP call.
	oidcFetchRetryAfter = 5 * time.Second
)

// oidcDiscovery is the subset of the OpenID Provider Metadata the gateway uses.
type oidcDiscovery struct {
	Issuer           string `json:"issuer"`
	JWKSURI          string `json:"jwks_uri"`
	UserinfoEndpoint string `json:"userinfo_endpoint"`
}

// oidcProvider fetches and caches the issuer's discovery document and keys.
type oidcProvider struct {
	fetchedAt time.Time
	failedAt  time.Time
	client    *http.Client
	now       func() time.Time
	settings  *oidcSettings
	disc      *oidcDiscovery
	keys      *jwkSet
	failErr   error
	stateMu   sync.RWMutex
	fetchMu   sync.Mutex
}

func newOIDCProvider(s *oidcSettings, client *http.Client, now func() time.Time) *oidcProvider {
	return &oidcProvider{settings: s, client: client, now: now}
}

// keysFor returns the issuer's signing keys, fetching them when none are
// cached, when they are older than jwksRefresh, or when kid is unknown and
// the last fetch is older than oidcKidRefetchAfter. A failed refresh keeps
// serving the last good keys.
func (p *oidcProvider) keysFor(ctx context.Context, kid string) (*jwkSet, error) {
	if keys, ok := p.cachedKeys(kid); ok {
		return keys, nil
	}
	p.fetchMu.Lock()
	defer p.fetchMu.Unlock()
	if keys, ok := p.cachedKeys(kid); ok {
		return keys, nil
	}
	p.stateMu.RLock()
	keys, failedAt, failErr := p.keys, p.failedAt, p.failErr
	p.stateMu.RUnlock()
	if failErr != nil && p.now().Sub(failedAt) < oidcFetchRetryAfter {
		if keys != nil {
			return keys, nil
		}
		return nil, failErr
	}

	fresh, err := p.fetchKeys(ctx)
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if err != nil {
		p.failedAt, p.failErr = p.now(), err
		if p.keys != nil {
			return p.keys, nil
		}
		return nil, err
	}
	p.keys, p.fetchedAt, p.failErr = fresh, p.now(), nil
	return fresh, nil
}

// cachedKeys reports the cached keys when no fetch is due for kid.
func (p *oidcProvider) cachedKeys(kid string) (*jwkSet, bool) {
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	if p.keys == nil {
		return nil, false
	}
	age := p.now().Sub(p.fetchedAt)
	if age >= p.settings.jwksRefresh {
		return nil, false
	}
	if _, err := p.keys.lookup(kid); err != nil && age >= oidcKidRefetchAfter {
		return nil, false
	}
	return p.keys, true
}

func (p *oidcProvider) fetchKeys(ctx context.Context) (*jwkSet, error) {
	disc, err := p.discovery(ctx)
	if err != nil {
		return nil, err
	}
	body, err := p.get(ctx, disc.JWKSURI, "")
	if err != nil {
		return nil, fmt.Errorf("oidc: jwks: %w", err)
	}
	return parseJWKS(body)
}

// discovery returns the cached discovery document, fetching it once. The
// caller holds fetchMu.
func (p *oidcProvider) discovery(ctx context.Context) (*oidcDiscovery, error) {
	p.stateMu.RLock()
	disc := p.disc
	p.stateMu.RUnlock()
	if disc != nil {
		return disc, nil
	}
	url := strings.TrimSuffix(p.settings.issuer, "/") + "/.well-known/openid-configuration"
	body, err := p.get(ctx, url, "")
	if err != nil {
		return nil, fmt.Errorf("oidc: discovery: %w", err)
	}
	var doc oidcDiscovery
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("oidc: discovery: %w", err)
	}
	// OpenID Connect Discovery 1.0 §4.3: the document's issuer must equal
	// the configured issuer exactly.
	if doc.Issuer != p.settings.issuer {
		return nil, fmt.Errorf("oidc: discovery issuer %q does not match configured issuer %q", doc.Issuer, p.settings.issuer)
	}
	if doc.JWKSURI == "" {
		return nil, errors.New("oidc: discovery has no jwks_uri")
	}
	p.stateMu.Lock()
	p.disc = &doc
	p.stateMu.Unlock()
	return &doc, nil
}

// userinfo resolves an opaque token's claims at the IdP userinfo endpoint.
func (p *oidcProvider) userinfo(ctx context.Context, token string) (map[string]any, error) {
	p.fetchMu.Lock()
	disc, err := p.discovery(ctx)
	p.fetchMu.Unlock()
	if err != nil {
		return nil, err
	}
	if disc.UserinfoEndpoint == "" {
		return nil, errors.New("oidc: discovery has no userinfo_endpoint")
	}
	body, err := p.get(ctx, disc.UserinfoEndpoint, token)
	if err != nil {
		return nil, fmt.Errorf("oidc: userinfo: %w", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(body, &claims); err != nil {
		return nil, fmt.Errorf("oidc: userinfo: %w", err)
	}
	return claims, nil
}

func (p *oidcProvider) get(ctx context.Context, url, bearer string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }() // read-only response; a close error changes nothing
	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcMaxBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > oidcMaxBody {
		return nil, fmt.Errorf("response too large (over %d bytes)", oidcMaxBody)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	return body, nil
}
