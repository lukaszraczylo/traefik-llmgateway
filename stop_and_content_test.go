package traefikllmgateway

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestToolResultImagesFollowAllToolMessages(t *testing.T) {
	image := map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "AA"}}
	result := func(id string) map[string]any {
		return map[string]any{"type": "tool_result", "tool_use_id": id, "content": []any{map[string]any{"type": "text", "text": id}, image}}
	}
	part := `{"image_url":{"url":"data:image/png;base64,AA"},"type":"image_url"}`
	tools := `{"content":"a","role":"tool","tool_call_id":"a"},{"content":"b","role":"tool","tool_call_id":"b"}`

	out, _, err := openAIMessagesFromAnthropic("user", []any{result("a"), result("b")})
	require.NoError(t, err)
	assert.Equal(t, `[`+tools+`,{"content":[`+part+`,`+part+`],"role":"user"}]`, toJSON(t, out))

	out, _, err = openAIMessagesFromAnthropic("user", []any{result("a"), result("b"), map[string]any{"type": "text", "text": "look"}})
	require.NoError(t, err)
	assert.Equal(t, `[`+tools+`,{"content":[`+part+`,`+part+`,{"text":"look","type":"text"}],"role":"user"}]`, toJSON(t, out))
}

func TestLengthWithPartialArgumentsIsMaxTokens(t *testing.T) {
	body := `{"choices":[{"finish_reason":"length","message":{"content":"x","tool_calls":[{"id":"a","function":{"name":"f","arguments":"{\"a\":"}}]}}]}`
	out, err := anthropicResponseFromOpenAI([]byte(body), "m")
	require.NoError(t, err)
	assert.Equal(t, "max_tokens", out["stop_reason"])
	assert.Equal(t, `[{"text":"x","type":"text"}]`, toJSON(t, out["content"]))

	_, err = anthropicResponseFromOpenAI([]byte(strings.Replace(body, "length", "tool_calls", 1)), "m")
	assert.Error(t, err, "partial arguments are only expected on a length stop")
}

func TestStopReasonMaps(t *testing.T) {
	assert.Equal(t, "length", anthropicFinishReason("model_context_window_exceeded"))
	assert.Equal(t, "refusal", anthropicStopReasonFromOpenAI("content_filter"))
}

func TestGeminiMalformedFunctionCallFails(t *testing.T) {
	body := `{"candidates":[{"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":7}}`
	_, u, err := openAIResponseFromGemini([]byte(body), "m", 1)
	assert.True(t, errors.Is(err, errUpstream), "%v", err)
	assert.Equal(t, int64(7), u.prompt, "the provider billed the tokens")

	rec := httptest.NewRecorder()
	u, err = (&geminiAdapter{}).forwardStream(rec, strings.NewReader("data: "+body+"\n\n"), "m", false)
	assert.True(t, errors.Is(err, errUpstream), "%v", err)
	assert.Equal(t, int64(7), u.prompt)
	assert.NotContains(t, rec.Body.String(), `"stop"`)
}

func TestAssistantTurnWithoutContent(t *testing.T) {
	req := func(assistant map[string]any) map[string]any {
		assistant["role"] = "assistant"
		return map[string]any{"messages": []any{map[string]any{"role": "user", "content": "q"}, assistant}}
	}
	for _, refused := range []map[string]any{
		{"content": nil, "refusal": "no"},
		{"content": "", "refusal": "no"},
		{"content": []any{map[string]any{"type": "refusal", "refusal": "no"}}},
	} {
		a, err := anthropicRequestFromOpenAI(req(refused))
		require.NoError(t, err)
		assert.Contains(t, toJSON(t, a), `{"content":[{"text":"no","type":"text"}],"role":"assistant"}`)
		g, err := geminiRequestFromOpenAI(req(refused))
		require.NoError(t, err)
		assert.Contains(t, toJSON(t, g), `{"parts":[{"text":"no"}],"role":"model"}`)
	}

	a, err := anthropicRequestFromOpenAI(req(map[string]any{"content": nil}))
	require.NoError(t, err)
	assert.Len(t, a["messages"], 1)
	g, err := geminiRequestFromOpenAI(req(map[string]any{"content": nil}))
	require.NoError(t, err)
	assert.Len(t, g["contents"], 1)
}
