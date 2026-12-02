package traefikllmgateway

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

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
