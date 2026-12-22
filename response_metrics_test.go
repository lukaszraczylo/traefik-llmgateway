package traefikllmgateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResponseMetrics(t *testing.T) {
	cut := false
	gw, _ := newLogGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		if !cut {
			_, _ = io.WriteString(w, upstreamReply)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		panic(http.ErrAbortHandler)
	}, func(c *Config) { c.Metrics = &MetricsConfig{Enabled: true} })

	call := func(method, path, key, body string) {
		gw.ServeHTTP(httptest.NewRecorder(), logRequest(method, path, key, body))
	}
	call("GET", "/v1/models", "sk-alice-secret", "")
	call("GET", "/v1/models", "sk-wrong", "")
	call("GET", "/SECRET-PATH", "", "")
	cut = true
	call("POST", "/openai/v1/chat/completions", "sk-alice-secret", `{"model":"m1","stream":true}`)

	out := string(gw.renderMetrics())
	for _, want := range []string{
		`llmgateway_responses_total{endpoint="models",code_class="2xx",stream="false"} 1`,
		`llmgateway_responses_total{endpoint="models",code_class="4xx",stream="false"} 1`,
		`llmgateway_responses_total{endpoint="unknown",code_class="4xx",stream="false"} 1`,
		`llmgateway_responses_total{endpoint="passthrough",code_class="stream_cut",stream="true"} 1`,
		`llmgateway_response_duration_seconds_count{endpoint="models",stream="false"} 2`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics lack %s", want)
		}
	}
	if strings.Contains(out, "SECRET-PATH") {
		t.Error("a client path became a label")
	}
}

func TestCodeClass(t *testing.T) {
	for status, want := range map[int]string{0: "canceled", 200: "2xx", 302: "3xx", 404: "4xx", 504: "5xx"} {
		if got := codeClass(status, false); got != want {
			t.Errorf("codeClass(%d) = %s, want %s", status, got, want)
		}
	}
}
