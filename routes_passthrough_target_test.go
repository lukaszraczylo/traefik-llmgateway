package traefikllmgateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMergeQueryStrings_UnparseableTargetQueryIsKept(t *testing.T) {
	if got, want := mergeQueryStrings("token=s;v=1", "a=1"), "token=s;v=1&a=1"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestMergeQueryStrings_ParseableUnchanged(t *testing.T) {
	cases := []struct{ target, req, want string }{
		{"token=s", "", "token=s"},
		{"", "a=1", "a=1"},
		{"token=s", "a=1", "a=1&token=s"},
		{"a=1", "a=2", "a=1&a=2"},
		{"token=s", "a=1;b=2", "token=s"},
	}
	for _, c := range cases {
		if got := mergeQueryStrings(c.target, c.req); got != c.want {
			t.Errorf("merge(%q, %q) = %q, want %q", c.target, c.req, got, c.want)
		}
	}
}

func TestBuildUpstreamTargetURL_SemicolonTargetQueryReachesUpstream(t *testing.T) {
	var gotRaw string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRaw = r.URL.RawQuery
	}))
	defer up.Close()
	h := newTargetRedirectGateway(t, up.URL+"/mcp?token=s;v=1", up.URL+"/a2a")
	if rec := doTarget(h, "/mcp/alpha?a=1"); rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if gotRaw != "token=s;v=1&a=1" {
		t.Errorf("upstream raw query = %q, want %q", gotRaw, "token=s;v=1&a=1")
	}
}

const redirectSecret = "SECRETQUERYTOKEN"

func newTargetRedirectGateway(t *testing.T, mcpURL, agentURL string) http.Handler {
	t.Helper()
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: "openai", APIKey: "k"}}
	cfg.MCPServers = map[string]*TargetConfig{"alpha": {URL: mcpURL}}
	cfg.Agents = map[string]*AgentConfig{"ag": {URL: agentURL}}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice"}}}
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return h
}

func redirectingUpstream() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/tools") {
			_, _ = w.Write([]byte("ok"))
			return
		}
		http.Redirect(w, r, "http://elsewhere.invalid/x?"+r.URL.RawQuery, http.StatusTemporaryRedirect) //nolint:gosec // test upstream echoing the query
	}))
}

func doTarget(h http.Handler, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestTargetProxy_RedirectWithTargetQueryNotRelayed(t *testing.T) {
	up := redirectingUpstream()
	defer up.Close()
	h := newTargetRedirectGateway(t, up.URL+"/mcp?token="+redirectSecret, up.URL+"/a2a?token="+redirectSecret)
	for _, path := range []string{"/mcp/alpha", "/a2a/ag"} {
		rec := doTarget(h, path)
		if rec.Code != http.StatusBadGateway {
			t.Errorf("%s: status = %d, want 502", path, rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "" {
			t.Errorf("%s: Location relayed: %q", path, loc)
		}
		if strings.Contains(rec.Body.String(), redirectSecret) || strings.Contains(rec.Header().Get("Location"), redirectSecret) {
			t.Errorf("%s: secret reached the client", path)
		}
	}
}

func TestTargetProxy_RedirectWithoutTargetQueryStillRelayed(t *testing.T) {
	up := redirectingUpstream()
	defer up.Close()
	h := newTargetRedirectGateway(t, up.URL+"/mcp", up.URL+"/a2a")
	rec := doTarget(h, "/mcp/alpha")
	if rec.Code != http.StatusTemporaryRedirect || rec.Header().Get("Location") == "" {
		t.Errorf("status = %d, Location = %q, want 307 relayed", rec.Code, rec.Header().Get("Location"))
	}
}

func TestTargetProxy_ClientOnlyQueryRedirectStillRelayed(t *testing.T) {
	up := redirectingUpstream()
	defer up.Close()
	h := newTargetRedirectGateway(t, up.URL+"/mcp", up.URL+"/a2a")
	rec := doTarget(h, "/mcp/alpha?x=1")
	if rec.Code != http.StatusTemporaryRedirect || rec.Header().Get("Location") == "" {
		t.Errorf("status = %d, Location = %q, want 307 relayed", rec.Code, rec.Header().Get("Location"))
	}
}

func TestTargetProxy_NonRedirectUnchanged(t *testing.T) {
	up := redirectingUpstream()
	defer up.Close()
	h := newTargetRedirectGateway(t, up.URL+"/mcp?token="+redirectSecret, up.URL+"/a2a")
	rec := doTarget(h, "/mcp/alpha/tools")
	if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
		t.Errorf("status = %d body = %q, want 200 ok", rec.Code, rec.Body.String())
	}
}

const targetErrMarker = "DUMMY-TARGET-SECRET-0006"

func TestNew_TargetURLErrorOmitsCredential(t *testing.T) {
	urls := map[string]string{
		"mistyped scheme":      "htps://mcp.invalid/mcp?api-key=" + targetErrMarker,
		"unparseable":          "https://u:" + targetErrMarker + "@mcp.invalid:99x/mcp",
		"scheme-less query":    "mcp.invalid/mcp?api-key=" + targetErrMarker,
		"scheme-less userinfo": targetErrMarker + ":x@mcp.invalid/mcp",
		"scheme is the token":  targetErrMarker + ":@mcp.invalid/mcp",
	}
	for name, raw := range urls {
		for _, kind := range []string{"mcpServers", "agents"} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				cfg := CreateConfig()
				cfg.Providers = map[string]*ProviderConfig{"openai": {Type: "openai", APIKey: "k"}}
				if kind == "mcpServers" {
					cfg.MCPServers = map[string]*TargetConfig{"alpha": {URL: raw}}
				} else {
					cfg.Agents = map[string]*AgentConfig{"alpha": {URL: raw}}
				}
				_, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
				if err == nil {
					t.Fatal("New accepted a bad target url")
				}
				if !strings.Contains(err.Error(), `"alpha"`) {
					t.Errorf("error does not name the entry: %v", err)
				}
				if strings.Contains(err.Error(), targetErrMarker) {
					t.Errorf("error carries the credential: %v", err)
				}
			})
		}
	}
}

func passthroughHeaderGateway(t *testing.T, limits *LimitsConfig) http.Handler {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Ratelimit-Remaining-Requests", "999")
		w.Header().Set("X-Ratelimit-Limit-Tokens", "12345")
		w.Header().Set("Anthropic-Ratelimit-Requests-Remaining", "888")
		w.Header().Set("Ratelimit", `"up";r=1;t=1`)
		w.Header().Set("Ratelimit-Policy", `"up";q=1;w=1`)
		_, _ = w.Write([]byte(`{"model":"gpt-test","usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	t.Cleanup(srv.Close)
	cfg := CreateConfig()
	cfg.RateLimitHeaders = true
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: providerTypeOpenAI, BaseURL: srv.URL, APIKey: "k"}}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: limits}}}
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	require.NoError(t, err)
	return h
}

func passthroughCall(h http.Handler) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", strings.NewReader(`{"model":"gpt-test"}`))
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPassthrough_GatewayRateLimitHeadersWinOverUpstream(t *testing.T) {
	rec := passthroughCall(passthroughHeaderGateway(t, &LimitsConfig{RequestsPerMinute: 10, TokensPerMinute: 5000}))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "9", rec.Header().Get("x-ratelimit-remaining-requests"))
	assert.Equal(t, "5000", rec.Header().Get("x-ratelimit-limit-tokens"))
	assert.Equal(t, "9", rec.Header().Get("anthropic-ratelimit-requests-remaining"))
	assert.Contains(t, rec.Header().Get("RateLimit"), `"requests";r=9`)
	assert.NotContains(t, rec.Header().Get("RateLimit"), `"up"`)
	assert.NotContains(t, rec.Header().Get("RateLimit-Policy"), `"up"`)
}

func TestPassthrough_UpstreamRateLimitHeadersKeptWhenGatewayEmitsNone(t *testing.T) {
	rec := passthroughCall(passthroughHeaderGateway(t, &LimitsConfig{RequestsPerDay: 100}))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "999", rec.Header().Get("x-ratelimit-remaining-requests"))
	assert.Equal(t, "12345", rec.Header().Get("x-ratelimit-limit-tokens"))
	assert.Equal(t, "888", rec.Header().Get("anthropic-ratelimit-requests-remaining"))
	assert.Equal(t, `"up";r=1;t=1`, rec.Header().Get("RateLimit"))
}

func relayHeaderGateway(t *testing.T, upstream http.HandlerFunc) *Gateway {
	t.Helper()
	gw := newResidualGateway(t, providerTypeOpenAI, "gpt-5", upstream)
	gw.cfg.Admin = &AdminConfig{Enabled: true}
	return gw
}

func TestRelayHardeningHeaders_PresentOnRelayedResponses(t *testing.T) {
	gw := relayHeaderGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Content-Security-Policy", "default-src *")
		_, _ = w.Write([]byte(`{"model":"gpt-5"}`))
	})
	rec := residualPost(gw, "/up/v1/native-endpoint", `{"model":"gpt-5"}`)
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != "sandbox" {
		t.Errorf("Content-Security-Policy = %q, want sandbox (the upstream value is stripped)", got)
	}
}

func TestRelayHardeningHeaders_UpstreamNosniffValueKept(t *testing.T) {
	gw := relayHeaderGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "upstream-value")
		_, _ = w.Write([]byte(`{}`))
	})
	rec := residualPost(gw, "/up/v1/native-endpoint", `{"model":"gpt-5"}`)
	if got := rec.Header().Get("X-Content-Type-Options"); got != "upstream-value" {
		t.Errorf("X-Content-Type-Options = %q, want the upstream value", got)
	}
}

func TestRelayHardeningHeaders_PresentOnUnifiedRoute(t *testing.T) {
	gw := relayHeaderGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","model":"gpt-5","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	})
	rec := residualPost(gw, "/v1/chat/completions", `{"model":"gpt-5","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%.200s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Content-Security-Policy") != "sandbox" {
		t.Errorf("headers = %v, want nosniff and sandbox", rec.Header())
	}
}

func TestRelayHardeningHeaders_AbsentOnAdmin(t *testing.T) {
	gw := relayHeaderGateway(t, func(w http.ResponseWriter, r *http.Request) {})
	req := httptest.NewRequest(http.MethodGet, adminPagePath, nil)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin status = %d, want 200", rec.Code)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if csp != adminCSP || strings.TrimSpace(csp) == "sandbox" {
		t.Errorf("admin Content-Security-Policy = %q, want the admin policy", csp)
	}
}

func TestRelayHardeningHeaders_NotSetForDownstreamApp(t *testing.T) {
	gw := relayHeaderGateway(t, func(w http.ResponseWriter, r *http.Request) {})
	gw.cfg.PassthroughUnknown = true
	var seen http.Header
	gw.next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = w.Header().Clone()
		w.Header().Set("Content-Security-Policy", "default-src 'self'")
	})
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/some/app/page", nil))
	if seen == nil {
		t.Fatal("downstream handler was not called")
	}
	if seen.Get("X-Content-Type-Options") != "" || seen.Get("Content-Security-Policy") != "" {
		t.Errorf("downstream saw gateway headers: %v", seen)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != "default-src 'self'" {
		t.Errorf("Content-Security-Policy = %q, want the downstream app's own", got)
	}
}

func TestRelayHardeningHeaders_OuterMiddlewareValuesSurviveForDownstreamApp(t *testing.T) {
	gw := relayHeaderGateway(t, func(w http.ResponseWriter, r *http.Request) {})
	gw.cfg.PassthroughUnknown = true
	var seen http.Header
	gw.next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = w.Header().Clone() })
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Security-Policy", "default-src 'none'")
	rec.Header().Set("X-Content-Type-Options", "outer")
	gw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/some/app/page", nil))
	if seen.Get("Content-Security-Policy") != "default-src 'none'" || seen.Get("X-Content-Type-Options") != "outer" {
		t.Errorf("downstream saw %v, want the outer middleware values", seen)
	}
}
