package traefikllmgateway

import (
	"net/http"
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
