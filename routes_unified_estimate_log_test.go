package traefikllmgateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func estimateLogFor(t *testing.T, providerType, model string, frames []string) string {
	t.Helper()
	srv := hangupServer(t, "text/event-stream", frames)
	defer srv.Close()
	gw := newStreamBillingGateway(t, providerType, srv.URL, model)
	body := map[string]any{"model": model, "stream": true, "max_tokens": 100, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	return captureStderr(t, func() {
		gw.ServeHTTP(newRecordingWriter(), newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))
	})
}

func TestEstimatedUsageLog_NamesWhatWasEstimated(t *testing.T) {
	t.Run("completion only", func(t *testing.T) {
		out := estimateLogFor(t, providerTypeAnthropic, "claude-test", anthropicFrames(20, false))
		if !strings.Contains(out, "logged as estimated (completion tokens derived from streamed output size") {
			t.Errorf("log = %q, want completion-only estimate", out)
		}
		if strings.Contains(out, "prompt tokens derived from request body size") {
			t.Errorf("log claims the prompt was estimated: %q", out)
		}
	})
	t.Run("prompt and completion", func(t *testing.T) {
		out := estimateLogFor(t, providerTypeOpenAI, "gpt-test", openAIContentFrames(12))
		if !strings.Contains(out, "prompt tokens derived from request body size, completion tokens from streamed output size") {
			t.Errorf("log = %q, want prompt and completion estimate", out)
		}
	})
}

func TestEstimatedUsageLog_GeminiEmbeddingsNamesInputEstimate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"embedding":{"values":[0.1,0.2]}}`))
	}))
	defer srv.Close()
	gw := newStreamBillingGateway(t, providerTypeGemini, srv.URL, "text-embedding-004")
	body := map[string]any{"model": "text-embedding-004", "input": "hello world"}
	out := captureStderr(t, func() {
		gw.ServeHTTP(httptest.NewRecorder(), newUnifiedRequest(t, http.MethodPost, "/v1/embeddings", "sk-alice", body))
	})
	if !strings.Contains(out, "logged as estimated (prompt tokens estimated by the adapter from the input text size") {
		t.Errorf("log = %q, want the adapter input estimate message", out)
	}
	if strings.Contains(out, "derived from sizes") {
		t.Errorf("log fell through to the vague default: %q", out)
	}
}
