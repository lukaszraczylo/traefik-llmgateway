package traefikllmgateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func oidcAuthTestGroups(t *testing.T) map[string]*group {
	t.Helper()
	a, err := newAuthStore(&Config{
		Providers: map[string]*ProviderConfig{"openai": {Type: "openai", APIKey: "k"}},
		Groups: map[string]*GroupConfig{
			"staff": {MemberLimits: &LimitsConfig{RequestsPerMinute: 10, TokensPerDay: 500}},
			"power": {MemberLimits: &LimitsConfig{RequestsPerMinute: 20}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return a.groups
}

type authFixture struct {
	idp   *fakeIDP
	clock *fakeClock
	auth  *oidcAuthenticator
}

func newAuthFixture(t *testing.T, mutate func(s *oidcSettings)) *authFixture {
	t.Helper()
	f := newFakeIDP(t)
	clock := newFakeClock()
	s := f.settings()
	s.groupMap = map[string]string{"llm-users": "staff", "llm-power": "power"}
	if mutate != nil {
		mutate(s)
	}
	p := newOIDCProvider(s, &http.Client{Timeout: 5 * time.Second}, clock.Now)
	return &authFixture{idp: f, clock: clock, auth: newOIDCAuthenticator(s, p, oidcAuthTestGroups(t), clock.Now)}
}

func (fx *authFixture) token(t *testing.T, mutate func(c map[string]any)) string {
	t.Helper()
	c := baseClaims(fx.clock.Now())
	c["iss"] = fx.idp.srv.URL
	if mutate != nil {
		mutate(c)
	}
	return signTestJWT(t, "RS256", "rsa", oidcKeys(t), nil, c)
}

func (fx *authFixture) run(t *testing.T, tok string, overrides map[string]*oidcOverride) (*authEntry, authStatus, string) {
	t.Helper()
	return fx.auth.authenticate(context.Background(), tok, overrides)
}

func TestClaims_GroupShapes(t *testing.T) {
	tests := []struct {
		mutateClaims func(c map[string]any)
		name         string
		groupClaim   []string
	}{
		{name: "string", groupClaim: []string{"groups"}, mutateClaims: func(c map[string]any) { c["groups"] = "llm-users" }},
		{name: "array", groupClaim: []string{"groups"}, mutateClaims: func(c map[string]any) { c["groups"] = []string{"x", "llm-users"} }},
		{name: "nested path", groupClaim: []string{"realm_access", "roles"}, mutateClaims: func(c map[string]any) {
			delete(c, "groups")
			c["realm_access"] = map[string]any{"roles": []string{"llm-users"}}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fx := newAuthFixture(t, func(s *oidcSettings) { s.groupClaim = tc.groupClaim })
			entry, st, reason := fx.run(t, fx.token(t, tc.mutateClaims), nil)
			if st != authOK {
				t.Fatalf("status %v reason %q", st, reason)
			}
			if !reflect.DeepEqual(entry.user.groupNames, []string{"staff"}) {
				t.Fatalf("groups = %v", entry.user.groupNames)
			}
		})
	}
}

func TestClaimStrings_IgnoresNonStrings(t *testing.T) {
	claims := map[string]any{"a": map[string]any{"b": []any{"x", 3.0, true, "y"}}, "n": 5.0}
	if got := claimStrings(claims, []string{"a", "b"}); !reflect.DeepEqual(got, []string{"x", "y"}) {
		t.Fatalf("claimStrings = %v", got)
	}
	if got := claimStrings(claims, []string{"a", "missing"}); got != nil {
		t.Fatalf("missing path = %v", got)
	}
	if _, ok := claimString(claims, []string{"n"}); ok {
		t.Fatal("a number is not an identity string")
	}
}

func TestAuthenticate_NoMappedGroup(t *testing.T) {
	fx := newAuthFixture(t, nil)
	_, st, reason := fx.run(t, fx.token(t, func(c map[string]any) { c["groups"] = []string{"other"} }), nil)
	if st != authForbidden || !strings.HasPrefix(reason, oidcReasonNoGroup) {
		t.Fatalf("status %v reason %q", st, reason)
	}
}

func TestAuthenticate_MultiGroup(t *testing.T) {
	fx := newAuthFixture(t, nil)
	entry, st, _ := fx.run(t, fx.token(t, func(c map[string]any) { c["groups"] = []string{"llm-users", "llm-power", "llm-users"} }), nil)
	if st != authOK {
		t.Fatal(st)
	}
	if !reflect.DeepEqual(entry.user.groupNames, []string{"power", "staff"}) {
		t.Fatalf("groupNames = %v", entry.user.groupNames)
	}
	if entry.user.limits.RequestsPerMinute != 10 || entry.user.limits.TokensPerDay != 500 {
		t.Fatalf("limits = %+v, want the per-field minimum", entry.user.limits)
	}
}

func TestAuthenticate_VirtualName(t *testing.T) {
	fx := newAuthFixture(t, nil)
	tok := fx.token(t, nil)
	entry, st, _ := fx.run(t, tok, nil)
	if st != authOK || entry.user.name != "oidc:alice@x.com" {
		t.Fatalf("status %v name %q", st, entry.user.name)
	}
	if entry.digest != ([32]byte{}) {
		t.Fatal("a virtual user must have no key digest")
	}
	overrides := map[string]*oidcOverride{"alice@x.com": {name: "alice", limits: &LimitsConfig{RequestsPerMinute: 3}}}
	entry, st, _ = fx.run(t, tok, overrides)
	if st != authOK || entry.user.name != "alice" {
		t.Fatalf("status %v name %q", st, entry.user.name)
	}
	if entry.user.limits.RequestsPerMinute != 3 || entry.user.limitSources["requestsPerMinute"] != "user" {
		t.Fatalf("limits %+v sources %v", entry.user.limits, entry.user.limitSources)
	}
	if entry.user.limits.TokensPerDay != 500 {
		t.Fatalf("unset override fields must fall back to memberLimits: %+v", entry.user.limits)
	}
}

func TestAuthenticate_IdentityCaseFolded(t *testing.T) {
	fx := newAuthFixture(t, nil)
	overrides := map[string]*oidcOverride{"alice@x.com": {name: "alice"}}
	entry, st, _ := fx.run(t, fx.token(t, func(c map[string]any) { c["email"] = "Alice@X.com" }), overrides)
	if st != authOK || entry.user.name != "alice" {
		t.Fatalf("status %v name %q", st, entry.user.name)
	}
}

func TestAuthenticate_MissingIdentityClaim(t *testing.T) {
	fx := newAuthFixture(t, nil)
	_, st, reason := fx.run(t, fx.token(t, func(c map[string]any) { delete(c, "email") }), nil)
	if st != authUnauthorized || reason != "no_identity" {
		t.Fatalf("status %v reason %q", st, reason)
	}
}

func TestAuthenticate_InvalidTokenReasons(t *testing.T) {
	fx := newAuthFixture(t, nil)
	_, st, reason := fx.run(t, fx.token(t, func(c map[string]any) { c["aud"] = "other" }), nil)
	if st != authUnauthorized || reason != "aud" {
		t.Fatalf("status %v reason %q", st, reason)
	}
	_, st, reason = fx.run(t, fx.token(t, func(c map[string]any) { c["exp"] = fx.clock.Now().Add(-2 * time.Minute).Unix() }), nil)
	if st != authUnauthorized || reason != "expired" {
		t.Fatalf("status %v reason %q", st, reason)
	}
}

func TestAuthenticate_TokenCacheHit(t *testing.T) {
	fx := newAuthFixture(t, func(s *oidcSettings) { s.jwksRefresh = time.Minute })
	tok := fx.token(t, nil)
	if _, st, _ := fx.run(t, tok, nil); st != authOK {
		t.Fatal(st)
	}
	// Rotate the IdP keys and let the JWKS go stale: only a cache hit can
	// still admit the token without a JWKS fetch.
	fx.idp.jwks.Store([]byte(`{"keys":[]}`))
	fx.clock.Advance(2 * time.Minute)
	if _, st, reason := fx.run(t, tok, nil); st != authOK {
		t.Fatalf("cached token rejected: %v %q", st, reason)
	}
	if j := fx.idp.jwksHits.Load(); j != 1 {
		t.Fatalf("jwks hits = %d, want 1", j)
	}
}

func TestAuthenticate_CacheClampedToExp(t *testing.T) {
	fx := newAuthFixture(t, nil)
	tok := fx.token(t, func(c map[string]any) { c["exp"] = fx.clock.Now().Add(30 * time.Second).Unix() })
	if _, st, _ := fx.run(t, tok, nil); st != authOK {
		t.Fatal(st)
	}
	fx.clock.Advance(91 * time.Second)
	if _, st, reason := fx.run(t, tok, nil); st != authUnauthorized || reason != "expired" {
		t.Fatalf("status %v reason %q, want expired once past exp", st, reason)
	}
}

func TestAuthenticate_NegativeCache(t *testing.T) {
	fx := newAuthFixture(t, nil)
	for range 2 {
		if _, st, _ := fx.run(t, "opaque-garbage", nil); st != authUnauthorized {
			t.Fatal(st)
		}
	}
	if h := fx.idp.userinfoHits.Load(); h != 1 {
		t.Fatalf("userinfo hits = %d, want 1 within the negative TTL", h)
	}
	fx.clock.Advance(31 * time.Second)
	if _, st, _ := fx.run(t, "opaque-garbage", nil); st != authUnauthorized {
		t.Fatal(st)
	}
	if h := fx.idp.userinfoHits.Load(); h != 2 {
		t.Fatalf("userinfo hits = %d, want 2 after the negative TTL", h)
	}
}

func TestAuthenticate_OpaqueAccepted(t *testing.T) {
	fx := newAuthFixture(t, nil)
	fx.idp.userinfo.Store(map[string]any{"email": "bob@x.com", "email_verified": true, "groups": []string{"llm-users"}})
	entry, st, reason := fx.run(t, "opaque-ok", nil)
	if st != authOK || entry.user.name != "oidc:bob@x.com" {
		t.Fatalf("status %v reason %q", st, reason)
	}
	fx.idp.userinfo.Store(map[string]any{"email": "eve@x.com", "email_verified": false, "groups": []string{"llm-users"}})
	if _, st, reason := fx.run(t, "opaque-unverified", nil); st != authUnauthorized || reason != "email_unverified" {
		t.Fatalf("status %v reason %q", st, reason)
	}
}

func TestAuthenticate_OpaqueDisabled(t *testing.T) {
	fx := newAuthFixture(t, func(s *oidcSettings) { s.userinfo = false })
	if _, st, reason := fx.run(t, "opaque-token", nil); st != authUnauthorized || reason != "opaque_disabled" {
		t.Fatalf("status %v reason %q", st, reason)
	}
	if d, u := fx.idp.discoveryHits.Load(), fx.idp.userinfoHits.Load(); d != 0 || u != 0 {
		t.Fatalf("IdP hits discovery %d userinfo %d, want 0", d, u)
	}
}

func TestAuthenticate_LRUBound(t *testing.T) {
	fx := newAuthFixture(t, func(s *oidcSettings) { s.maxUsers = 3 })
	for i := range 5 {
		tok := fx.token(t, func(c map[string]any) { c["email"] = fmt.Sprintf("u%d@x.com", i) })
		if _, st, _ := fx.run(t, tok, nil); st != authOK {
			t.Fatal(st)
		}
	}
	users := fx.auth.users()
	if len(users) != 3 {
		t.Fatalf("users = %d, want 3", len(users))
	}
	got := map[string]bool{}
	for _, u := range users {
		got[u.user.name] = true
	}
	for _, want := range []string{"oidc:u2@x.com", "oidc:u3@x.com", "oidc:u4@x.com"} {
		if !got[want] {
			t.Fatalf("most recent users missing %q: %v", want, got)
		}
	}
}

func TestClaims_NamespacedKeyAndDottedPath(t *testing.T) {
	const ns = "https://example.com/groups"
	tests := []struct {
		mutate func(c map[string]any)
		name   string
		key    string
	}{
		{name: "namespaced top-level key", key: ns, mutate: func(c map[string]any) {
			delete(c, "groups")
			c[ns] = []string{"llm-users"}
		}},
		{name: "flat key does not shadow the nested path", key: "realm_access.roles", mutate: func(c map[string]any) {
			delete(c, "groups")
			c["realm_access.roles"] = []string{"unmapped"}
			c["realm_access"] = map[string]any{"roles": []string{"llm-users"}}
		}},
		{name: "absent key walks the dotted path", key: "realm_access.roles", mutate: func(c map[string]any) {
			delete(c, "groups")
			c["realm_access"] = map[string]any{"roles": []string{"llm-users"}}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fx := newAuthFixture(t, func(s *oidcSettings) {
				path, err := parseClaimPath(tc.key)
				if err != nil {
					t.Fatal(err)
				}
				s.groupClaim = path
			})
			entry, st, reason := fx.run(t, fx.token(t, tc.mutate), nil)
			if st != authOK {
				t.Fatalf("status %v reason %q", st, reason)
			}
			if !reflect.DeepEqual(entry.user.groupNames, []string{"staff"}) {
				t.Fatalf("groups = %v", entry.user.groupNames)
			}
		})
	}
}

func TestAuthenticate_IDTokenRejectedByTyp(t *testing.T) {
	tests := []struct {
		payload   any
		name      string
		headerTyp string
		wantOK    bool
	}{
		{name: "payload typ ID", headerTyp: "JWT", payload: "ID"},
		{name: "payload typ id lowercase", headerTyp: "JWT", payload: "id"},
		{name: "header typ id+jwt", headerTyp: "id+jwt"},
		{name: "header typ ID+JWT", headerTyp: "ID+JWT"},
		{name: "header typ application/id+jwt", headerTyp: "application/id+jwt"},
		{name: "header typ Application/ID+JWT", headerTyp: "Application/ID+JWT"},
		{name: "header application/at+jwt", headerTyp: "application/at+jwt", wantOK: true},
		{name: "prefix only at the start", headerTyp: "x-application/id+jwt", wantOK: true},
		{name: "bare media-type prefix", headerTyp: "application/", wantOK: true},
		{name: "payload Bearer", headerTyp: "JWT", payload: "Bearer", wantOK: true},
		{name: "header at+jwt", headerTyp: "at+jwt", wantOK: true},
		{name: "no typ anywhere", headerTyp: "", wantOK: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fx := newAuthFixture(t, nil)
			c := baseClaims(fx.clock.Now())
			c["iss"] = fx.idp.srv.URL
			if tc.payload != nil {
				c["typ"] = tc.payload
			}
			tok := signTestJWTTyp(t, tc.headerTyp, "RS256", "rsa", oidcKeys(t), nil, c)
			_, st, reason := fx.run(t, tok, nil)
			if tc.wantOK {
				if st != authOK {
					t.Fatalf("status %v reason %q, want accepted", st, reason)
				}
				return
			}
			if st != authUnauthorized || reason != oidcReasonIDToken {
				t.Fatalf("status %v reason %q, want 401 %q", st, reason, oidcReasonIDToken)
			}
		})
	}
}

// A token of the maximum size with a disallowed alg is refused from its
// header alone: no IdP call, and the oversized payload is never decoded.
func TestAuthenticate_MaxSizeBadAlgTokenCostsNoIdPCall(t *testing.T) {
	for _, alg := range []string{"none", "HS256", "bogus"} {
		t.Run(alg, func(t *testing.T) {
			fx := newAuthFixture(t, nil)
			hdr := b64([]byte(`{"alg":"` + alg + `","kid":"rsa"}`))
			// "!" is not base64url: a payload decode would fail as malformed.
			filler := strings.Repeat("!", oidcMaxTokenBytes-len(hdr)-len(".."))
			tok := hdr + "." + filler + "."
			if len(tok) != oidcMaxTokenBytes {
				t.Fatalf("token is %d bytes, want %d", len(tok), oidcMaxTokenBytes)
			}
			_, st, reason := fx.run(t, tok, nil)
			if st != authUnauthorized || reason != "bad_alg" {
				t.Fatalf("status %v reason %q, want 401 bad_alg", st, reason)
			}
			d, j, u := fx.idp.discoveryHits.Load(), fx.idp.jwksHits.Load(), fx.idp.userinfoHits.Load()
			if d+j+u != 0 {
				t.Fatalf("IdP hits discovery %d jwks %d userinfo %d, want 0", d, j, u)
			}
		})
	}
}

// A signature that fails is refused before the payload is decoded: the
// payload here is invalid base64, yet the reason is bad_sig, not malformed.
func TestVerifyJWT_SignatureBeforePayloadDecode(t *testing.T) {
	fx := newAuthFixture(t, nil)
	hdr := b64([]byte(`{"alg":"RS256","kid":"rsa"}`))
	tok := hdr + ".!!!!." + b64([]byte("not a signature"))
	_, st, reason := fx.run(t, tok, nil)
	if st != authUnauthorized || reason != "bad_sig" {
		t.Fatalf("status %v reason %q, want 401 bad_sig", st, reason)
	}
}

// A panic in the shared verification must release the waiters and pin nothing.
func TestAuthenticate_PanicInVerifyReleasesWaiters(t *testing.T) {
	t.Parallel()
	fx := newAuthFixture(t, nil)
	fx.idp.userinfoStatus.Store(http.StatusInternalServerError)
	entered := make(chan struct{})
	release := make(chan struct{})
	fx.auth.logf = func(string) {
		close(entered)
		<-release
		panic("boom")
	}

	leader := make(chan any, 1)
	go func() {
		defer func() { leader <- recover() }()
		fx.auth.authenticate(context.Background(), "opaque-token", nil)
	}()
	<-entered

	type verdict struct {
		reason string
		status authStatus
	}
	waiter := make(chan verdict, 1)
	go func() {
		_, status, reason := fx.auth.authenticate(context.Background(), "opaque-token", nil)
		waiter <- verdict{reason, status}
	}()
	time.Sleep(50 * time.Millisecond)
	close(release)

	if rec := <-leader; rec == nil {
		t.Error("leader did not panic")
	}
	select {
	case v := <-waiter:
		if v.status != authUnauthorized || v.reason != oidcReasonIDPUnavailable {
			t.Errorf("waiter got %v %q", v.status, v.reason)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter still blocked")
	}
	fx.auth.mu.Lock()
	defer fx.auth.mu.Unlock()
	if len(fx.auth.calls) != 0 || fx.auth.rejects.ll.Len() != 0 {
		t.Errorf("calls = %d, cached rejects = %d, want 0 and 0", len(fx.auth.calls), fx.auth.rejects.ll.Len())
	}
}

// oidcGatewayFixture is a Gateway with OIDC on, a fake IdP and a fake
// OpenAI-compatible upstream that answers every chat call.
type oidcGatewayFixture struct {
	idp *fakeIDP
	gw  *Gateway
	h   http.Handler
	cfg *Config
}

// jwtShapedStaticKey is a configured API key that parses as a JWT header,
// to prove a static key wins before any OIDC check.
var jwtShapedStaticKey = b64([]byte(`{"alg":"RS256","kid":"rsa"}`)) + ".c3RhdGlj.a2V5"

func oidcGatewayConfig(issuer, upstream string) *Config {
	cfg := CreateConfig()
	cfg.Admin = &AdminConfig{Enabled: true}
	cfg.Providers = map[string]*ProviderConfig{
		"openai": {Type: "openai", BaseURL: upstream, APIKey: "sk-up", Models: []string{"gpt-test"}},
	}
	cfg.Groups = map[string]*GroupConfig{"default": {MemberLimits: &LimitsConfig{RequestsPerMinute: 50}}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{
		{Name: "admin1", Group: "default", APIKey: "sk-admin1", Admin: true},
		{Name: "dotted", Group: "default", APIKey: jwtShapedStaticKey},
	}}
	cfg.OIDC = &OIDCConfig{
		Issuer:     issuer,
		Audiences:  []string{"openwebui"},
		GroupClaim: "groups",
		GroupMap:   map[string]string{"llm-users": "default"},
	}
	return cfg
}

func newOIDCGateway(t *testing.T, mutate func(cfg *Config)) *oidcGatewayFixture {
	t.Helper()
	idp := newFakeIDP(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`))
	}))
	t.Cleanup(upstream.Close)
	cfg := oidcGatewayConfig(idp.srv.URL, upstream.URL)
	if mutate != nil {
		mutate(cfg)
	}
	h, gw := newAdminGatewayHandle(t, cfg)
	return &oidcGatewayFixture{idp: idp, gw: gw, h: h, cfg: cfg}
}

func (fx *oidcGatewayFixture) token(t *testing.T, mutate func(c map[string]any)) string {
	t.Helper()
	c := baseClaims(fx.gw.auth.nowFn())
	c["iss"] = fx.idp.srv.URL
	if mutate != nil {
		mutate(c)
	}
	return signTestJWT(t, "RS256", "rsa", oidcKeys(t), nil, c)
}

func (fx *oidcGatewayFixture) chat(t *testing.T, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]any{"model": "gpt-test", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	rec := httptest.NewRecorder()
	fx.h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", bearer, body))
	return rec
}

func (fx *oidcGatewayFixture) userRequests(name string) int64 {
	u := fx.gw.limiter.currentUsage([]limitScope{{kind: "user", id: name}})
	return u[0].requestsPerDay
}

func TestIdentify_StaticKeyBeatsOIDC(t *testing.T) {
	fx := newOIDCGateway(t, nil)
	if !looksLikeJWT(jwtShapedStaticKey) {
		t.Fatal("fixture must look like a JWT")
	}
	rec := fx.chat(t, jwtShapedStaticKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if fx.userRequests("dotted") != 1 {
		t.Fatal("request must be accounted to the keyed user")
	}
	if d, j := fx.idp.discoveryHits.Load(), fx.idp.jwksHits.Load(); d != 0 || j != 0 {
		t.Fatalf("IdP hits discovery %d jwks %d, want 0", d, j)
	}
}

func TestOIDC_ChatCompletionAccounted(t *testing.T) {
	fx := newOIDCGateway(t, nil)
	rec := fx.chat(t, fx.token(t, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if got := fx.userRequests("oidc:alice@x.com"); got != 1 {
		t.Fatalf("user requests = %d, want 1", got)
	}
}

func TestOIDC_Models(t *testing.T) {
	fx := newOIDCGateway(t, nil)
	rec := httptest.NewRecorder()
	fx.h.ServeHTTP(rec, adminRequest(http.MethodGet, "/v1/models", fx.token(t, nil)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "gpt-test") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}

func TestOIDC_NoGroup403(t *testing.T) {
	fx := newOIDCGateway(t, nil)
	tok := fx.token(t, func(c map[string]any) { c["groups"] = []string{"other"} })
	rec := fx.chat(t, tok)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"permission_error"`) {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	body := map[string]any{"model": "gpt-test", "max_tokens": 5, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	rec = httptest.NewRecorder()
	fx.h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, messagesPath, tok, body))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"type":"error"`) {
		t.Fatalf("messages: status %d body %s", rec.Code, rec.Body.String())
	}
	if n := fx.gw.auth.failures.get("192.0.2.1"); n != 0 {
		t.Fatalf("a valid identity without a group is not an auth failure; failures = %d", n)
	}
}

func TestOIDC_InvalidToken401(t *testing.T) {
	fx := newOIDCGateway(t, nil)
	tok := fx.token(t, func(c map[string]any) { c["aud"] = "someone-else" })
	rec := fx.chat(t, tok)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d", rec.Code)
	}
	if n := fx.gw.auth.failures.get("192.0.2.1"); n != 1 {
		t.Fatalf("auth failures = %d, want 1", n)
	}
}

func TestOIDC_AdminRejected(t *testing.T) {
	fx := newOIDCGateway(t, nil)
	rec := httptest.NewRecorder()
	fx.h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsagePath, fx.token(t, nil)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", rec.Code)
	}
}

func TestOIDC_OverrideReload(t *testing.T) {
	fx := newOIDCGateway(t, nil)
	tok := fx.token(t, nil)
	if err := fx.gw.auth.replaceFileUsers([]*UserConfig{{Name: "alice", OIDCIdentity: "alice@x.com", Limits: &LimitsConfig{RequestsPerMinute: 5}}}); err != nil {
		t.Fatal(err)
	}
	u, _, st := fx.gw.auth.authenticate(adminRequest(http.MethodPost, "/v1/chat/completions", tok))
	if st != authOK || u.name != "alice" || u.limits.RequestsPerMinute != 5 {
		t.Fatalf("status %v user %+v", st, u)
	}
	if err := fx.gw.auth.replaceFileUsers([]*UserConfig{{Name: "alice", OIDCIdentity: "alice@x.com", Limits: &LimitsConfig{RequestsPerMinute: 9}}}); err != nil {
		t.Fatal(err)
	}
	u, _, st = fx.gw.auth.authenticate(adminRequest(http.MethodPost, "/v1/chat/completions", tok))
	if st != authOK || u.limits.RequestsPerMinute != 9 {
		t.Fatalf("status %v limits %+v, want the reloaded override", st, u.limits)
	}
	if err := fx.gw.auth.replaceFileUsers(nil); err != nil {
		t.Fatal(err)
	}
	u, _, _ = fx.gw.auth.authenticate(adminRequest(http.MethodPost, "/v1/chat/completions", tok))
	if u.name != "oidc:alice@x.com" || u.limits.RequestsPerMinute != 50 {
		t.Fatalf("removed override must fall back: %+v", u)
	}
}

func TestIdentify_OIDCWithAnonymous(t *testing.T) {
	anonGroup := func(anyKey bool) func(cfg *Config) {
		return func(cfg *Config) {
			cfg.Groups["public"] = &GroupConfig{}
			cfg.Users.AnonymousGroup = "public"
			cfg.Users.AnonymousAcceptAnyKey = anyKey
		}
	}
	fx := newOIDCGateway(t, anonGroup(false))
	cases := []struct {
		name   string
		bearer string
		want   string
		status authStatus
	}{
		{name: "valid token", bearer: fx.token(t, nil), want: "oidc:alice@x.com", status: authOK},
		{name: "bad token", bearer: fx.token(t, func(c map[string]any) { c["iss"] = "https://evil" }), status: authUnauthorized},
		{name: "no header", want: anonymousUserName, status: authOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, _, st := fx.gw.auth.authenticate(adminRequest(http.MethodPost, "/v1/chat/completions", tc.bearer))
			if st != tc.status || (st == authOK && u.name != tc.want) {
				t.Fatalf("status %v user %v", st, u)
			}
		})
	}

	fx = newOIDCGateway(t, anonGroup(true))
	u, _, st := fx.gw.auth.authenticate(adminRequest(http.MethodPost, "/v1/chat/completions", fx.token(t, func(c map[string]any) { c["iss"] = "https://evil" })))
	if st != authOK || u.name != anonymousUserName {
		t.Fatalf("any-key anonymous must still take a bad token: %v %v", st, u)
	}
	u, _, st = fx.gw.auth.authenticate(adminRequest(http.MethodPost, "/v1/chat/completions", fx.token(t, func(c map[string]any) { c["groups"] = []string{"other"} })))
	if st != authForbidden {
		t.Fatalf("a valid token without a group is 403 even with any-key anonymous: %v %v", st, u)
	}
}

func TestOIDC_Disabled(t *testing.T) {
	fx := newOIDCGateway(t, func(cfg *Config) { cfg.OIDC = nil })
	rec := fx.chat(t, fx.token(t, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", rec.Code)
	}
	if d := fx.idp.discoveryHits.Load(); d != 0 {
		t.Fatalf("discovery hits = %d, want 0", d)
	}
}

func TestOIDC_XAPIKeyNotTreatedAsToken(t *testing.T) {
	fx := newOIDCGateway(t, nil)
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("x-api-key", fx.token(t, nil))
	if _, _, st := fx.gw.auth.authenticate(req); st != authUnauthorized {
		t.Fatalf("status %v, want 401 for a JWT in x-api-key", st)
	}
	if d := fx.idp.discoveryHits.Load(); d != 0 {
		t.Fatalf("discovery hits = %d, want 0", d)
	}
}

// A reload that renames an override or changes its limits must reach a token
// that is already cached, on the very next request.
func TestOIDC_ReloadReachesCachedTokenNameAndLimits(t *testing.T) {
	fx := newOIDCGateway(t, nil)
	tok := fx.token(t, nil)
	reload := func(name string, rpm int64) {
		t.Helper()
		err := fx.gw.auth.replaceFileUsers([]*UserConfig{{Name: name, OIDCIdentity: "alice@x.com", Limits: &LimitsConfig{RequestsPerMinute: rpm}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	reload("alice-a", 5)
	if rec := fx.chat(t, tok); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if fx.userRequests("alice-a") != 1 {
		t.Fatal("first request must be accounted to alice-a")
	}
	reload("alice-b", 7)
	u, _, st := fx.gw.auth.authenticate(adminRequest(http.MethodPost, "/v1/chat/completions", tok))
	if st != authOK || u.name != "alice-b" || u.limits.RequestsPerMinute != 7 {
		t.Fatalf("status %v user %+v, want the renamed override with its new limits", st, u)
	}
	if rec := fx.chat(t, tok); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if fx.userRequests("alice-b") != 1 {
		t.Fatal("request after the rename must be accounted to alice-b")
	}
	if hits := fx.idp.jwksHits.Load(); hits != 1 {
		t.Fatalf("jwks hits = %d: the token must stay cached across the reload", hits)
	}
}

// Slow IdP knobs: the IdP delay is far over the provider timeout, and the
// wait bound sits between the two.
const (
	slowIDPProviderTimeout = 150 * time.Millisecond
	slowIDPDelay           = time.Second
	slowIDPBound           = 800 * time.Millisecond
)

func TestOIDC_SlowIdPRefusedInBoundedTimeThenRecovers(t *testing.T) {
	tests := []struct {
		mutate func(cfg *Config)
		bearer func(t *testing.T, fx *oidcGatewayFixture) string
		name   string
	}{
		{
			name:   "jwks endpoint",
			bearer: func(t *testing.T, fx *oidcGatewayFixture) string { return fx.token(t, nil) },
		},
		{
			name:   "userinfo endpoint",
			mutate: func(cfg *Config) { cfg.OIDC.Userinfo = true },
			bearer: func(*testing.T, *oidcGatewayFixture) string { return "opaque-token" },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fx := newOIDCGateway(t, tc.mutate)
			fx.idp.userinfo.Store(map[string]any{"email": "alice@x.com", "email_verified": true, "groups": []string{"llm-users"}})
			prov := fx.gw.auth.oidcAuth.provider
			prov.timeout = slowIDPProviderTimeout
			bearer := tc.bearer(t, fx)

			fx.idp.delay.Store(int64(slowIDPDelay))
			start := time.Now()
			rec := fx.chat(t, bearer)
			if took := time.Since(start); took > slowIDPBound {
				t.Fatalf("request took %s, want under %s: the gateway hung on the slow IdP", took, slowIDPBound)
			}
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401 while the IdP is slow", rec.Code)
			}

			fx.idp.delay.Store(0)
			prov.stateMu.Lock()
			prov.failedAt = time.Time{}
			prov.stateMu.Unlock()
			if rec := fx.chat(t, bearer); rec.Code != http.StatusOK {
				t.Fatalf("status %d body %s, want 200 after the IdP recovers", rec.Code, rec.Body.String())
			}
		})
	}
}
