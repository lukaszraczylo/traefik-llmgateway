package traefikllmgateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var anthropicToolIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

const testThoughtSignature = "CiQB+/abc123==\n"

func TestToolCallIDRoundTrip(t *testing.T) {
	for _, base := range []string{"call_1", "a_", "toolu_01-x"} {
		id := encodeToolCallID(base, testThoughtSignature)
		assert.Regexp(t, anthropicToolIDPattern, id)
		gotBase, gotSig := decodeToolCallID(id)
		assert.Equal(t, base, gotBase)
		assert.Equal(t, testThoughtSignature, gotSig)
	}
	for _, id := range []string{"", "call_1", "a__tsig__", "a__tsig__!!"} {
		base, sig := decodeToolCallID(id)
		assert.Equal(t, id, base)
		assert.Empty(t, sig)
	}
	for _, base := range []string{"", "a__tsig", "a__tsig__b", "has space", "01234567890123456789012345678901234567890"} {
		assert.False(t, usableToolCallBaseID(base), base)
	}
}

func geminiCallIDs(t *testing.T, body string) []string {
	t.Helper()
	out, _, err := openAIResponseFromGemini([]byte(body), "m", 1)
	require.NoError(t, err)
	msg := out["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	var ids []string
	for _, tc := range msg["tool_calls"].([]any) {
		ids = append(ids, tc.(map[string]any)["id"].(string))
	}
	return ids
}

func geminiParts(t *testing.T, req map[string]any, content int) []any {
	t.Helper()
	out, err := geminiRequestFromOpenAI(req)
	require.NoError(t, err)
	return out["contents"].([]any)[content].(map[string]any)["parts"].([]any)
}

func assistantCalls(ids ...string) map[string]any {
	calls := []any{}
	for _, id := range ids {
		calls = append(calls, map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "f", "arguments": "{}"}})
	}
	return map[string]any{"role": "assistant", "tool_calls": calls}
}

func TestGeminiThoughtSignatureRoundTrip(t *testing.T) {
	body := `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"functionCall":{"name":"f","args":{}},"thoughtSignature":"c2ln+/=="}]}}]}`
	ids := geminiCallIDs(t, body)
	assert.Regexp(t, anthropicToolIDPattern, ids[0])

	req := map[string]any{"messages": []any{
		map[string]any{"role": "user", "content": "hi"},
		assistantCalls(ids[0]),
		map[string]any{"role": "tool", "tool_call_id": ids[0], "content": "ok"},
	}}
	assert.Equal(t, "c2ln+/==", geminiParts(t, req, 1)[0].(map[string]any)["thoughtSignature"])
}

func TestGeminiStreamCarriesThoughtSignature(t *testing.T) {
	st := newGeminiStreamState("m", 1)
	chunks, err := st.translate(sseEvent{data: []byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"g1","name":"f","args":{}},"thoughtSignature":"abc"}]}}]}`)})
	require.NoError(t, err)
	assert.Contains(t, string(chunks[len(chunks)-1]), encodeToolCallID("g1", "abc"))
}

func TestGeminiSkipValidatorOnlyInCurrentTurn(t *testing.T) {
	req := map[string]any{"messages": []any{
		map[string]any{"role": "user", "content": "one"},
		assistantCalls("old"),
		map[string]any{"role": "tool", "tool_call_id": "old", "content": "ok"},
		map[string]any{"role": "assistant", "content": "done"},
		map[string]any{"role": "user", "content": "two"},
		assistantCalls("toolu_a", "toolu_b"),
		map[string]any{"role": "tool", "tool_call_id": "toolu_a", "content": "ok"},
		map[string]any{"role": "tool", "tool_call_id": "toolu_b", "content": "ok"},
	}}
	assert.NotContains(t, geminiParts(t, req, 1)[0], "thoughtSignature")
	current := geminiParts(t, req, 5)
	assert.Equal(t, "skip_thought_signature_validator", current[0].(map[string]any)["thoughtSignature"])
	assert.NotContains(t, current[1], "thoughtSignature", "Gemini validates only the first parallel call")
}

func TestGeminiSynthesizedCallIDsUniquePerResponse(t *testing.T) {
	body := `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"f","args":{}}},{"functionCall":{"name":"f","args":{}}}]}}]}`
	first, second := geminiCallIDs(t, body), geminiCallIDs(t, body)
	seen := map[string]bool{}
	for _, id := range append(first, second...) {
		assert.False(t, seen[id], id)
		assert.True(t, usableToolCallBaseID(id), id)
		seen[id] = true
	}

	ids := map[string]bool{}
	for i := 0; i < 2; i++ {
		st := newGeminiStreamState("m", 1)
		chunks, err := st.translate(sseEvent{data: []byte(body)})
		require.NoError(t, err)
		ids[string(chunks[1])] = true
	}
	assert.Len(t, ids, 2)
}

func captureBody(t *testing.T, got *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*got = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestThoughtSignatureStrippedForOtherProviders(t *testing.T) {
	id := encodeToolCallID("call_1", "secret-signature")
	req := map[string]any{"model": "m", "messages": []any{
		assistantCalls(id),
		map[string]any{"role": "tool", "tool_call_id": id, "content": "ok"},
	}}
	before, err := json.Marshal(req)
	require.NoError(t, err)

	var got string
	srv := captureBody(t, &got)
	openai := newOpenAIAdapter("o", srv.URL, "k")
	_, err = openai.chatCompletion(context.Background(), httptest.NewRecorder(), req)
	require.NoError(t, err)
	assert.NotContains(t, got, toolSignatureMarker)
	assert.Contains(t, got, `"tool_call_id":"call_1"`)

	after, err := json.Marshal(req)
	require.NoError(t, err)
	assert.JSONEq(t, string(before), string(after), "a failover to Gemini still needs the signature")

	anth, err := anthropicRequestFromOpenAI(req)
	require.NoError(t, err)
	b, err := json.Marshal(anth)
	require.NoError(t, err)
	assert.NotContains(t, string(b), toolSignatureMarker)

	native := withStrippedMessages(map[string]any{"messages": []any{
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": id}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": id}}},
	}}, stripAnthropicMessageSignatures)
	b, err = json.Marshal(native)
	require.NoError(t, err)
	assert.NotContains(t, string(b), toolSignatureMarker)
}
