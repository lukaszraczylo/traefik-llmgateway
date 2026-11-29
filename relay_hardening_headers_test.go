package traefikllmgateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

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
