package traefikllmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func countTokensRequest(t *testing.T, body map[string]any, key string) *http.Request {
	t.Helper()
	req := newMessagesRequest(t, body, "x-api-key", key)
	req.URL.Path = countTokensPath
	return req
}

func countBody(model string) map[string]any {
	return map[string]any{
		"model":    model,
		"system":   "abcd",
		"messages": []any{map[string]any{"role": "user", "content": "abcdefgh"}},
	}
}

func countUpstream(t *testing.T, status int, reply string, seen *http.Request, seenBody *map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = *r.Clone(r.Context())
		}
		if seenBody != nil {
			_ = json.NewDecoder(r.Body).Decode(seenBody)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func serveCount(gw *Gateway, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	return rec
}

func TestCountTokens_AnthropicForwardsNatively(t *testing.T) {
	var seen http.Request
	var seenBody map[string]any
	srv := countUpstream(t, http.StatusOK, `{"input_tokens":2095}`, &seen, &seenBody)
	gw := newMessagesTestGateway(t, srv.URL, "")

	req := countTokensRequest(t, countBody("anthropic/claude-test"), "sk-alice")
	req.Header.Set("anthropic-beta", "token-counting-2024-11-01")
	rec := serveCount(gw, req)

	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"input_tokens":2095}` {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	if seen.URL.Path != countTokensPath {
		t.Errorf("upstream path = %q", seen.URL.Path)
	}
	if seen.Header.Get("x-api-key") != "sk-ant-up" || seen.Header.Get("anthropic-beta") != "token-counting-2024-11-01" {
		t.Errorf("upstream headers = %v", seen.Header)
	}
	if seenBody["model"] != "claude-test" {
		t.Errorf("upstream model = %v, want the resolved upstream id", seenBody["model"])
	}
}

func TestCountTokens_UpstreamErrorUsesAnthropicEnvelope(t *testing.T) {
	srv := countUpstream(t, http.StatusNotFound, `{"error":"nope"}`, nil, nil)
	gw := newMessagesTestGateway(t, srv.URL, "")

	rec := serveCount(gw, countTokensRequest(t, countBody("claude-test"), "sk-alice"))

	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"type":"error"`) {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}

func TestCountTokens_OtherProviderEstimatesLocally(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			t.Errorf("unexpected upstream call %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	gw := newMessagesTestGateway(t, "", srv.URL)

	body := countBody("gpt-test")
	body["messages"] = append(body["messages"].([]any), map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": "AAAA"}},
	}})
	rec := serveCount(gw, countTokensRequest(t, body, "sk-alice"))

	// 12 text bytes are 3 tokens, and one image is smartImageTokens.
	if want := `{"input_tokens":1003}`; rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != want {
		t.Fatalf("got %d %s, want %s", rec.Code, rec.Body.String(), want)
	}
}

func TestCountTokens_AuthModelAndAccess(t *testing.T) {
	gw := newMessagesTestGateway(t, "", "http://127.0.0.1:1")

	if rec := serveCount(gw, countTokensRequest(t, countBody("gpt-test"), "sk-wrong")); rec.Code != http.StatusUnauthorized {
		t.Errorf("bad key: %d", rec.Code)
	}
	if rec := serveCount(gw, countTokensRequest(t, map[string]any{}, "sk-alice")); rec.Code != http.StatusBadRequest {
		t.Errorf("no model: %d", rec.Code)
	}
	direct := serveCount(gw, newMessagesRequest(t, countBody("no-such-model"), "x-api-key", "sk-alice"))
	counted := serveCount(gw, countTokensRequest(t, countBody("no-such-model"), "sk-alice"))
	if counted.Code != direct.Code || counted.Body.String() != direct.Body.String() {
		t.Errorf("unknown model: count %d %s, messages %d %s", counted.Code, counted.Body.String(), direct.Code, direct.Body.String())
	}
}

func TestCountTokens_SmartRouterEstimatesAndWritesNothing(t *testing.T) {
	srv := countUpstream(t, http.StatusOK, `{"input_tokens":2095}`, nil, nil)
	gw := newMessagesTestGateway(t, srv.URL, "")
	gw.registry.routers = map[string]*smartRouter{"auto": {name: "auto"}}

	rec := serveCount(gw, countTokensRequest(t, countBody("auto"), "sk-alice"))

	if want := `{"input_tokens":3}`; rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != want {
		t.Fatalf("got %d %s, want %s", rec.Code, rec.Body.String(), want)
	}
}

func TestCountTokens_ChargesNoRequestOrBudget(t *testing.T) {
	gw := newMessagesTestGateway(t, "", "http://127.0.0.1:1")
	for i := 0; i < 3; i++ {
		if rec := serveCount(gw, countTokensRequest(t, countBody("gpt-test"), "sk-alice")); rec.Code != http.StatusOK {
			t.Fatalf("call %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	got := gw.limiter.currentUsage([]limitScope{{kind: "user", id: "alice"}})
	if got[0] != (scopeUsage{kind: "user", id: "alice"}) {
		t.Errorf("usage after counting = %+v, want none", got[0])
	}
}

func TestCountTokens_AllowanceIsRequestsPerMinute(t *testing.T) {
	gw := newMessagesTestGateway(t, "", "http://127.0.0.1:1")
	now := time.Date(2026, 12, 22, 10, 0, 30, 0, time.UTC)
	gw.limiter.nowFn = func() time.Time { return now }
	scopes := []limitScope{
		{kind: "user", id: "alice", limits: &LimitsConfig{RequestsPerMinute: 2}},
		{kind: totalScopeKind, id: totalScopeID},
	}

	for i := 0; i < 2; i++ {
		if v := gw.countAllowance.take(scopes, gw.limiter.now()); v != nil {
			t.Fatalf("call %d refused: %s", i, v.message)
		}
	}
	if v := gw.countAllowance.take(scopes, gw.limiter.now()); v == nil || v.retryAfter <= 0 {
		t.Fatalf("third call = %+v, want a refusal with Retry-After", v)
	}
	now = now.Add(time.Minute)
	if v := gw.countAllowance.take(scopes, gw.limiter.now()); v != nil {
		t.Fatalf("next minute refused: %s", v.message)
	}
}

func TestCountTokens_DisabledKeepsUnknownRoute(t *testing.T) {
	off := false
	gw := newMessagesTestGateway(t, "", "http://127.0.0.1:1")
	gw.cfg.Messages = &MessagesConfig{CountTokens: &off}

	rec := serveCount(gw, countTokensRequest(t, countBody("gpt-test"), "sk-wrong"))
	if rec.Code != http.StatusNotFound || !bytes.Contains(rec.Body.Bytes(), []byte("unknown route")) {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}

	forwarded := false
	gw.cfg.PassthroughUnknown = true
	gw.next = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { forwarded = true })
	serveCount(gw, countTokensRequest(t, countBody("gpt-test"), "sk-wrong"))
	if !forwarded {
		t.Error("passthroughUnknown: request did not reach the next handler")
	}
}

func TestCountTokens_OverAllowanceAnswers429(t *testing.T) {
	gw := newMessagesTestGateway(t, "", "http://127.0.0.1:1")
	u, _, ok := gw.auth.identify(countTokensRequest(t, nil, "sk-alice"))
	if !ok {
		t.Fatal("no user")
	}
	u.limits.RequestsPerMinute = 1
	now := time.Date(2026, 12, 22, 10, 0, 30, 0, time.UTC)
	gw.limiter.nowFn = func() time.Time { return now }

	serveCount(gw, countTokensRequest(t, countBody("gpt-test"), "sk-alice"))
	rec := serveCount(gw, countTokensRequest(t, countBody("gpt-test"), "sk-alice"))

	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "30" || !strings.Contains(rec.Body.String(), `"type":"error"`) {
		t.Fatalf("got %d %q %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
}

func TestCountTokens_ClientCancelIsNotAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // the server sees a disconnect only after the body is read
		cancel()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	capture := captureStderrStart()
	gw := newMessagesTestGateway(t, srv.URL, "")
	serveCount(gw, countTokensRequest(t, countBody("claude-test"), "sk-alice").WithContext(ctx))
	logs := captureStderrStop(capture)

	if strings.Contains(logs, "ERROR") || !strings.Contains(logs, "client canceled request") {
		t.Errorf("logs = %q", logs)
	}
}
