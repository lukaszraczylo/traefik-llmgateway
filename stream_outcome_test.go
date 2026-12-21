package traefikllmgateway

import (
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func geminiStream(t *testing.T, body string) (string, error) {
	t.Helper()
	rec := httptest.NewRecorder()
	_, err := (&geminiAdapter{}).forwardStream(rec, strings.NewReader(body), "m", false)
	return rec.Body.String(), err
}

func TestGeminiStreamWithoutFinishIsTruncated(t *testing.T) {
	out, err := geminiStream(t, `data: {"candidates":[{"content":{"parts":[{"text":"hi"}]}}]}`+"\n\n")
	assert.True(t, errors.Is(err, errStreamTruncated), "%v", err)
	assert.True(t, errors.Is(err, errUpstream), "%v", err)
	assert.NotContains(t, out, sseDoneMarker)
}

func TestGeminiStreamErrorObjectFails(t *testing.T) {
	out, err := geminiStream(t, `data: {"candidates":[{"finishReason":"STOP"}]}`+"\n\n"+`data: {"error":{"code":500,"message":"boom"}}`+"\n\n")
	require.Error(t, err)
	assert.True(t, errors.Is(err, errUpstream))
	assert.Contains(t, err.Error(), "boom")
	assert.NotContains(t, out, sseDoneMarker)
}

const anthropicPartialStream = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"x\",\"model\":\"m\"}}\n\n" +
	"event: content_block_delta\ndata: {\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n"

const anthropicErrorEvent = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"

func anthropicStreams(body string) map[string]func() (string, error) {
	return map[string]func() (string, error){
		"chat": func() (string, error) {
			rec := httptest.NewRecorder()
			_, err := (&anthropicAdapter{}).forwardStream(rec, strings.NewReader(body), "m", false)
			return rec.Body.String(), err
		},
		"messages": func() (string, error) {
			rec := httptest.NewRecorder()
			_, err := relayAnthropicMessagesStream(rec, io.NopCloser(strings.NewReader(body)), "m")
			return rec.Body.String(), err
		},
	}
}

func TestAnthropicStreamWithoutStopReasonIsTruncated(t *testing.T) {
	for name, run := range anthropicStreams(anthropicPartialStream) {
		out, err := run()
		assert.True(t, errors.Is(err, errStreamTruncated), "%s: %v", name, err)
		assert.True(t, errors.Is(err, errUpstream), "%s: %v", name, err)
		assert.NotContains(t, out, sseDoneMarker, name)
	}
}

func TestAnthropicStreamCompletesOnStopReasonOrMessageStop(t *testing.T) {
	for _, tail := range []string{
		"event: message_delta\ndata: {\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	} {
		for name, run := range anthropicStreams(anthropicPartialStream + tail) {
			_, err := run()
			assert.NoError(t, err, name)
		}
	}
}

func TestAnthropicErrorEventRelayedOnce(t *testing.T) {
	for name, run := range anthropicStreams(anthropicPartialStream + anthropicErrorEvent) {
		out, err := run()
		assert.True(t, errors.Is(err, errStreamErrorRelayed), "%s: %v", name, err)
		assert.True(t, errors.Is(err, errUpstream), "%s: %v", name, err)
		assert.Equal(t, 1, strings.Count(out, "Overloaded"), name)
	}
}
