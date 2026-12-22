package traefikllmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeIDP is an in-process OIDC issuer: discovery, JWKS and userinfo, with
// per-endpoint hit counters and switchable failure modes.
type fakeIDP struct {
	srv            *httptest.Server
	jwks           atomic.Value // []byte
	userinfo       atomic.Value // map[string]any; nil means 401
	issuerInDoc    atomic.Value // string; "" means srv.URL
	lastAuthz      atomic.Value // string
	jwksURI        atomic.Value // string; "" means srv.URL + "/jwks"
	userinfoURI    atomic.Value // string; "" means srv.URL + "/userinfo"
	discoveryHits  atomic.Int64
	jwksHits       atomic.Int64
	userinfoHits   atomic.Int64
	delay          atomic.Int64 // nanoseconds added to every reply
	userinfoStatus atomic.Int32 // non-zero forces this status on /userinfo
	failDiscovery  atomic.Bool
	failJWKS       atomic.Bool
	noUserinfo     atomic.Bool
}

func newFakeIDP(t *testing.T) *fakeIDP {
	t.Helper()
	f := &fakeIDP{}
	f.jwks.Store(testJWKS(t, oidcKeys(t)))
	f.issuerInDoc.Store("")
	f.lastAuthz.Store("")
	f.jwksURI.Store("")
	f.userinfoURI.Store("")
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		f.discoveryHits.Add(1)
		time.Sleep(time.Duration(f.delay.Load()))
		if f.failDiscovery.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		iss := f.issuerInDoc.Load().(string)
		if iss == "" {
			iss = f.srv.URL
		}
		jwksURI, _ := f.jwksURI.Load().(string)
		if jwksURI == "" {
			jwksURI = f.srv.URL + "/jwks"
		}
		doc := map[string]string{"issuer": iss, "jwks_uri": jwksURI}
		if !f.noUserinfo.Load() {
			userinfoURI, _ := f.userinfoURI.Load().(string)
			if userinfoURI == "" {
				userinfoURI = f.srv.URL + "/userinfo"
			}
			doc["userinfo_endpoint"] = userinfoURI
		}
		_ = json.NewEncoder(w).Encode(doc)
	})
	mux.HandleFunc("/redirect-jwks", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/jwks", http.StatusFound)
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		f.jwksHits.Add(1)
		time.Sleep(time.Duration(f.delay.Load()))
		if f.failJWKS.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(f.jwks.Load().([]byte))
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		f.userinfoHits.Add(1)
		f.lastAuthz.Store(r.Header.Get("Authorization"))
		time.Sleep(time.Duration(f.delay.Load()))
		if code := f.userinfoStatus.Load(); code != 0 {
			http.Error(w, "forced", int(code))
			return
		}
		claims, _ := f.userinfo.Load().(map[string]any)
		if claims == nil {
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(claims)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeIDP) settings() *oidcSettings {
	s := testSettings()
	s.issuer = f.srv.URL
	s.jwksRefresh = time.Hour
	s.cacheTTL = 5 * time.Minute
	s.maxUsers = 100
	s.userinfo = true
	return s
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Unix(1_800_000_000, 0)} }

func newTestProvider(f *fakeIDP, clock *fakeClock) *oidcProvider {
	return newOIDCProvider(f.settings(), &http.Client{Timeout: 5 * time.Second}, clock.Now)
}

func TestProvider_LazyDiscoveryAndCache(t *testing.T) {
	f := newFakeIDP(t)
	p := newTestProvider(f, newFakeClock())
	if f.discoveryHits.Load() != 0 {
		t.Fatal("discovery must be lazy")
	}
	for range 2 {
		set, err := p.keysFor("rsa")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := set.lookup("rsa"); err != nil {
			t.Fatal(err)
		}
	}
	if d, j := f.discoveryHits.Load(), f.jwksHits.Load(); d != 1 || j != 1 {
		t.Fatalf("discovery hits %d, jwks hits %d; want 1, 1", d, j)
	}
}

func TestProvider_PeriodicRefresh(t *testing.T) {
	f := newFakeIDP(t)
	clock := newFakeClock()
	p := newTestProvider(f, clock)
	if _, err := p.keysFor("rsa"); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Hour + time.Second)
	if _, err := p.keysFor("rsa"); err != nil {
		t.Fatal(err)
	}
	if j := f.jwksHits.Load(); j != 2 {
		t.Fatalf("jwks hits = %d, want 2 after jwksRefresh", j)
	}
}

func TestProvider_UnknownKidRefetchThrottled(t *testing.T) {
	f := newFakeIDP(t)
	clock := newFakeClock()
	p := newTestProvider(f, clock)
	if _, err := p.keysFor("rsa"); err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		advance  time.Duration
		wantHits int64
	}{
		{advance: 2 * time.Minute, wantHits: 2},
		{advance: 30 * time.Second, wantHits: 2},
		{advance: 31 * time.Second, wantHits: 3},
	}
	for i, st := range steps {
		clock.Advance(st.advance)
		if _, err := p.keysFor("rotated"); err != nil {
			t.Fatal(err)
		}
		if got := f.jwksHits.Load(); got != st.wantHits {
			t.Fatalf("step %d: jwks hits = %d, want %d", i, got, st.wantHits)
		}
	}
}

func TestProvider_IssuerMismatch(t *testing.T) {
	f := newFakeIDP(t)
	f.issuerInDoc.Store("https://evil.example.com")
	p := newTestProvider(f, newFakeClock())
	if _, err := p.keysFor("rsa"); err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Fatalf("err = %v, want issuer mismatch", err)
	}
}

func TestProvider_BodyCap(t *testing.T) {
	f := newFakeIDP(t)
	f.jwks.Store([]byte(`{"keys":[],"pad":"` + strings.Repeat("a", 2<<20) + `"}`))
	p := newTestProvider(f, newFakeClock())
	if _, err := p.keysFor("rsa"); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("err = %v, want body-too-large", err)
	}
}

func TestProvider_DiscoveryFailureThenRecovery(t *testing.T) {
	f := newFakeIDP(t)
	clock := newFakeClock()
	p := newTestProvider(f, clock)
	f.failDiscovery.Store(true)
	if _, err := p.keysFor("rsa"); err == nil {
		t.Fatal("want error while discovery fails")
	}
	if _, err := p.keysFor("rsa"); err == nil {
		t.Fatal("want cached error inside the retry backoff")
	}
	if h := f.discoveryHits.Load(); h != 1 {
		t.Fatalf("discovery hits = %d, want 1 inside the retry backoff", h)
	}
	f.failDiscovery.Store(false)
	clock.Advance(oidcFetchRetryAfter + time.Second)
	if _, err := p.keysFor("rsa"); err != nil {
		t.Fatalf("want recovery after backoff: %v", err)
	}
}

func TestProvider_StaleKeysSurviveFailedRefresh(t *testing.T) {
	f := newFakeIDP(t)
	clock := newFakeClock()
	p := newTestProvider(f, clock)
	if _, err := p.keysFor("rsa"); err != nil {
		t.Fatal(err)
	}
	f.jwks.Store([]byte(`not json`))
	clock.Advance(time.Hour + time.Second)
	set, err := p.keysFor("rsa")
	if err != nil {
		t.Fatalf("a failed refresh must keep serving the last good keys: %v", err)
	}
	if _, err := set.lookup("rsa"); err != nil {
		t.Fatal(err)
	}
}

func TestProvider_Userinfo(t *testing.T) {
	f := newFakeIDP(t)
	p := newTestProvider(f, newFakeClock())
	ctx := context.Background()
	f.userinfo.Store(map[string]any{"email": "alice@x.com"})
	claims, err := p.userinfo(ctx, "opaque-token")
	if err != nil {
		t.Fatal(err)
	}
	if claims["email"] != "alice@x.com" {
		t.Fatalf("claims = %v", claims)
	}
	if got := f.lastAuthz.Load().(string); got != "Bearer opaque-token" {
		t.Fatalf("authorization = %q", got)
	}
	f.userinfo.Store(map[string]any(nil))
	if _, err := p.userinfo(ctx, "opaque-token"); err == nil {
		t.Fatal("want error on 401")
	}
}

func TestProvider_UserinfoMissingEndpoint(t *testing.T) {
	f := newFakeIDP(t)
	f.noUserinfo.Store(true)
	p := newTestProvider(f, newFakeClock())
	if _, err := p.userinfo(context.Background(), "tok"); err == nil || !strings.Contains(err.Error(), "userinfo_endpoint") {
		t.Fatalf("err = %v", err)
	}
}

func TestProvider_ConcurrentFetchSingleFlight(t *testing.T) {
	f := newFakeIDP(t)
	p := newTestProvider(f, newFakeClock())
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := p.keysFor("rsa"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if j := f.jwksHits.Load(); j != 1 {
		t.Fatalf("jwks hits = %d, want 1", j)
	}
}

func TestProvider_DiscoveryRefreshesWithKeys(t *testing.T) {
	f := newFakeIDP(t)
	clock := newFakeClock()
	p := newTestProvider(f, clock)
	if _, err := p.keysFor("rsa"); err != nil {
		t.Fatal(err)
	}
	f.jwksURI.Store(f.srv.URL + "/jwks-moved")
	clock.Advance(time.Hour + time.Second)
	if _, err := p.keysFor("rsa"); err != nil {
		t.Fatal(err)
	}
	if d := f.discoveryHits.Load(); d != 2 {
		t.Fatalf("discovery hits = %d, want 2 after jwksRefresh", d)
	}
	p.stateMu.RLock()
	got := p.disc.JWKSURI
	p.stateMu.RUnlock()
	if got != f.srv.URL+"/jwks-moved" {
		t.Fatalf("jwks_uri = %q, want the refreshed document's value", got)
	}
}

func TestProvider_StaleDiscoverySurvivesFailedRefresh(t *testing.T) {
	f := newFakeIDP(t)
	clock := newFakeClock()
	p := newTestProvider(f, clock)
	if _, err := p.keysFor("rsa"); err != nil {
		t.Fatal(err)
	}
	f.failDiscovery.Store(true)
	clock.Advance(time.Hour + time.Second)
	if _, err := p.keysFor("rsa"); err != nil {
		t.Fatalf("a failed discovery refresh must keep the old document: %v", err)
	}
	if j := f.jwksHits.Load(); j != 2 {
		t.Fatalf("jwks hits = %d, want 2: keys refresh uses the stale document", j)
	}
	hits := f.discoveryHits.Load()
	clock.Advance(oidcFetchRetryAfter - time.Second)
	if _, err := p.cachedDiscovery(); err != nil {
		t.Fatal(err)
	}
	if got := f.discoveryHits.Load(); got != hits {
		t.Fatalf("discovery retried inside oidcFetchRetryAfter: %d -> %d", hits, got)
	}
}

func TestProvider_UserinfoPathRefreshesDiscovery(t *testing.T) {
	f := newFakeIDP(t)
	clock := newFakeClock()
	p := newTestProvider(f, clock)
	if _, err := p.cachedDiscovery(); err != nil {
		t.Fatal(err)
	}
	f.userinfoURI.Store(f.srv.URL + "/userinfo-moved")
	clock.Advance(time.Hour + time.Second)
	disc, err := p.cachedDiscovery()
	if err != nil {
		t.Fatal(err)
	}
	if disc.UserinfoEndpoint != f.srv.URL+"/userinfo-moved" {
		t.Fatalf("userinfo endpoint = %q, want the refreshed value", disc.UserinfoEndpoint)
	}
}

func TestVerifyJWT_AcceptAzpOptIn(t *testing.T) {
	k := oidcKeys(t)
	set, err := parseJWKS(testJWKS(t, k))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	c := baseClaims(now)
	c["aud"] = []string{"other-api"}
	c["azp"] = "openwebui"
	tok := signTestJWT(t, "RS256", "rsa", k, nil, c)
	s := testSettings()
	if _, err := verifyJWT(tok, set, s, now); err != errTokenAudience {
		t.Fatalf("aud for another service with azp=openwebui: err = %v, want errTokenAudience", err)
	}
	s.acceptAzp = true
	if _, err := verifyJWT(tok, set, s, now); err != nil {
		t.Fatalf("acceptAzp opt-in: err = %v", err)
	}
}

func TestOIDCConfig_AcceptAzp(t *testing.T) {
	cfg := oidcAuthCfg()
	cfg.OIDC.AcceptAzp = true
	a, err := newAuthStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !a.oidc.acceptAzp {
		t.Fatal("acceptAzp not carried into settings")
	}
}

func TestAuthenticate_SingleFlightPerToken(t *testing.T) {
	fx := opaqueFixture(t)
	fx.idp.delay.Store(int64(100 * time.Millisecond))
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, st, reason := fx.auth.authenticate(context.Background(), "opaque-burst", nil); st != authOK {
				errs <- reason
			}
		}()
	}
	wg.Wait()
	close(errs)
	for r := range errs {
		t.Errorf("concurrent request refused: %q", r)
	}
	if h := fx.idp.userinfoHits.Load(); h != 1 {
		t.Fatalf("userinfo hits = %d, want 1 for one token", h)
	}
}

func TestProvider_UserinfoWaitsForSlot(t *testing.T) {
	f := newFakeIDP(t)
	f.userinfo.Store(map[string]any{"email": "carol@x.com"})
	p := newTestProvider(f, newFakeClock())
	p.queueWait = 2 * time.Second
	for i := 0; i < cap(p.userinfoSlots); i++ {
		p.userinfoSlots <- struct{}{}
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		<-p.userinfoSlots
	}()
	if _, err := p.userinfo(context.Background(), "opaque"); err != nil {
		t.Fatalf("a slot freed inside the wait must admit the call: %v", err)
	}
}

func TestProvider_UserinfoSkipsFetchLockWhenDiscovered(t *testing.T) {
	f := newFakeIDP(t)
	f.userinfo.Store(map[string]any{"email": "carol@x.com"})
	p := newTestProvider(f, newFakeClock())
	if _, err := p.userinfo(context.Background(), "opaque"); err != nil {
		t.Fatal(err)
	}
	p.fetchMu.Lock()
	defer p.fetchMu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := p.userinfo(context.Background(), "opaque")
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("userinfo waited on fetchMu although discovery was cached")
	}
}

func TestProvider_RefusesRedirect(t *testing.T) {
	f := newFakeIDP(t)
	f.jwksURI.Store(f.srv.URL + "/redirect-jwks")
	if _, err := newTestProvider(f, newFakeClock()).keysFor("rsa"); err == nil {
		t.Fatal("a redirected JWKS fetch must fail")
	}
	if h := f.jwksHits.Load(); h != 0 {
		t.Fatalf("redirect was followed: jwks hits = %d", h)
	}
}

func TestAuthenticate_TokenTooLarge(t *testing.T) {
	fx := opaqueFixture(t)
	_, st, reason := fx.run(t, strings.Repeat("a", oidcMaxTokenBytes+1), nil)
	if st != authUnauthorized || reason != oidcReasonTokenTooLarge {
		t.Fatalf("%v %q", st, reason)
	}
	if h := fx.idp.userinfoHits.Load() + fx.idp.discoveryHits.Load(); h != 0 {
		t.Fatalf("oversized token reached the IdP: %d calls", h)
	}
	if _, st, _ := fx.run(t, strings.Repeat("a", oidcMaxTokenBytes), nil); st != authOK {
		t.Fatalf("a token at the cap must be verified: %v", st)
	}
}

func TestAuthenticate_IdentityTooLong(t *testing.T) {
	fx := newAuthFixture(t, nil)
	long := strings.Repeat("a", oidcMaxIdentityBytes-5) + "@x.com"
	_, st, reason := fx.run(t, fx.token(t, func(c map[string]any) { c["email"] = long }), nil)
	if st != authUnauthorized || reason != oidcReasonIdentityTooLong {
		t.Fatalf("%v %q", st, reason)
	}
}

func TestNormalizeIdentity_ASCIIFoldOnly(t *testing.T) {
	tests := []struct{ raw, want string }{
		{raw: " Kate@X.com ", want: "kate@x.com"},
		{raw: "Kate@x.com", want: "Kate@x.com"},
		{raw: "ÉLOISE@x.com", want: "Éloise@x.com"},
	}
	for _, tc := range tests {
		if got := normalizeIdentity("email", tc.raw); got != tc.want {
			t.Errorf("normalizeIdentity(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

// TestOIDCAuditConstants pins the values that formal/Gateway/OidcHardening.lean
// (maxToken, maxIdentity) and the README state.
func TestOIDCAuditConstants(t *testing.T) {
	if oidcMaxTokenBytes != 16384 || oidcMaxIdentityBytes != 256 || oidcUserinfoMaxInFlight != 16 || oidcUserinfoQueueWait != 2*time.Second {
		t.Fatal("constant drifted from the Lean model and README")
	}
}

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
