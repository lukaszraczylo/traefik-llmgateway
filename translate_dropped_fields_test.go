package traefikllmgateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dropGateway fronts an upstream that records each body and refuses one with output_config when strict.
func dropGateway(t *testing.T, providerType, model, reply string, strict bool) (*Gateway, *[]string) {
	t.Helper()
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.Header().Set("Content-Type", "application/json")
		if strict && strings.Contains(string(b), "output_config") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"output_config.format.schema: unsupported"}}`)
			return
		}
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return newStreamBillingGateway(t, providerType, srv.URL, model), &bodies
}

const (
	anthropicOKReply = `{"id":"m1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	geminiOKReply    = `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}`
)

func postJSON(t *testing.T, gw *Gateway, path string, body map[string]any) (*httptest.ResponseRecorder, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	log := captureStderr(t, func() { gw.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, path, "sk-alice", body)) })
	return rec, log
}

func TestUnsupportedFieldsAreDroppedWithAWarning(t *testing.T) {
	chat := func(extra string, v any) map[string]any {
		return map[string]any{"model": "claude-x", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
			"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "f"}}}, extra: v}
	}
	t.Run("anthropic json_object", func(t *testing.T) {
		gw, bodies := dropGateway(t, providerTypeAnthropic, "claude-x", anthropicOKReply, false)
		rec, log := postJSON(t, gw, "/v1/chat/completions", chat("response_format", map[string]any{"type": "json_object"}))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.NotContains(t, (*bodies)[0], "output_config")
		assert.Contains(t, log, `"response_format"`)
	})
	t.Run("anthropic refuses the schema", func(t *testing.T) {
		gw, bodies := dropGateway(t, providerTypeAnthropic, "claude-x", anthropicOKReply, true)
		rec, log := postJSON(t, gw, "/v1/chat/completions", chat("response_format", testJSONSchemaFormat))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Len(t, *bodies, 2)
		assert.Contains(t, (*bodies)[0], "output_config")
		assert.NotContains(t, (*bodies)[1], "output_config")
		assert.Contains(t, log, `"response_format"`)
	})
	t.Run("gemini parallel_tool_calls", func(t *testing.T) {
		gw, _ := dropGateway(t, providerTypeGemini, "gemini-x", geminiOKReply, false)
		body := chat("parallel_tool_calls", false)
		body["model"] = "gemini-x"
		rec, log := postJSON(t, gw, "/v1/chat/completions", body)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, log, `"parallel_tool_calls"`)
	})
	messages := func(model string) map[string]any {
		return map[string]any{"model": model, "max_tokens": 5, "messages": []any{map[string]any{"role": "user", "content": "hi"}},
			"tools":       []any{map[string]any{"name": "f", "input_schema": testSchema}},
			"tool_choice": map[string]any{"type": "auto", "disable_parallel_tool_use": true}}
	}
	t.Run("messages to gemini", func(t *testing.T) {
		gw, _ := dropGateway(t, providerTypeGemini, "gemini-x", geminiOKReply, false)
		rec, log := postJSON(t, gw, "/v1/messages", messages("gemini-x"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, log, `"parallel_tool_calls"`)
	})
	t.Run("messages to openai honours it", func(t *testing.T) {
		gw, bodies := dropGateway(t, providerTypeOpenAI, "gpt-x", `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`, false)
		rec, _ := postJSON(t, gw, "/v1/messages", messages("gpt-x"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, (*bodies)[0], `"parallel_tool_calls":false`)
	})
}

func TestGeminiFailureFinishReasons(t *testing.T) {
	for _, reason := range []string{"MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL", "TOO_MANY_TOOL_CALLS", "MISSING_THOUGHT_SIGNATURE",
		"MALFORMED_RESPONSE", "OTHER", "IMAGE_OTHER", "NO_IMAGE", "PUP_LIMITED_DISABLED"} {
		t.Run(reason, func(t *testing.T) {
			gw, _ := dropGateway(t, providerTypeGemini, "gemini-x", strings.Replace(geminiOKReply, "STOP", reason, 1), false)
			rec, _ := postJSON(t, gw, "/v1/chat/completions", map[string]any{"model": "gemini-x", "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
			assert.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
		})
	}
	for reason, want := range map[string]string{
		"CONTINUATION": "length", "LANGUAGE": "content_filter", "IMAGE_SAFETY": "content_filter",
		"IMAGE_PROHIBITED_CONTENT": "content_filter", "IMAGE_RECITATION": "content_filter", "ESCALATION": "content_filter",
		"A_FUTURE_VALUE": "stop",
	} {
		assert.Equal(t, want, geminiFinishReason(reason, false), reason)
	}
}

func TestMediaJSONKeepsLargeIntegers(t *testing.T) {
	gw, bodies := dropGateway(t, providerTypeOpenAI, "img", `{"data":[]}`, false)
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"img","prompt":"p","seed":9007199254740993}`))
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, (*bodies)[0], "9007199254740993")
}
