package traefikllmgateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func opaqueFixture(t *testing.T) *authFixture {
	t.Helper()
	fx := newAuthFixture(t, func(s *oidcSettings) { s.userinfo = true })
	fx.idp.userinfo.Store(map[string]any{"email": "carol@x.com", "email_verified": true, "groups": []any{"llm-users"}})
	return fx
}

func TestAuthenticate_CanceledCallerDoesNotPoisonFetch(t *testing.T) {
	fx := newAuthFixture(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, st, reason := fx.auth.authenticate(ctx, fx.token(t, nil), nil); st != authOK {
		t.Fatalf("a caller's cancel must not fail the shared key fetch: %v %q", st, reason)
	}
	other := fx.token(t, func(c map[string]any) { c["email"] = "bob@x.com" })
	if _, st, reason := fx.run(t, other, nil); st != authOK {
		t.Fatalf("next caller: %v %q", st, reason)
	}
}

func TestProvider_FetchDeadlineCoversDiscoveryAndJWKS(t *testing.T) {
	f := newFakeIDP(t)
	p := newTestProvider(f, newFakeClock())
	p.timeout = 300 * time.Millisecond
	f.delay.Store(int64(200 * time.Millisecond))
	if _, err := p.keysFor("rsa"); err == nil {
		t.Fatal("discovery plus JWKS took 400ms against a 300ms deadline; want an error")
	}
}

func TestAuthenticate_UserinfoOutageNotCached(t *testing.T) {
	fx := opaqueFixture(t)
	fx.idp.userinfoStatus.Store(http.StatusServiceUnavailable)
	if _, st, reason := fx.run(t, "opaque-token-1", nil); st != authUnauthorized || reason != oidcReasonIDPUnavailable {
		t.Fatalf("outage: %v %q", st, reason)
	}
	fx.idp.userinfoStatus.Store(0)
	if _, st, reason := fx.run(t, "opaque-token-1", nil); st != authOK {
		t.Fatalf("an IdP outage must not be cached: %v %q", st, reason)
	}
}

func TestAuthenticate_UserinfoRejectionCached(t *testing.T) {
	fx := opaqueFixture(t)
	fx.idp.userinfo.Store(map[string]any(nil))
	for i := 0; i < 2; i++ {
		if _, st, reason := fx.run(t, "opaque-bad", nil); st != authUnauthorized || reason != oidcReasonUserinfo {
			t.Fatalf("call %d: %v %q", i, st, reason)
		}
	}
	if n := fx.idp.userinfoHits.Load(); n != 1 {
		t.Fatalf("userinfo hits = %d, want 1: an IdP 401 is cached", n)
	}
}

func TestProvider_UserinfoInFlightCap(t *testing.T) {
	f := newFakeIDP(t)
	p := newTestProvider(f, newFakeClock())
	p.queueWait = 20 * time.Millisecond
	for i := 0; i < cap(p.userinfoSlots); i++ {
		p.userinfoSlots <- struct{}{}
	}
	if _, err := p.userinfo(context.Background(), "opaque"); !errors.Is(err, errIDPBusy) {
		t.Fatalf("err = %v, want errIDPBusy", err)
	}
	if n := f.userinfoHits.Load(); n != 0 {
		t.Fatalf("userinfo hits = %d, want 0", n)
	}
}

func TestProvider_DiscoveryBackoffOnUserinfoPath(t *testing.T) {
	f := newFakeIDP(t)
	f.failDiscovery.Store(true)
	p := newTestProvider(f, newFakeClock())
	for i := 0; i < 3; i++ {
		if _, err := p.userinfo(context.Background(), "opaque"); err == nil {
			t.Fatal("want error")
		}
	}
	if n := f.discoveryHits.Load(); n != 1 {
		t.Fatalf("discovery hits = %d, want 1 inside the retry window", n)
	}
}

func TestAuthenticate_RejectionsDoNotEvictVerdicts(t *testing.T) {
	fx := newAuthFixture(t, func(s *oidcSettings) { s.maxUsers = 2; s.jwksRefresh = time.Minute })
	tok := fx.token(t, nil)
	if _, st, _ := fx.run(t, tok, nil); st != authOK {
		t.Fatal(st)
	}
	for i := 0; i < 20; i++ {
		bad := fx.token(t, func(c map[string]any) {
			c["jti"] = fmt.Sprint(i)
			c["exp"] = fx.clock.Now().Add(-time.Hour).Unix()
		})
		if _, st, _ := fx.run(t, bad, nil); st != authUnauthorized {
			t.Fatal(st)
		}
	}
	fx.idp.jwks.Store([]byte(`{"keys":[]}`))
	fx.clock.Advance(2 * time.Minute)
	if _, st, reason := fx.run(t, tok, nil); st != authOK {
		t.Fatalf("a flood of rejected tokens evicted a valid verdict: %v %q", st, reason)
	}
}

func TestAuthenticate_UnknownKidNotCachedOnStaleKeys(t *testing.T) {
	fx := newAuthFixture(t, nil)
	if _, st, _ := fx.run(t, fx.token(t, nil), nil); st != authOK {
		t.Fatal(st)
	}
	fx.clock.Advance(61 * time.Second)
	fx.idp.failJWKS.Store(true)
	rotated := signTestJWT(t, "RS256", "new", oidcKeys(t), nil, func() map[string]any {
		c := baseClaims(fx.clock.Now())
		c["iss"] = fx.idp.srv.URL
		return c
	}())
	if _, st, reason := fx.run(t, rotated, nil); st != authUnauthorized || reason != "unknown_kid" {
		t.Fatalf("outage with stale keys: %v %q", st, reason)
	}
	fx.idp.jwks.Store(bytes.Replace(testJWKS(t, oidcKeys(t)), []byte(`"kid":"rsa"`), []byte(`"kid":"new"`), 1))
	fx.idp.failJWKS.Store(false)
	fx.clock.Advance(6 * time.Second)
	if _, st, reason := fx.run(t, rotated, nil); st != authOK {
		t.Fatalf("unknown_kid on stale keys must not be cached: %v %q", st, reason)
	}
}

func TestAuthenticate_BadAlgSkipsKeyFetch(t *testing.T) {
	fx := newAuthFixture(t, nil)
	c := baseClaims(fx.clock.Now())
	c["iss"] = fx.idp.srv.URL
	tok := signTestJWT(t, "HS256", "rsa", oidcKeys(t), []byte("secret"), c)
	if _, st, reason := fx.run(t, tok, nil); st != authUnauthorized || reason != "bad_alg" {
		t.Fatalf("%v %q", st, reason)
	}
	if d, j := fx.idp.discoveryHits.Load(), fx.idp.jwksHits.Load(); d != 0 || j != 0 {
		t.Fatalf("discovery %d jwks %d, want no IdP call for a disallowed alg", d, j)
	}
}

func TestProvider_RejectsInsecureEndpoints(t *testing.T) {
	f := newFakeIDP(t)
	f.jwksURI.Store("http://idp.example.com/jwks")
	if _, err := newTestProvider(f, newFakeClock()).keysFor("rsa"); !errors.Is(err, errInsecureIDPURL) {
		t.Fatalf("jwks_uri: err = %v, want errInsecureIDPURL", err)
	}
	f2 := newFakeIDP(t)
	f2.userinfoURI.Store("http://idp.example.com/userinfo")
	if _, err := newTestProvider(f2, newFakeClock()).userinfo(context.Background(), "opaque"); !errors.Is(err, errInsecureIDPURL) {
		t.Fatalf("userinfo_endpoint: err = %v, want errInsecureIDPURL", err)
	}
}

func TestParseJWKS_SkipsUnusableKeys(t *testing.T) {
	good := testJWKS(t, oidcKeys(t))
	mixed := bytes.Replace(good, []byte(`{"keys":[`), []byte(`{"keys":[{"kty":"RSA","kid":"broken","n":"!!","e":"AQAB"},`), 1)
	set, err := parseJWKS(mixed)
	if err != nil {
		t.Fatalf("one malformed key must not fail the set: %v", err)
	}
	if _, err := set.lookup("rsa"); err != nil {
		t.Fatal("good key missing")
	}
	small := `{"keys":[{"kty":"RSA","kid":"weak","n":"` + b64(bytes.Repeat([]byte{0xff}, 128)) + `","e":"AQAB"}]}`
	if _, err := parseJWKS([]byte(small)); err == nil {
		t.Fatal("a JWKS whose only key is RSA-1024 must fail")
	}
	if _, err := parseJWKS([]byte(`{"keys":[{"kty":"RSA","kid":"x","n":"!!","e":"AQAB"}]}`)); err == nil {
		t.Fatal("a JWKS with no usable key must fail")
	}
}

func TestAuthenticate_CaseFoldOnlyForEmail(t *testing.T) {
	fx := newAuthFixture(t, func(s *oidcSettings) { s.identityClaim = "sub"; s.requireEmailVerified = false })
	e, st, reason := fx.run(t, fx.token(t, func(c map[string]any) { c["sub"] = "AbC-123" }), nil)
	if st != authOK || e.user.name != "oidc:AbC-123" {
		t.Fatalf("%v %q %+v", st, reason, e)
	}
	a, err := newAuthStore(func() *Config {
		cfg := oidcAuthCfg(&UserConfig{Name: "carl", OIDCIdentity: "AbC-123"})
		cfg.OIDC.IdentityClaim = "sub"
		return cfg
	}())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := a.oidcOverrides["AbC-123"]; !ok {
		t.Fatalf("override for a case-sensitive sub must keep its case: %v", a.oidcOverrides)
	}
}

func TestAuthenticate_LogsIDPFailureCause(t *testing.T) {
	fx := newAuthFixture(t, nil)
	var (
		mu   sync.Mutex
		logs []string
	)
	fx.auth.logf = func(msg string) {
		mu.Lock()
		defer mu.Unlock()
		logs = append(logs, msg)
	}
	fx.idp.issuerInDoc.Store("https://other.example.com")
	tok := fx.token(t, nil)
	if _, st, _ := fx.run(t, tok, nil); st != authUnauthorized {
		t.Fatal(st)
	}
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "does not match configured issuer") {
		t.Fatalf("log must name the IdP failure cause; got %q", joined)
	}
	if strings.Contains(joined, tok) {
		t.Fatal("log must never contain the token")
	}
}

func TestAuthenticate_NoGroupReasonNamesIdentity(t *testing.T) {
	fx := newAuthFixture(t, nil)
	_, st, reason := fx.run(t, fx.token(t, func(c map[string]any) { c["groups"] = []string{"other"} }), nil)
	if st != authForbidden || !strings.HasPrefix(reason, oidcReasonNoGroup) || !strings.Contains(reason, "alice@x.com") {
		t.Fatalf("%v %q", st, reason)
	}
}

func TestRegistry_PrunesStaleRecords(t *testing.T) {
	r, client, clock := newRegistryFixture(t)
	stale := clock.Now().Add(-oidcRegistryRetention - time.Hour).Unix()
	if _, err := client.do("HSET", oidcRegistryKey, "oidc:old@x.com", fmt.Sprintf(`{"identity":"old@x.com","groups":["default"],"lastSeen":%d}`, stale)); err != nil {
		t.Fatal(err)
	}
	r.touch("oidc:new@x.com", "new@x.com", []string{"default"})
	if _, err := r.load(); err != nil {
		t.Fatal(err)
	}
	reply, err := client.do("HGETALL", oidcRegistryKey)
	if err != nil {
		t.Fatal(err)
	}
	recs := decodeRegistry(reply)
	if _, ok := recs["oidc:old@x.com"]; ok {
		t.Fatal("a record past retention must be deleted from Redis")
	}
	if _, ok := recs["oidc:new@x.com"]; !ok {
		t.Fatal("a current record must stay")
	}
}

func TestRegistry_TouchedBoundFollowsMaxUsers(t *testing.T) {
	ln := newBehavioralRedisServer(t)
	client, err := buildRedisClient(&RedisConfig{Address: ln.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	r := newOIDCRegistry(client, newFakeClock().Now, func(f func()) { f() }, func(string, ...any) {}, 3)
	for i := 0; i < 10; i++ {
		r.touch(fmt.Sprintf("oidc:u%d@x.com", i), "u@x.com", []string{"default"})
		if len(r.touched) > 3 {
			t.Fatalf("touched holds %d names, bound is 3", len(r.touched))
		}
	}
}
