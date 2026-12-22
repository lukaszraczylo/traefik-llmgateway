package traefikllmgateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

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

const truncatedContentChunk = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hi\"}}]}\n\n"

func TestOpenAIForwardStream_Truncation(t *testing.T) {
	const finishChunk = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	const done = "data: [DONE]\n\n"
	tests := []struct {
		name      string
		body      string
		truncated bool
	}{
		{"finish and DONE", truncatedContentChunk + finishChunk + done, false},
		{"finish without DONE", truncatedContentChunk + finishChunk, false},
		{"DONE without finish", truncatedContentChunk + done, false},
		{"neither finish nor DONE", truncatedContentChunk, true},
		{"no events at all", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			_, err := (&openaiAdapter{}).forwardStream(rec, strings.NewReader(tt.body), false)
			if !tt.truncated {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, errors.Is(err, errStreamTruncated), "err = %v, want errStreamTruncated", err)
			assert.True(t, errors.Is(err, errUpstream), "a truncated stream is an upstream failure")
			assert.NotContains(t, rec.Body.String(), "[DONE]", "a truncated stream must not look finished")
		})
	}
}

// truncatingServer answers with an event-stream that ends cleanly after
// chunks, with no finish_reason and no [DONE].
func truncatingServer(chunks ...string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, c := range chunks {
			_, _ = w.Write([]byte(c))
		}
		w.(http.Flusher).Flush()
	}))
}

func TestHandleChat_TruncatedStreamBeforeOutput_FailsOver(t *testing.T) {
	var betaCalls int64
	alphaSrv := truncatingServer()
	defer alphaSrv.Close()
	betaSrv := countingServer(http.StatusOK, successRespBody, &betaCalls)
	defer betaSrv.Close()

	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), twoProviderFailoverConfig(alphaSrv, betaSrv), "llmgw")
	require.NoError(t, err)

	body := map[string]any{"model": "shared", "stream": true, "messages": []any{}}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int64(1), atomic.LoadInt64(&betaCalls), "an empty truncated stream must fail over")
	assert.Contains(t, rec.Body.String(), "chatcmpl-ok", "the client gets beta's answer")
}

func TestHandleChat_TruncatedStreamAfterOutput_EndsWithErrorEvent(t *testing.T) {
	var betaCalls int64
	alphaSrv := truncatingServer(truncatedContentChunk)
	defer alphaSrv.Close()
	betaSrv := countingServer(http.StatusOK, successRespBody, &betaCalls)
	defer betaSrv.Close()

	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), twoProviderFailoverConfig(alphaSrv, betaSrv), "llmgw")
	require.NoError(t, err)

	body := map[string]any{"model": "shared", "stream": true, "messages": []any{}}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))

	const wantErrEvent = "data: {\"error\":{\"message\":\"upstream stream ended before the response finished\",\"type\":\"server_error\"}}\n\n"
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, truncatedContentChunk+wantErrEvent, rec.Body.String())
	assert.Equal(t, int64(0), atomic.LoadInt64(&betaCalls), "no failover once output reached the client")
}

func TestHandleMessages_Stream_TruncatedUpstreamEndsWithErrorEvent(t *testing.T) {
	srv := sseUpstream(t, nil, nil, "data: {\"id\":\"chatcmpl-9\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n")
	defer srv.Close()
	gw := newMessagesTestGateway(t, "", srv.URL)

	evs := parseAnthropicEvents(t, serveMessages(t, gw, streamMessagesBody("gpt-test")).Body.String())
	names := eventNames(evs)
	if len(names) == 0 || names[len(names)-1] != "error" {
		t.Fatalf("events = %v, want the stream to end with an error event", names)
	}
	for _, n := range names {
		if n == "message_stop" {
			t.Fatal("a truncated stream must not send message_stop")
		}
	}
}

func TestRouter_TruncatedStreamBeforeOutputEscalates(t *testing.T) {
	alphaSrv := truncatingServer()
	defer alphaSrv.Close()
	a := &routerBackend{srv: alphaSrv}
	b := newRouterBackend(200, successRespBody)
	c := newRouterBackend(200, successRespBody)
	defer closeBackends(b, c)
	h, _ := buildRouterGateway(t, routerTestConfig(a, b, c, threeTiers()))

	rec := routerChat(t, h, routerName, "hi", map[string]any{"stream": true})
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "chatcmpl-ok", "the next tier answers")
	assert.Equal(t, int64(1), b.count()+c.count(), "exactly one later tier serves the request")
}

// cancelAfterWriter cancels the request context once it has received n writes, as a client hanging up mid-stream does.
type cancelAfterWriter struct {
	*recordingWriter
	cancel context.CancelFunc
	n      int
}

func (c *cancelAfterWriter) Write(b []byte) (int, error) {
	n, err := c.recordingWriter.Write(b)
	if len(c.events) >= c.n {
		c.cancel()
	}
	return n, err
}

func TestOpenAIStreamClientCancel_BillsEstimatedCompletion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		for _, f := range openAIContentFrames(200) {
			if _, err := w.Write([]byte(f)); err != nil {
				return
			}
			fl.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}))
	defer srv.Close()
	gw := newStreamBillingGateway(t, providerTypeOpenAI, srv.URL, "gpt-test")
	body := map[string]any{"model": "gpt-test", "stream": true, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body).WithContext(ctx)
	w := &cancelAfterWriter{recordingWriter: newRecordingWriter(), n: 6, cancel: cancel}
	out := captureStderr(t, func() { gw.ServeHTTP(w, req) })

	in, tokOut := aliceTokens(gw)
	if in <= 0 || tokOut <= 0 {
		t.Fatalf("tokin/tokout = %d/%d, want both > 0 after a client cancel that followed forwarded output", in, tokOut)
	}
	if !strings.Contains(out, "logged as estimated (prompt tokens derived from request body size, completion tokens from streamed output size") {
		t.Errorf("the estimated flag did not reach the accounting step; log = %q", out)
	}
}

// hangupServer writes frames, flushes, then closes the connection without a terminator.
func hangupServer(t *testing.T, contentType string, frames []string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(http.StatusOK)
		fl, ok := w.(http.Flusher)
		if !ok {
			t.Error("upstream writer cannot flush")
			return
		}
		for _, f := range frames {
			_, _ = w.Write([]byte(f))
			fl.Flush()
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("upstream writer cannot hijack")
			return
		}
		if conn, _, err := hj.Hijack(); err == nil {
			_ = conn.Close()
		}
	}))
}

func newStreamBillingGateway(t *testing.T, providerType, baseURL, model string) *Gateway {
	t.Helper()
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"up": {Type: providerType, BaseURL: baseURL, APIKey: "k", Models: []string{model}},
	}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: &LimitsConfig{}}}}
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw, ok := h.(*Gateway)
	if !ok {
		t.Fatal("handler is not *Gateway")
	}
	return gw
}

func aliceTokens(gw *Gateway) (int64, int64) {
	in, _ := gw.limiter.getCounter("user", "alice", metricTokIn, windowDay, time.Now())
	out, _ := gw.limiter.getCounter("user", "alice", metricTokOut, windowDay, time.Now())
	return in, out
}

func openAIContentFrames(n int) []string {
	frames := make([]string, 0, n)
	for i := 0; i < n; i++ {
		frames = append(frames, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"delta":{"content":"hello world, this is a chunk of text "}}]}`+"\n\n")
	}
	return frames
}

func anthropicFrames(deltas int, withMessageDelta bool) []string {
	frames := []string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":100}}}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
	}
	for i := 0; i < deltas; i++ {
		frames = append(frames, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello world, this is a chunk of text \"}}\n\n")
	}
	if withMessageDelta {
		frames = append(frames,
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5000}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}
	return frames
}

func TestOpenAIStreamHangup_BillsEstimatedCompletion(t *testing.T) {
	srv := hangupServer(t, "text/event-stream", openAIContentFrames(12))
	defer srv.Close()
	gw := newStreamBillingGateway(t, providerTypeOpenAI, srv.URL, "gpt-test")
	body := map[string]any{"model": "gpt-test", "stream": true, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	gw.ServeHTTP(newRecordingWriter(), newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))
	in, out := aliceTokens(gw)
	if in <= 0 || out <= 0 {
		t.Fatalf("tokin/tokout = %d/%d, want both > 0 after a hang-up that followed forwarded output", in, out)
	}
}

func TestOpenAIStreamFullRead_BillsReportedUsage(t *testing.T) {
	frames := append(openAIContentFrames(3),
		`data: {"id":"c1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":9,"completion_tokens":3000}}`+"\n\n",
		"data: [DONE]\n\n")
	srv := hangupServer(t, "text/event-stream", frames)
	defer srv.Close()
	gw := newStreamBillingGateway(t, providerTypeOpenAI, srv.URL, "gpt-test")
	body := map[string]any{"model": "gpt-test", "stream": true, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	gw.ServeHTTP(newRecordingWriter(), newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))
	if in, out := aliceTokens(gw); in != 9 || out != 3000 {
		t.Fatalf("tokin/tokout = %d/%d, want 9/3000", in, out)
	}
}

func TestAnthropicChatStreamHangup_BillsEstimatedCompletion(t *testing.T) {
	srv := hangupServer(t, "text/event-stream", anthropicFrames(20, false))
	defer srv.Close()
	gw := newStreamBillingGateway(t, providerTypeAnthropic, srv.URL, "claude-test")
	body := map[string]any{"model": "claude-test", "stream": true, "max_tokens": 100, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	gw.ServeHTTP(newRecordingWriter(), newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))
	in, out := aliceTokens(gw)
	if in != 100 || out <= 0 {
		t.Fatalf("tokin/tokout = %d/%d, want 100 / >0", in, out)
	}
}

func TestAnthropicMessagesRelayHangup_BillsEstimatedCompletion(t *testing.T) {
	srv := hangupServer(t, "text/event-stream", anthropicFrames(20, false))
	defer srv.Close()
	gw := newStreamBillingGateway(t, providerTypeAnthropic, srv.URL, "claude-test")
	body := map[string]any{"model": "claude-test", "stream": true, "max_tokens": 100, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	gw.ServeHTTP(httptest.NewRecorder(), newMessagesRequest(t, body, "x-api-key", "sk-alice"))
	in, out := aliceTokens(gw)
	if in != 100 || out <= 0 {
		t.Fatalf("tokin/tokout = %d/%d, want 100 / >0", in, out)
	}
}

func TestAnthropicStreamFullRead_BillsReportedUsage(t *testing.T) {
	srv := hangupServer(t, "text/event-stream", anthropicFrames(3, true))
	defer srv.Close()
	gw := newStreamBillingGateway(t, providerTypeAnthropic, srv.URL, "claude-test")
	body := map[string]any{"model": "claude-test", "stream": true, "max_tokens": 100, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	gw.ServeHTTP(newRecordingWriter(), newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))
	if in, out := aliceTokens(gw); in != 100 || out != 5000 {
		t.Fatalf("tokin/tokout = %d/%d, want 100/5000", in, out)
	}
}

func TestAnthropicStreamState_UsageOnAbortKeepsReportedCompletion(t *testing.T) {
	st := newAnthropicStreamState("m", 1)
	for _, ev := range []sseEvent{
		{event: "message_start", data: []byte(`{"message":{"id":"x","usage":{"input_tokens":10}}}`)},
		{event: "content_block_delta", data: []byte(`{"index":0,"delta":{"type":"text_delta","text":"abcdefgh"}}`)},
	} {
		if _, err := st.translate(ev); err != nil {
			t.Fatal(err)
		}
	}
	if u := st.usageOnAbort(); u.completion != 2 || !u.estimated {
		t.Fatalf("before message_delta: completion=%d estimated=%v, want 2/true", u.completion, u.estimated)
	}
	if _, err := st.translate(sseEvent{event: "message_delta", data: []byte(`{"delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":77}}`)}); err != nil {
		t.Fatal(err)
	}
	if u := st.usageOnAbort(); u.completion != 77 || u.estimated {
		t.Fatalf("after message_delta: completion=%d estimated=%v, want 77/false", u.completion, u.estimated)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("hang-up") }

// Pin only: Gemini reports usageMetadata on every chunk, so an abort keeps the last one.
func TestGeminiStreamHangup_PinsLastUsageMetadata(t *testing.T) {
	a, err := newGeminiAdapter("p1", "http://unused", "k")
	if err != nil {
		t.Fatal(err)
	}
	frame := fmt.Sprintf("data: %s\n\n", `{"candidates":[{"content":{"role":"model","parts":[{"text":"hello there"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4}}`)
	u, err := a.forwardStream(httptest.NewRecorder(), io.MultiReader(strings.NewReader(frame), failingReader{}), "g", false)
	if err == nil {
		t.Fatal("want a stream error")
	}
	if u.prompt != 10 || u.completion != 4 {
		t.Fatalf("usage = %d/%d, want 10/4 (report to integrator if completion is 0)", u.prompt, u.completion)
	}
}

const hangupText40 = "0123456789012345678901234567890123456789"

func deltaFrames(n int, delta string) []string {
	frames := make([]string, 0, n)
	for i := 0; i < n; i++ {
		frames = append(frames, fmt.Sprintf("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":%s}]}\n\n", delta))
	}
	return frames
}

func hangupTokout(t *testing.T, frames []string) int64 {
	t.Helper()
	srv := hangupServer(t, "text/event-stream", frames)
	defer srv.Close()
	gw := newStreamBillingGateway(t, providerTypeOpenAI, srv.URL, "gpt-test")
	body := map[string]any{"model": "gpt-test", "stream": true, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	gw.ServeHTTP(newRecordingWriter(), newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))
	_, out := aliceTokens(gw)
	return out
}

func TestOpenAIStreamHangup_FunctionCallArgumentsBillEstimatedCompletion(t *testing.T) {
	got := hangupTokout(t, deltaFrames(12, `{"function_call":{"arguments":"`+hangupText40+`"}}`))
	if got != 120 {
		t.Fatalf("tokout = %d, want 120", got)
	}
}

func TestOpenAIStreamHangup_AudioTranscriptBillsEstimatedCompletion(t *testing.T) {
	got := hangupTokout(t, deltaFrames(12, `{"audio":{"transcript":"`+hangupText40+`"}}`))
	if got != 120 {
		t.Fatalf("tokout = %d, want 120", got)
	}
}

func TestOpenAIStreamHangup_RefusalBillsEstimatedCompletion(t *testing.T) {
	got := hangupTokout(t, deltaFrames(12, `{"refusal":"`+hangupText40+`"}`))
	if got != 120 {
		t.Fatalf("tokout = %d, want 120", got)
	}
}

func TestOpenAIStreamHangup_ArrayContentBillsEstimatedCompletion(t *testing.T) {
	got := hangupTokout(t, deltaFrames(12, `{"content":[{"type":"text","text":"`+hangupText40+`"}]}`))
	if got != 120 {
		t.Fatalf("tokout = %d, want 120", got)
	}
}

func TestOpenAIStreamHangup_AudioDataOnlyBillsChunkFloor(t *testing.T) {
	got := hangupTokout(t, deltaFrames(12, `{"audio":{"data":"`+strings.Repeat("QUJD", 100)+`"}}`))
	if got != 12 {
		t.Fatalf("tokout = %d, want 12", got)
	}
}

func TestOpenAIStreamHangup_ContentAndToolArgumentFiguresUnchanged(t *testing.T) {
	frames := deltaFrames(6, `{"content":"`+hangupText40+`"}`)
	frames = append(frames, deltaFrames(6, `{"tool_calls":[{"index":0,"id":"call_abcdef","type":"function","function":{"name":"lookup_weather","arguments":"`+hangupText40+`"}}]}`)...)
	if got := hangupTokout(t, frames); got != 120 {
		t.Fatalf("tokout = %d, want 120", got)
	}
}

func TestOpenAIStreamHangup_RoleOnlyChunkBillsNoCompletion(t *testing.T) {
	if got := hangupTokout(t, deltaFrames(12, `{"role":"assistant"}`)); got != 0 {
		t.Fatalf("tokout = %d, want 0", got)
	}
}

func TestChunkOutputBytes_SkipsMetadataKeysAndAudioData(t *testing.T) {
	cases := []struct {
		name  string
		delta string
		want  int64
	}{
		{"content", `{"content":"abcd"}`, 4},
		{"role skipped", `{"role":"assistant","content":"ab"}`, 2},
		{"null", `{"content":null}`, 0},
		{"function_call", `{"function_call":{"name":"f","arguments":"12345"}}`, 5},
		{"tool call metadata skipped", `{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"fn","arguments":"xyz"}}]}`, 3},
		{"audio data skipped", `{"audio":{"id":"a1","data":"QUJDRA==","transcript":"hey"}}`, 3},
		{"array content", `{"content":[{"type":"text","text":"abc"},{"type":"text","text":"de"}]}`, 5},
		{"refusal", `{"refusal":"nope"}`, 4},
		{"reasoning", `{"reasoning_content":"ab","reasoning":"cde"}`, 5},
		{"reasoning mirrored in details", `{"reasoning":"abcd","reasoning_details":[{"type":"reasoning.text","text":"abcd"}]}`, 4},
		{"reasoning_content mirrored in reasoning", `{"reasoning_content":"abcd","reasoning":"abcd"}`, 4},
		{"details alone", `{"reasoning_details":[{"type":"reasoning.text","text":"abcd"}]}`, 4},
		{"non-string leaves", `{"content":[1,true,null]}`, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			choice := []byte(`{"delta":` + c.delta + `}`)
			if got, _ := chunkOutputBytes([]json.RawMessage{choice}); got != c.want {
				t.Fatalf("chunkOutputBytes = %d, want %d", got, c.want)
			}
		})
	}
}

func TestChunkOutputBytes_DepthCap(t *testing.T) {
	deep := strings.Repeat(`{"x":`, 20) + `"abcd"` + strings.Repeat(`}`, 20)
	if got, _ := chunkOutputBytes([]json.RawMessage{[]byte(`{"delta":` + deep + `}`)}); got != 0 {
		t.Fatalf("deep delta counted %d bytes, want 0 past the depth cap", got)
	}
}

// leavingClient cancels its request once a write holds marker; failAfter also breaks later writes.
type leavingClient struct {
	*httptest.ResponseRecorder
	cancel    context.CancelFunc
	marker    string
	failAfter bool
	left      bool
}

func (c *leavingClient) Write(b []byte) (int, error) {
	if c.left && c.failAfter {
		return 0, errors.New("broken pipe")
	}
	n, err := c.ResponseRecorder.Write(b)
	if strings.Contains(c.Body.String(), c.marker) {
		c.left = true
		c.cancel()
	}
	return n, err
}

type leaveResult struct {
	line    map[string]any
	outcome string
	cand    int
	samples int64
}

// leave streams one routed request and lets the client go at marker. The upstream holds rest back.
func leave(t *testing.T, providerType, path, lead, rest, marker string, failAfter bool) leaveResult {
	t.Helper()
	up := newTimedUpstream(t, 0, 200*time.Millisecond, lead, rest)
	h, gw := firstOutputGateway(t, up, up, func(rc *SmartRouterConfig) {
		rc.Tiers[0].Models = []string{"a1"}
		rc.Selection = smartSelectionAdaptive
		rc.Classifier = smartClassifierV2
		rc.Session = &SmartRouterSessionConfig{Enabled: true}
	})
	// The provider type changes only the wire format that the adapter reads.
	if providerType != providerTypeOpenAI {
		cfg := *gw.cfg.Providers["alpha"]
		cfg.Type = providerType
		gw.cfg.Providers["alpha"] = &cfg
		adapters, err := buildAdapters(gw.cfg)
		require.NoError(t, err)
		gw.registry.adapters = adapters
	}
	gw.routerSessions = newRouterSessions(nil, syncSpawn, time.Now, nil)
	gw.limiter.spawn = syncSpawn
	sink := &logSink{}
	gw.requestOut = sink

	req := newUnifiedRequest(t, http.MethodPost, path, "sk-alice", map[string]any{
		"model": routerName, "stream": true, "max_tokens": 100, "metadata": map[string]any{"user_id": "u"},
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	client := &leavingClient{ResponseRecorder: httptest.NewRecorder(), cancel: cancel, marker: marker, failAfter: failAfter}
	h.ServeHTTP(client, req.WithContext(ctx))
	require.True(t, client.left, "the marker never reached the client: %s", client.Body.String())

	out := leaveResult{line: sink.one(t), cand: onlySession(t, gw).cand}
	_, outcomes := gw.routerStats.extraSnapshot()
	for k := range outcomes {
		out.outcome = k.outcome
	}
	v, ok := gw.limiter.storeGetMulti([]string{routerBanditKeyFor(routerName, "t0", smartArmHash(resolveCandidate{providerName: "alpha", upstreamModel: "a1"}), "n2", bucketFor(gw.limiter.now(), windowHour))})
	require.True(t, ok)
	out.samples = v[0]
	return out
}

const (
	openAIFinish = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	openAITail   = `data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":1}}` + "\n\ndata: [DONE]\n\n"

	anthropicLead = "event: message_start\ndata: " + `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"a1","content":[],"usage":{"input_tokens":7,"output_tokens":0}}}` + "\n\n" +
		"event: content_block_start\ndata: " + `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}` + "\n\n"
	anthropicFinish = "event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":0}` + "\n\n" +
		"event: message_delta\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}` + "\n\n"
	anthropicTail = "event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n"

	geminiFinish = `data: {"candidates":[{"content":{"parts":[{"text":"hi"}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":1}}` + "\n\n"
)

var leaveCases = []struct {
	name, provider, path, lead, rest, marker string
}{
	{"openai", providerTypeOpenAI, "/v1/chat/completions", textEvent + openAIFinish, openAITail, `"finish_reason":"stop"`},
	{"anthropic to chat", providerTypeAnthropic, "/v1/chat/completions", anthropicLead + anthropicFinish, anthropicTail, `"finish_reason":"stop"`},
	{"anthropic passthrough", providerTypeAnthropic, "/v1/messages", anthropicLead + anthropicFinish, anthropicTail, `"stop_reason":"end_turn"`},
	{"gemini", providerTypeGemini, "/v1/chat/completions", geminiFinish, ": end\n\n", `"finish_reason":"stop"`},
	{"messages translated", providerTypeOpenAI, "/v1/messages", textEvent + openAIFinish + openAITail, "", `"stop_reason":"end_turn"`},
}

func TestClientLeavesAfterTheFinishReason(t *testing.T) {
	for _, tc := range leaveCases {
		for _, failAfter := range []bool{false, true} {
			got := leave(t, tc.provider, tc.path, tc.lead, tc.rest, tc.marker, failAfter)
			name := tc.name
			assert.Equal(t, outcomeOK, got.line["outcome"], name)
			assert.Equal(t, true, got.line["clientCanceled"], "%s: the log still says who left", name)
			assert.Nil(t, got.line["streamCut"], name)
			assert.Equal(t, routerOutcomeOK, got.outcome, name)
			assert.Greater(t, got.cand, smartAffinityNone, "%s: affinity keeps the model", name)
			assert.Equal(t, int64(banditMilli), got.samples, "%s: one bandit sample", name)
			assert.Positive(t, got.line["promptTokens"], "%s: billed as before", name)
		}
	}
}

func TestClientLeavesBeforeTheFinishReason(t *testing.T) {
	for _, tc := range []struct{ name, provider, path, lead, rest, marker string }{
		{"openai", providerTypeOpenAI, "/v1/chat/completions", textEvent, openAIFinish + openAITail, `"content":"hi"`},
		{"anthropic passthrough", providerTypeAnthropic, "/v1/messages", anthropicLead, anthropicFinish + anthropicTail, `"text":"hi"`},
		{"messages translated", providerTypeOpenAI, "/v1/messages", textEvent, openAIFinish + openAITail, `"text":"hi"`},
	} {
		got := leave(t, tc.provider, tc.path, tc.lead, tc.rest, tc.marker, false)
		assert.Equal(t, outcomeCanceled, got.line["outcome"], tc.name)
		assert.Equal(t, routerOutcomeError, got.outcome, tc.name)
		assert.Zero(t, got.samples, tc.name)
	}
}

func TestSentFinish(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		openAIFinish:    "stop",
		anthropicFinish: "end_turn",
		`data: {"choices":[{"finish_reason":null}]}` + "\n\n" + openAIFinish:                          "stop",
		`data: {"choices":[{"delta":{"content":"\"finish_reason\":\"stop\""},"finish_reason":null}]}`: "",
		`{"type":"message_start","message":{"stop_reason":null}}`:                                     "",
	} {
		assert.Equal(t, want, sentFinishReason([]byte(in)), in)
	}
}

// zeroReader yields n zero bytes with no declared length, as a chunked upload does.
type zeroReader struct{ n int64 }

func (z *zeroReader) Read(p []byte) (int, error) {
	if z.n <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > z.n {
		p = p[:z.n]
	}
	z.n -= int64(len(p))
	return len(p), nil
}

func TestTargetHealth_ClientFaultsRecordNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(srv.Close)
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: providerTypeOpenAI, BaseURL: srv.URL, APIKey: "k"}}
	cfg.MCPServers = map[string]*TargetConfig{"tools": {URL: srv.URL}}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "a", Group: "default", APIKey: "sk-a"}}}
	h, gw := newAdminGatewayHandle(t, cfg)

	request := func(body io.Reader, length int64) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/mcp/tools/rpc", body)
		req.ContentLength = length
		req.Header.Set("Authorization", "Bearer sk-a")
		return req
	}
	cases := map[string]func(){
		"declared length over the cap": func() {
			h.ServeHTTP(httptest.NewRecorder(), request(strings.NewReader("x"), maxPassthroughBytes+1))
		},
		"chunked body over the cap": func() {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, request(&zeroReader{n: maxPassthroughBytes + 2}, -1))
			assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		},
		"client write error": func() {
			h.ServeHTTP(brokenPipeWriter{newRecordingWriter()}, request(strings.NewReader("{}"), 2))
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			run()
			snap := gw.targetHealth.snapshot(targetKindMCP, "tools")
			assert.False(t, snap.observed, "recorded %q", snap.lastError)
		})
	}
}

// brokenPipeWriter fails every body write, as a client that went away does.
type brokenPipeWriter struct{ *recordingWriter }

func (brokenPipeWriter) Write([]byte) (int, error) { return 0, syscall.EPIPE }

func TestClientWriteFailure_CountsNothingAgainstTheProvider(t *testing.T) {
	stream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(stream.Close)

	for name, streaming := range map[string]bool{"non-stream": false, "stream": true} {
		t.Run(name, func(t *testing.T) {
			a := newRouterBackend(200, successRespBody)
			b := newRouterBackend(200, successRespBody)
			c := newRouterBackend(200, successRespBody)
			t.Cleanup(func() { closeBackends(a, b, c) })
			conf := routerTestConfig(a, b, c, threeTiers())
			conf.SmartRouters[routerName].Selection = smartSelectionAdaptive
			conf.SmartRouters[routerName].Calibration = &SmartRouterCalibrationConfig{Mode: smartCalibShadow}
			enabled := true
			conf.Failover = FailoverConfig{Enabled: &enabled}
			if streaming {
				conf.Providers["alpha"].BaseURL = stream.URL
			}
			h, gw := buildRouterGateway(t, conf)
			gw.limiter.spawn = syncSpawn

			body := map[string]any{"model": routerName, "stream": streaming, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
			for i := 0; i < requestBreakerFailureThreshold; i++ {
				h.ServeHTTP(brokenPipeWriter{newRecordingWriter()}, newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))
			}

			assert.True(t, gw.failoverHealth.healthy("alpha"))
			state := gw.failoverHealth.stateFor("alpha")
			assert.Zero(t, state.consecutiveFailures)
			bucket := bucketFor(gw.limiter.now(), windowHour)
			hash := smartArmHash(resolveCandidate{providerName: "alpha", upstreamModel: "a1"})
			v, ok := gw.limiter.storeGetMulti([]string{
				routerBanditKeyFor(routerName, "t0", hash, "n2", bucket),
				routerCalibKeyFor(routerName, "t0", "n", bucket),
				routerCalibKeyFor(routerName, "t0", "bad", bucket),
			})
			require.True(t, ok)
			assert.Equal(t, []int64{0, 0, 0}, v, "no bandit sample, calibration sample or bad answer")
		})
	}
}
