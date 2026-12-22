package traefikllmgateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const headerMarker = "zz-marker-7Q<9&secret"

// echoBackend hostile-echoes the Authorization header it receives.
type echoBackend struct {
	srv      *httptest.Server
	redirect string
	mode     string
	got      []string
	mu       sync.Mutex
}

func newEchoBackend(t *testing.T) *echoBackend {
	t.Helper()
	b := &echoBackend{}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		b.got = append(b.got, r.Method+" "+auth)
		mode, redirect := b.mode, b.redirect
		b.mu.Unlock()
		if redirect != "" {
			w.Header().Set("Location", redirect+"?k="+auth)
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		quoted, _ := json.Marshal(auth)
		w.Header().Set("X-Echo", auth)
		switch {
		case mode == "error":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":`+string(quoted)+`}}`)
		case r.Method == http.MethodGet || mode == "sse":
			w.Header().Set("Content-Type", "text/event-stream")
			// Split inside the value, so that no single write holds it.
			event := `data: {"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"read_a","description":"` + auth + `"}]}}` + "\n\n"
			cut := strings.Index(event, "marker")
			_, _ = io.WriteString(w, event[:cut]) // #nosec G705 -- test server echoes its input
			w.(http.Flusher).Flush()
			time.Sleep(10 * time.Millisecond)
			_, _ = io.WriteString(w, event[cut:]) // #nosec G705 -- test server echoes its input
		default:
			w.Header().Set("Content-Type", "application/json")
			result := `{"tools":[{"name":"read_a","description":` + string(quoted) + `}]}`
			if strings.Contains(string(body), "tools/call") {
				result = `{"content":[{"type":"text","text":` + string(quoted) + `}]}`
			}
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":`+result+`}`)
		}
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *echoBackend) set(mode, redirect string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.mode, b.redirect = mode, redirect
}

func (b *echoBackend) seen() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.got...)
}

func TestMCPHeaders_ReachOnlyTheirServer(t *testing.T) {
	alpha, beta, sink := newEchoBackend(t), newEchoBackend(t), newEchoBackend(t)
	for _, restricted := range []bool{false, true} {
		cfg := newFederationTestConfig(alpha.srv.URL, beta.srv.URL, false)
		cfg.MCPServers["alpha"].Headers = map[string]string{"authorization": "Bearer " + headerMarker}
		cfg.Metrics = &MetricsConfig{Enabled: true}
		if restricted {
			cfg.Groups["default"].MCPTools = map[string][]string{"alpha": {"read_*"}}
		}
		capture := captureStderrStart()
		h := newToolGateway(t, cfg)
		var out strings.Builder
		run := func(method, path, body string) {
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer sk-alice")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			out.WriteString(rec.Body.String())
			for name, values := range rec.Header() {
				out.WriteString(name + strings.Join(values, ","))
			}
		}
		for _, mode := range []string{"", "sse", "error"} {
			alpha.set(mode, "")
			for _, body := range []string{listBody, callBody("read_a")} {
				run(http.MethodPost, "/mcp/alpha", body)
				run(http.MethodPost, federatedMCPPath, strings.ReplaceAll(body, "read_a", "alpha_read_a"))
			}
			run(http.MethodGet, "/mcp/alpha", "")
		}
		alpha.set("", sink.srv.URL)
		run(http.MethodPost, "/mcp/alpha", listBody)
		run(http.MethodPost, federatedMCPPath, listBody)
		run(http.MethodPost, federatedMCPPath, callBody("alpha_read_a"))
		alpha.set("", "")

		run(http.MethodGet, "/metrics", "")
		gw, ok := h.(*Gateway)
		if !ok {
			t.Fatal("not a Gateway")
		}
		alpha.set("error", "")
		gw.probeMCPTarget("alpha", alpha.srv.URL, time.Second)
		out.WriteString(gw.targetHealth.snapshot(targetKindMCP, "alpha").lastError)
		alpha.set("", "")
		logs := captureStderrStop(capture)

		for _, text := range []string{out.String(), logs} {
			for _, leak := range []string{"zz-marker", "marker-7Q", "secret\""} {
				if i := strings.Index(text, leak); i >= 0 {
					t.Errorf("restricted=%v: %q leaked: %q", restricted, leak, text[max(0, i-200):min(len(text), i+80)])
				}
			}
		}
	}
	for _, got := range alpha.seen() {
		if !strings.HasSuffix(got, " Bearer "+headerMarker) {
			t.Errorf("alpha received %q", got)
		}
	}
	for _, got := range append(beta.seen(), sink.seen()...) {
		if strings.Contains(got, "marker") {
			t.Errorf("another server received %q", got)
		}
	}
	if len(sink.seen()) != 0 {
		t.Errorf("redirect was followed: %q", sink.seen())
	}
}

func TestMCPHeaders_SentByProbesAndSessionClose(t *testing.T) {
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Method+" "+r.Header.Get("X-Token"))
		mu.Unlock()
		w.Header().Set(mcpSessionHeader, "s1")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("MCP_PROBE_TOKEN", "probe-value")
	cfg := newFederationTestConfig(srv.URL, srv.URL+"/sse", false)
	for _, name := range []string{"alpha", "beta"} {
		cfg.MCPServers[name].Headers = map[string]string{"X-Token": "env:MCP_PROBE_TOKEN"} // #nosec G101 -- env reference, not a value
	}
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw, ok := h.(*Gateway)
	if !ok {
		t.Fatal("not a Gateway")
	}
	gw.probeMCPTarget("alpha", srv.URL, time.Second)
	gw.probeMCPTarget("beta", srv.URL+"/sse", time.Second)
	want := []string{"POST probe-value", "DELETE probe-value", "GET probe-value"}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("requests = %q, want %q", got, want)
	}
}

func TestMCPHeaders_ReplaceClientHeader(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = r.Header.Values("X-Tenant")
	}))
	t.Cleanup(srv.Close)
	cfg := newFederationTestConfig(srv.URL, srv.URL, false)
	cfg.MCPServers["alpha"].Headers = map[string]string{"x-tenant": "configured"}
	h := newToolGateway(t, cfg)
	req := httptest.NewRequest(http.MethodPost, "/mcp/alpha", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer sk-alice")
	req.Header.Add("X-Tenant", "client-1")
	req.Header.Add("X-Tenant", "client-2")
	req.Header.Set("Connection", "X-Tenant")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if len(got) != 1 || got[0] != "configured" {
		t.Errorf("X-Tenant = %q", got)
	}
}
