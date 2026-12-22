package traefikllmgateway

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCachedUsageReadsAnthropicFields(t *testing.T) {
	got := cachedUsage([]byte(`{"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}}`))
	assert.Equal(t, usage{prompt: 15, completion: 5, cached: 3, cacheWrite: 2}, got)
	got = cachedUsage([]byte(`{"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	assert.Equal(t, usage{prompt: 10, completion: 5}, got)
}

func TestAnthropicMessageDeltaUsageIsCumulative(t *testing.T) {
	stream := func(delta string) string {
		return "event: message_start\ndata: {\"message\":{\"id\":\"x\",\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":4,\"cache_creation_input_tokens\":2,\"output_tokens\":1}}}\n\n" +
			"event: message_delta\ndata: {\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":" + delta + "}\n\n"
	}
	for delta, want := range map[string]usage{
		`{"output_tokens":7}`: {prompt: 16, completion: 7, cached: 4, cacheWrite: 2},
		`{"input_tokens":30,"cache_read_input_tokens":8,"cache_creation_input_tokens":3,"output_tokens":7}`: {prompt: 41, completion: 7, cached: 8, cacheWrite: 3},
	} {
		native, err := relayAnthropicMessagesStream(httptest.NewRecorder(), strings.NewReader(stream(delta)), "m")
		require.NoError(t, err)
		chat, err := (&anthropicAdapter{}).forwardStream(httptest.NewRecorder(), strings.NewReader(stream(delta)), "m", false)
		require.NoError(t, err)
		for _, got := range []usage{native, chat} {
			assert.Equal(t, want.prompt, got.prompt, delta)
			assert.Equal(t, want.completion, got.completion, delta)
			assert.Equal(t, want.cached, got.cached, delta)
			assert.Equal(t, want.cacheWrite, got.cacheWrite, delta)
		}
	}
}

const cachedDetails = `"prompt_tokens_details":{"cached_tokens":4}`

func TestTranslatedChatResponsesReportCachedTokens(t *testing.T) {
	anth, _, err := openAIResponseFromAnthropic([]byte(`{"usage":{"input_tokens":6,"cache_read_input_tokens":4,"output_tokens":1}}`), "m", 1)
	require.NoError(t, err)
	assert.Contains(t, toJSON(t, anth), cachedDetails)

	gem, _, err := openAIResponseFromGemini([]byte(`{"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":4}}`), "m", 1)
	require.NoError(t, err)
	assert.Contains(t, toJSON(t, gem), cachedDetails)

	as := newAnthropicStreamState("m", 1)
	as.u = usage{prompt: 10, cached: 4}
	assert.Contains(t, string(as.usageChunk()), cachedDetails)
	gs := newGeminiStreamState("m", 1)
	gs.u = usage{prompt: 10, cached: 4}
	assert.Contains(t, string(gs.usageChunk()), cachedDetails)
}

func TestTranslatedMessagesReportCacheRead(t *testing.T) {
	const want = `"cache_read_input_tokens":4,"input_tokens":6`
	body := `{"choices":[{"finish_reason":"stop","message":{"content":"x"}}],"usage":{"prompt_tokens":10,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":4}}}`
	out, err := anthropicResponseFromOpenAI([]byte(body), "m")
	require.NoError(t, err)
	assert.Contains(t, toJSON(t, out), want)

	for _, contentType := range []string{"text/event-stream", "application/json"} {
		rec := httptest.NewRecorder()
		aw := newAnthropicStreamWriter(rec, "m")
		aw.Header().Set("Content-Type", contentType)
		if contentType == "application/json" {
			_, err = aw.Write([]byte(body))
			require.NoError(t, err)
		}
		require.NoError(t, aw.finish(usage{prompt: 10, completion: 1, cached: 4}))
		assert.Contains(t, rec.Body.String(), want, contentType)
	}
}
