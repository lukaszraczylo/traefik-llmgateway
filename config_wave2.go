package traefikllmgateway

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"path"
	"strings"
	"time"
)

const (
	defaultRequestIDHeader = "X-Request-Id"
	requestIDHeaderOff     = "off"
	defaultBodyReadTimeout = 5 * time.Minute
	defaultPingInterval    = 15 * time.Second
)

// credentialHeaders must never reach a request log.
var credentialHeaders = map[string]bool{
	"Authorization":       true,
	"Proxy-Authorization": true,
	"Cookie":              true,
	"Set-Cookie":          true,
	"X-Api-Key":           true,
	"X-Goog-Api-Key":      true,
}

// RequestLogConfig controls the per-request log line.
type RequestLogConfig struct {
	Enabled *bool    `json:"enabled,omitempty"`
	Headers []string `json:"headers,omitempty"`
	// Router adds routing facts and hashes to the line of a routed request.
	Router bool `json:"router,omitempty"`
}

// MessagesConfig controls the Anthropic-style /v1/messages route.
type MessagesConfig struct {
	CountTokens  *bool  `json:"countTokens,omitempty"`
	PingInterval string `json:"pingInterval,omitempty"`
}

// APIKeyConfig is one entry of UserConfig.APIKeys.
type APIKeyConfig struct {
	Key       string `json:"key"`
	ExpiresAt string `json:"expiresAt,omitempty"`
}

func (c *RequestLogConfig) enabled() bool {
	return c == nil || c.Enabled == nil || *c.Enabled
}

func (c *RequestLogConfig) router() bool {
	return c != nil && c.Router
}

func (c *RequestLogConfig) headers() []string {
	if c == nil {
		return nil
	}
	return c.Headers
}

func (m *MessagesConfig) countTokensEnabled() bool {
	return m == nil || m.CountTokens == nil || *m.CountTokens
}

// pingInterval returns 0 when pings are off.
func (m *MessagesConfig) pingInterval() (time.Duration, error) {
	if m == nil {
		return defaultPingInterval, nil
	}
	return optionalDuration("messages.pingInterval", m.PingInterval, defaultPingInterval)
}

// requestIDHeader returns "" when the request id header is off.
func (c *Config) requestIDHeader() string {
	switch {
	case c.RequestIDHeader == "":
		return defaultRequestIDHeader
	case strings.EqualFold(c.RequestIDHeader, requestIDHeaderOff):
		return ""
	default:
		return c.RequestIDHeader
	}
}

// maxTotalDuration returns 0 when there is no deadline.
func (c *Config) maxTotalDuration() (time.Duration, error) {
	return optionalDuration("maxTotalDuration", c.MaxTotalDuration, 0)
}

// slowAfter returns 0 when a limit write is waited for without a bound.
func (c *RedisConfig) slowAfter() (time.Duration, error) {
	return optionalDuration("redis.slowAfter", c.SlowAfter, defaultStoreSlowAfter)
}

// bodyReadTimeout returns 0 when there is no timeout.
func (c *Config) bodyReadTimeout() (time.Duration, error) {
	return optionalDuration("bodyReadTimeout", c.BodyReadTimeout, defaultBodyReadTimeout)
}

// bodySlotsPerUser returns one user's share of globalSlots body-admission slots. Unset, a pool
// below minBodyAdmissionCap has no share: half of a few slots would refuse parallel uploads that
// one busy user sends today.
func (c *Config) bodySlotsPerUser(globalSlots int) int {
	// Yaegi v0.16.1 has no min or max builtin.
	slots := c.MaxBodySlotsPerUser
	if slots <= 0 {
		slots = globalSlots
		if globalSlots >= minBodyAdmissionCap {
			slots = globalSlots / 2
		}
	}
	if slots > globalSlots {
		slots = globalSlots
	}
	return slots
}

func (c *Config) geminiKeyHeaders() bool {
	return c.GeminiKeyHeaders == nil || *c.GeminiKeyHeaders
}

// cacheWrite1hPerM falls back to the rate that a cache write has without it.
func (p *ModelPricing) cacheWrite1hPerM() float64 {
	switch {
	case p.CacheWrite1hPerM != nil:
		return *p.CacheWrite1hPerM
	case p.CacheWritePerM != nil:
		return *p.CacheWritePerM
	default:
		return p.InputPerM
	}
}

// resolvedHeaders returns the target's headers under canonical names with
// env: and file: values resolved. Errors never contain a value.
func (t *TargetConfig) resolvedHeaders() (map[string]string, error) {
	if t == nil || len(t.Headers) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(t.Headers))
	for _, name := range sortedKeys(t.Headers) {
		// An invalid name is not echoed: it can be a whole "Name: secret" line.
		if !isHeaderName(name) {
			return nil, errors.New("headers: a key is not a valid HTTP header name; use the name alone as the key and put the value in the value")
		}
		canonical := http.CanonicalHeaderKey(name)
		if _, dup := out[canonical]; dup {
			return nil, fmt.Errorf("headers: %q is set twice; keep one spelling", canonical)
		}
		value, err := resolveSecret(t.Headers[name])
		if err != nil {
			return nil, fmt.Errorf("headers %q: %w", canonical, err)
		}
		if value == "" || strings.ContainsAny(value, "\r\n\x00") {
			return nil, fmt.Errorf("headers %q: the value is empty or has a line break; set a single-line value or remove the header", canonical)
		}
		out[canonical] = value
	}
	return out, nil
}

// mcpToolGlobs returns the tool globs for server. restricted false means all
// tools are allowed.
func (g *GroupConfig) mcpToolGlobs(server string) (globs []string, restricted bool) {
	if g == nil {
		return nil, false
	}
	globs, restricted = g.MCPTools[server]
	return globs, restricted
}

// expiry returns the zero time for a key that does not expire.
func (k *APIKeyConfig) expiry() (time.Time, error) {
	if k == nil || k.ExpiresAt == "" {
		return time.Time{}, nil
	}
	at, err := time.Parse(time.RFC3339, k.ExpiresAt)
	if err != nil {
		// The value is not echoed: a key can land in this field by mistake.
		return time.Time{}, errors.New("expiresAt: not an RFC3339 time; use a form like \"2027-01-31T00:00:00Z\" or remove it")
	}
	return at, nil
}

// optionalDuration parses a duration key: empty gives def, "0" gives 0.
func optionalDuration(key, value string, def time.Duration) (time.Duration, error) {
	if value == "" {
		return def, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("llmgateway: %s: invalid duration %q; use a Go duration such as \"30s\", or \"0\" to disable", key, value)
	}
	return d, nil
}

// isHeaderName reports whether s is an RFC 9110 token.
func isHeaderName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !isAlnum && !strings.ContainsRune("!#$%&'*+-.^_`|~", r) {
			return false
		}
	}
	return true
}

// validateWave2Config checks the keys whose types this file declares or extends.
func validateWave2Config(c *Config) error {
	for _, name := range c.RequestLog.headers() {
		if !isHeaderName(name) {
			return errors.New("llmgateway: requestLog.headers: an entry is not a valid HTTP header name; list header names only")
		}
		if credentialHeaders[http.CanonicalHeaderKey(name)] {
			return fmt.Errorf("llmgateway: requestLog.headers: %q carries a credential; remove it from the list", name)
		}
	}
	if h := c.requestIDHeader(); h != "" && (!isHeaderName(h) || credentialHeaders[http.CanonicalHeaderKey(h)]) {
		return fmt.Errorf("llmgateway: requestIdHeader: use a header name that carries no credential, or %q to disable", requestIDHeaderOff)
	}
	if _, err := c.maxTotalDuration(); err != nil {
		return err
	}
	if _, err := c.bodyReadTimeout(); err != nil {
		return err
	}
	if c.Redis != nil {
		if _, err := c.Redis.slowAfter(); err != nil {
			return err
		}
	}
	if c.MaxBodySlotsPerUser < 0 {
		return errors.New("llmgateway: maxBodySlotsPerUser must not be negative; use 0 for the default")
	}
	if _, err := c.Messages.pingInterval(); err != nil {
		return err
	}
	for name, target := range c.MCPServers {
		if _, err := target.resolvedHeaders(); err != nil {
			return fmt.Errorf("llmgateway: mcpServers %q: %w", name, err)
		}
	}
	if err := validateMCPTools(c); err != nil {
		return err
	}
	if err := validateAPIKeys(c.Users); err != nil {
		return err
	}
	for model, p := range c.Pricing {
		// A nil entry is validatePricing's to report.
		if p == nil || p.CacheWrite1hPerM == nil {
			continue
		}
		v := p.cacheWrite1hPerM()
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return fmt.Errorf("llmgateway: pricing %q: cacheWrite1hPerM must be a finite number, 0 or more", model)
		}
		fiveMinute := p.InputPerM
		if p.CacheWritePerM != nil {
			fiveMinute = *p.CacheWritePerM
		}
		if v < fiveMinute {
			return fmt.Errorf("llmgateway: pricing %q: cacheWrite1hPerM must not be below the five-minute price (cacheWritePerM, else inputPerM)", model)
		}
	}
	return nil
}

func validateMCPTools(c *Config) error {
	for groupName, group := range c.Groups {
		if group == nil {
			continue
		}
		for server := range group.MCPTools {
			if c.MCPServers[server] == nil {
				return fmt.Errorf("llmgateway: groups %q: mcpTools %q is not a configured mcpServers entry; fix the name or remove it", groupName, server)
			}
			globs, _ := group.mcpToolGlobs(server)
			if len(globs) == 0 {
				return fmt.Errorf("llmgateway: groups %q: mcpTools %q has no patterns; list tool patterns, or remove the server to allow all tools", groupName, server)
			}
			for _, glob := range globs {
				if _, err := path.Match(glob, ""); err != nil || glob == "" {
					return fmt.Errorf("llmgateway: groups %q: mcpTools %q: invalid pattern %q; use a tool name or a glob such as \"read_*\"", groupName, server, glob)
				}
			}
		}
	}
	return nil
}

func validateAPIKeys(users *UsersConfig) error {
	if users == nil {
		return nil
	}
	for _, u := range users.Inline {
		if u == nil || len(u.APIKeys) == 0 {
			continue
		}
		if u.OIDCIdentity != "" {
			return fmt.Errorf("llmgateway: user %q: an oidcIdentity entry must not set apiKeys; remove apiKeys", u.Name)
		}
		for i, k := range u.APIKeys {
			if k == nil || k.Key == "" {
				return fmt.Errorf("llmgateway: user %q: apiKeys[%d].key is empty; set a key or remove the entry", u.Name, i)
			}
			if _, err := resolveSecret(k.Key); err != nil {
				return fmt.Errorf("llmgateway: user %q: apiKeys[%d].key: %w", u.Name, i, err)
			}
			if _, err := k.expiry(); err != nil {
				return fmt.Errorf("llmgateway: user %q: apiKeys[%d].%w", u.Name, i, err)
			}
		}
	}
	return nil
}
