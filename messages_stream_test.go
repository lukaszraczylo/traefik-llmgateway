package traefikllmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// anthEvent is one decoded Anthropic SSE event: its name and JSON payload.
type anthEvent struct {
	data map[string]any
	name string
}

func parseAnthropicEvents(t *testing.T, body string) []anthEvent {
	t.Helper()
	var out []anthEvent
	err := readSSE(strings.NewReader(body), func(ev sseEvent) error {
		var m map[string]any
		if err := json.Unmarshal(ev.data, &m); err != nil {
			t.Fatalf("event %q data is not JSON: %v (%s)", ev.event, err, ev.data)
		}
		if m["type"] != ev.event {
			t.Errorf("event name %q != data.type %v", ev.event, m["type"])
		}
		out = append(out, anthEvent{name: ev.event, data: m})
		return nil
	})
	if err != nil {
		t.Fatalf("readSSE: %v", err)
	}
	return out
}

func eventNames(evs []anthEvent) []string {
	names := make([]string, len(evs))
	for i, e := range evs {
		names[i] = e.name
	}
	return names
}

func sub(m map[string]any, key string) map[string]any {
	v, _ := m[key].(map[string]any)
	return v
}

func oaiFrame(payload string) []byte { return []byte("data: " + payload + "\n\n") }

// runStreamWriter feeds frames into a fresh translator and finishes it.
func runStreamWriter(t *testing.T, u usage, frames ...string) (*httptest.ResponseRecorder, []anthEvent) {
	t.Helper()
	rec := httptest.NewRecorder()
	sw := newAnthropicStreamWriter(rec, "my-alias")
	for _, f := range frames {
		if _, err := sw.Write(oaiFrame(f)); err != nil {
			t.Fatalf("Write(%s): %v", f, err)
		}
	}
	if err := sw.finish(u); err != nil {
		t.Fatalf("finish: %v", err)
	}
	return rec, parseAnthropicEvents(t, rec.Body.String())
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestAnthropicStreamWriter_TextOnly(t *testing.T) {
	rec, evs := runStreamWriter(t, usage{prompt: 11, completion: 3},
		`{"id":"chatcmpl-abc","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`,
		`{"id":"chatcmpl-abc","choices":[{"index":0,"delta":{"content":"Hel"}}]}`,
		`{"id":"chatcmpl-abc","choices":[{"index":0,"delta":{"content":"lo"}}]}`,
		`{"id":"chatcmpl-abc","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`{"id":"chatcmpl-abc","choices":[],"usage":{"prompt_tokens":11,"completion_tokens":3}}`,
	)

	want := []string{"message_start", "content_block_start", "content_block_delta", "content_block_delta", "content_block_stop", "message_delta", "message_stop"}
	if got := eventNames(evs); !equalStrings(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}

	msg := sub(evs[0].data, "message")
	if msg["id"] != "msg_abc" || msg["type"] != "message" || msg["role"] != "assistant" || msg["model"] != "my-alias" {
		t.Errorf("message_start.message = %v", msg)
	}
	if c, ok := msg["content"].([]any); !ok || len(c) != 0 {
		t.Errorf("message_start content = %v, want empty array", msg["content"])
	}
	if _, ok := sub(msg, "usage")["input_tokens"]; !ok {
		t.Errorf("message_start usage lacks input_tokens: %v", msg["usage"])
	}

	if cb := sub(evs[1].data, "content_block"); cb["type"] != "text" || cb["text"] != "" || evs[1].data["index"] != float64(0) {
		t.Errorf("content_block_start = %v", evs[1].data)
	}
	if d := sub(evs[2].data, "delta"); d["type"] != "text_delta" || d["text"] != "Hel" {
		t.Errorf("first delta = %v", evs[2].data)
	}
	if d := sub(evs[3].data, "delta"); d["text"] != "lo" {
		t.Errorf("second delta = %v", evs[3].data)
	}
	if evs[4].data["index"] != float64(0) {
		t.Errorf("content_block_stop index = %v", evs[4].data["index"])
	}
	md := evs[5].data
	if d := sub(md, "delta"); d["stop_reason"] != "end_turn" {
		t.Errorf("message_delta delta = %v", d)
	}
	if u := sub(md, "usage"); u["output_tokens"] != float64(3) || u["input_tokens"] != float64(11) {
		t.Errorf("message_delta usage = %v", u)
	}
}

func TestAnthropicStreamWriter_ToolUse(t *testing.T) {
	_, evs := runStreamWriter(t, usage{prompt: 20, completion: 9},
		`{"id":"chatcmpl-t","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":""}}]}}]}`,
		`{"id":"chatcmpl-t","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}}]}`,
		`{"id":"chatcmpl-t","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]}}]}`,
		`{"id":"chatcmpl-t","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	)

	want := []string{"message_start", "content_block_start", "content_block_delta", "content_block_delta", "content_block_stop", "message_delta", "message_stop"}
	if got := eventNames(evs); !equalStrings(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	cb := sub(evs[1].data, "content_block")
	if cb["type"] != "tool_use" || cb["id"] != "call_1" || cb["name"] != "get_weather" {
		t.Errorf("content_block = %v", cb)
	}
	if in, ok := cb["input"].(map[string]any); !ok || len(in) != 0 {
		t.Errorf("tool_use start input = %v, want {}", cb["input"])
	}
	var args string
	for _, e := range evs[2:4] {
		d := sub(e.data, "delta")
		if d["type"] != "input_json_delta" {
			t.Errorf("delta type = %v", d["type"])
		}
		args += d["partial_json"].(string)
	}
	if args != `{"city":"Paris"}` {
		t.Errorf("reassembled arguments = %q", args)
	}
	if d := sub(evs[5].data, "delta"); d["stop_reason"] != "tool_use" {
		t.Errorf("stop_reason = %v, want tool_use", d["stop_reason"])
	}
}

func TestAnthropicStreamWriter_TwoToolCalls(t *testing.T) {
	_, evs := runStreamWriter(t, usage{},
		`{"id":"c","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"a","arguments":""}}]}}]}`,
		`{"id":"c","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]}}]}`,
		`{"id":"c","choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","function":{"name":"b","arguments":""}}]}}]}`,
		`{"id":"c","choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"x\":1}"}}]}}]}`,
		`{"id":"c","choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	)
	want := []string{
		"message_start",
		"content_block_start", "content_block_delta", "content_block_stop",
		"content_block_start", "content_block_delta", "content_block_stop",
		"message_delta", "message_stop",
	}
	if got := eventNames(evs); !equalStrings(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if evs[1].data["index"] != float64(0) || evs[2].data["index"] != float64(0) || evs[3].data["index"] != float64(0) {
		t.Errorf("first block indexes wrong: %v %v %v", evs[1].data, evs[2].data, evs[3].data)
	}
	if evs[4].data["index"] != float64(1) || evs[5].data["index"] != float64(1) || evs[6].data["index"] != float64(1) {
		t.Errorf("second block indexes wrong: %v %v %v", evs[4].data, evs[5].data, evs[6].data)
	}
	if cb := sub(evs[4].data, "content_block"); cb["id"] != "call_b" || cb["name"] != "b" {
		t.Errorf("second tool block = %v", cb)
	}
}

func TestAnthropicStreamWriter_TextThenToolCall(t *testing.T) {
	_, evs := runStreamWriter(t, usage{},
		`{"id":"c","choices":[{"delta":{"content":"Checking."}}]}`,
		`{"id":"c","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"lookup","arguments":"{}"}}]}}]}`,
		`{"id":"c","choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	)
	want := []string{
		"message_start",
		"content_block_start", "content_block_delta", "content_block_stop",
		"content_block_start", "content_block_delta", "content_block_stop",
		"message_delta", "message_stop",
	}
	if got := eventNames(evs); !equalStrings(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if cb := sub(evs[1].data, "content_block"); cb["type"] != "text" {
		t.Errorf("block 0 = %v, want text", cb)
	}
	if cb := sub(evs[4].data, "content_block"); cb["type"] != "tool_use" || evs[4].data["index"] != float64(1) {
		t.Errorf("block 1 = %v (index %v), want tool_use at 1", cb, evs[4].data["index"])
	}
}

func TestAnthropicStreamWriter_StopReasonMatchesNonStreaming(t *testing.T) {
	for _, finish := range []string{"stop", "length", "tool_calls", "content_filter", "function_call", ""} {
		frames := []string{`{"id":"c","choices":[{"delta":{"content":"x"}}]}`}
		if finish != "" {
			frames = append(frames, `{"id":"c","choices":[{"delta":{},"finish_reason":"`+finish+`"}]}`)
		}
		_, evs := runStreamWriter(t, usage{}, frames...)
		got := sub(evs[len(evs)-2].data, "delta")["stop_reason"]
		if want := anthropicStopReasonFromOpenAI(finish); got != want {
			t.Errorf("finish_reason %q: stop_reason = %v, want %v", finish, got, want)
		}
	}
}

func TestAnthropicStreamWriter_UsageFromFinish(t *testing.T) {
	_, evs := runStreamWriter(t, usage{prompt: 123, completion: 45},
		`{"id":"c","choices":[{"delta":{"content":"x"}}]}`,
	)
	u := sub(evs[len(evs)-2].data, "usage")
	if u["input_tokens"] != float64(123) || u["output_tokens"] != float64(45) {
		t.Errorf("message_delta usage = %v, want input 123 output 45", u)
	}
}

func TestAnthropicStreamWriter_EmptyStreamStillWellFormed(t *testing.T) {
	_, evs := runStreamWriter(t, usage{})
	want := []string{"message_start", "message_delta", "message_stop"}
	if got := eventNames(evs); !equalStrings(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func TestAnthropicStreamWriter_DoneAndKeepAliveIgnored(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := newAnthropicStreamWriter(rec, "a")
	if _, err := sw.Write([]byte(": keepalive\n\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := sw.Write(oaiFrame(`{"id":"c","choices":[{"delta":{"content":"x"}}]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := sw.Write(oaiFrame("[DONE]")); err != nil {
		t.Fatal(err)
	}
	if err := sw.finish(usage{}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rec.Body.String(), "DONE") {
		t.Errorf("[DONE] leaked into the Anthropic stream: %s", rec.Body.String())
	}
}

func TestAnthropicStreamWriter_UpstreamErrorChunkFailsStream(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := newAnthropicStreamWriter(rec, "a")
	_, err := sw.Write(oaiFrame(`{"error":{"message":"boom","type":"server_error"}}`))
	if err == nil {
		t.Fatal("Write returned nil for an upstream error chunk, want an error")
	}
}

func TestAnthropicStreamWriter_MalformedChunkFailsStream(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := newAnthropicStreamWriter(rec, "a")
	if _, err := sw.Write(oaiFrame(`{not json`)); err == nil {
		t.Fatal("Write returned nil for malformed JSON, want an error")
	}
}

func TestAnthropicStreamWriter_JSONFallbackWhenUpstreamIgnoresStream(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := newAnthropicStreamWriter(rec, "my-alias")
	sw.Header().Set("Content-Type", "application/json")
	sw.WriteHeader(200)
	body := `{"id":"chatcmpl-j","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2}}`
	if _, err := sw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := sw.finish(usage{}); err != nil {
		t.Fatal(err)
	}
	evs := parseAnthropicEvents(t, rec.Body.String())
	want := []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop"}
	if got := eventNames(evs); !equalStrings(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if d := sub(evs[2].data, "delta"); d["text"] != "hi" {
		t.Errorf("text delta = %v", d)
	}
	if u := sub(evs[4].data, "usage"); u["output_tokens"] != float64(2) {
		t.Errorf("usage = %v", u)
	}
}

func TestRewriteMessageStartModel_PreservesOtherBytes(t *testing.T) {
	in := []byte(`{"type":"message_start","message":{"id":"msg_1","model":"claude-real","big":12345678901234567890,"usage":{"input_tokens":3}}}`)
	got, err := rewriteMessageStartModel(in, "alias")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"message_start","message":{"id":"msg_1","model":"alias","big":12345678901234567890,"usage":{"input_tokens":3}}}`
	if !bytes.Equal(got, []byte(want)) {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if _, err := rewriteMessageStartModel([]byte(`{"type":"message_start"}`), "a"); err == nil {
		t.Error("want error when message object is missing")
	}
}

// sseUpstream answers every request with frames, flushing after each one,
// and records the decoded request body.
func sseUpstream(t *testing.T, gotBody *map[string]any, calls *int32, frames ...string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls != nil {
			atomic.AddInt32(calls, 1)
		}
		if gotBody != nil {
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, gotBody)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f, _ := w.(http.Flusher)
		for _, fr := range frames {
			_, _ = io.WriteString(w, fr)
			if f != nil {
				f.Flush()
			}
		}
	}))
}

func streamMessagesBody(model string) map[string]any {
	return map[string]any{
		"model": model, "max_tokens": 64, "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "weather in Paris?"}},
	}
}

func serveMessages(t *testing.T, gw *Gateway, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, newMessagesRequest(t, body, "x-api-key", "sk-alice"))
	return rec
}

func userTokens(t *testing.T, gw *Gateway) (in, out int64) {
	t.Helper()
	in, _ = gw.limiter.getCounter("user", "alice", metricTokIn, windowDay, time.Now())
	out, _ = gw.limiter.getCounter("user", "alice", metricTokOut, windowDay, time.Now())
	return in, out
}

var openAITextAndToolFrames = []string{
	"data: {\"id\":\"chatcmpl-9\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n",
	"data: {\"id\":\"chatcmpl-9\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Let me \"}}]}\n\n",
	"data: {\"id\":\"chatcmpl-9\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"check.\"}}]}\n\n",
	"data: {\"id\":\"chatcmpl-9\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_7\",\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"\"}}]}}]}\n\n",
	"data: {\"id\":\"chatcmpl-9\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"city\\\":\\\"Paris\\\"}\"}}]}}]}\n\n",
	"data: {\"id\":\"chatcmpl-9\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n",
	"data: {\"id\":\"chatcmpl-9\",\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":7,\"total_tokens\":18}}\n\n",
	"data: [DONE]\n\n",
}

func TestHandleMessages_Stream_OpenAIProvider_Translates(t *testing.T) {
	var got map[string]any
	srv := sseUpstream(t, &got, nil, openAITextAndToolFrames...)
	defer srv.Close()
	gw := newMessagesTestGateway(t, "", srv.URL)

	rec := serveMessages(t, gw, streamMessagesBody("gpt-test"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	if got["stream"] != true {
		t.Errorf("upstream stream = %v, want true", got["stream"])
	}
	if so, _ := got["stream_options"].(map[string]any); so["include_usage"] != true {
		t.Errorf("upstream stream_options = %v, want include_usage true", got["stream_options"])
	}

	evs := parseAnthropicEvents(t, rec.Body.String())
	want := []string{
		"message_start",
		"content_block_start", "content_block_delta", "content_block_delta", "content_block_stop",
		"content_block_start", "content_block_delta", "content_block_stop",
		"message_delta", "message_stop",
	}
	if names := eventNames(evs); !equalStrings(names, want) {
		t.Fatalf("events = %v, want %v", names, want)
	}
	msg := sub(evs[0].data, "message")
	if msg["model"] != "gpt-test" || msg["role"] != "assistant" {
		t.Errorf("message_start message = %v, want model gpt-test role assistant", msg)
	}
	text := sub(evs[2].data, "delta")["text"].(string) + sub(evs[3].data, "delta")["text"].(string)
	if text != "Let me check." {
		t.Errorf("text = %q", text)
	}
	tool := sub(evs[5].data, "content_block")
	if tool["type"] != "tool_use" || tool["id"] != "call_7" || tool["name"] != "get_weather" {
		t.Errorf("tool block = %v", tool)
	}
	if pj := sub(evs[6].data, "delta")["partial_json"]; pj != `{"city":"Paris"}` {
		t.Errorf("partial_json = %v", pj)
	}
	if d := sub(evs[8].data, "delta"); d["stop_reason"] != "tool_use" {
		t.Errorf("stop_reason = %v, want tool_use", d["stop_reason"])
	}
	if u := sub(evs[8].data, "usage"); u["output_tokens"] != float64(7) || u["input_tokens"] != float64(11) {
		t.Errorf("message_delta usage = %v, want input 11 output 7", u)
	}
	if in, out := userTokens(t, gw); in != 11 || out != 7 {
		t.Errorf("billed tokens in/out = %d/%d, want 11/7", in, out)
	}
}

const anthropicStreamUpstream = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","model":"claude-real-20260101","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":12,"cache_creation_input_tokens":100,"cache_read_input_tokens":50,"output_tokens":1}}}` + "\n\n" +
	"event: ping\n" + `data: {"type":"ping"}` + "\n\n" +
	"event: content_block_start\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
	"event: content_block_delta\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi there"}}` + "\n\n" +
	"event: content_block_stop\n" + `data: {"type":"content_block_stop","index":0}` + "\n\n" +
	"event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":6}}` + "\n\n" +
	"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"

func TestHandleMessages_Stream_AnthropicProvider_Relays(t *testing.T) {
	var got map[string]any
	srv := sseUpstream(t, &got, nil, anthropicStreamUpstream)
	defer srv.Close()
	gw := newMessagesTestGateway(t, srv.URL, "")

	rec := serveMessages(t, gw, streamMessagesBody("claude-test"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got["stream"] != true {
		t.Errorf("upstream stream = %v, want true", got["stream"])
	}
	wantBody := strings.Replace(anthropicStreamUpstream, `"model":"claude-real-20260101"`, `"model":"claude-test"`, 1)
	if rec.Body.String() != wantBody {
		t.Fatalf("relayed body differs from upstream with only the model rewritten:\n got: %q\nwant: %q", rec.Body.String(), wantBody)
	}
	if in, out := userTokens(t, gw); in != 162 || out != 6 {
		t.Errorf("billed tokens in/out = %d/%d, want 162/6 (12 + 100 cache write + 50 cache read; output 6)", in, out)
	}
}

func TestHandleMessages_Stream_NeverCached(t *testing.T) {
	var calls int32
	srv := sseUpstream(t, nil, &calls, openAITextAndToolFrames...)
	defer srv.Close()

	cfg := CreateConfig()
	cfg.Cache = CacheConfig{Enabled: true, TTL: "1m"}
	cacheOn := true
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: providerTypeOpenAI, BaseURL: srv.URL, APIKey: "sk-oai-up", Models: []string{"gpt-test"}}}
	cfg.Groups = map[string]*GroupConfig{"default": {Cache: &cacheOn}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice"}}}
	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw := h.(*Gateway)

	for i := 0; i < 2; i++ {
		rec := serveMessages(t, gw, streamMessagesBody("gpt-test"))
		if rec.Code != http.StatusOK || rec.Header().Get("X-Llmgw-Cache") == "hit" {
			t.Fatalf("request %d: status %d cache %q", i, rec.Code, rec.Header().Get("X-Llmgw-Cache"))
		}
	}
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Fatalf("upstream calls = %d, want 2: a stream must never be served from cache", n)
	}
}

func TestHandleMessages_Stream_PreStreamErrorIsJSON(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"bad prompt","type":"invalid_request_error"}}`)
	}))
	defer srv.Close()
	gw := newMessagesTestGateway(t, "", srv.URL)

	rec := serveMessages(t, gw, streamMessagesBody("gpt-test"))
	if rec.Code < 400 {
		t.Fatalf("status = %d, want an error status", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json before the stream starts", ct)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["type"] != "error" {
		t.Fatalf("body = %s, want an Anthropic error object", rec.Body.String())
	}
	if atomic.LoadInt32(&calls) == 0 || !strings.Contains(rec.Body.String(), "bad prompt") {
		t.Fatalf("body = %s, want the upstream's own error after a real upstream call", rec.Body.String())
	}
}

func TestHandleMessages_Stream_MidStreamErrorEvent_Translated(t *testing.T) {
	srv := sseUpstream(t, nil, nil,
		"data: {\"id\":\"chatcmpl-9\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n",
		"data: {not json\n\n",
	)
	defer srv.Close()
	gw := newMessagesTestGateway(t, "", srv.URL)

	rec := serveMessages(t, gw, streamMessagesBody("gpt-test"))
	evs := parseAnthropicEvents(t, rec.Body.String())
	names := eventNames(evs)
	if len(names) == 0 || names[len(names)-1] != "error" {
		t.Fatalf("events = %v, want the stream to end with an error event", names)
	}
	if e := sub(evs[len(evs)-1].data, "error"); e["type"] != anthropicStreamErrorType {
		t.Errorf("error = %v, want type %s", e, anthropicStreamErrorType)
	}
	for _, n := range names {
		if n == "message_stop" {
			t.Fatal("a failed stream must not send message_stop")
		}
	}
}

func TestHandleMessages_Stream_MidStreamErrorEvent_AnthropicRelayedOnce(t *testing.T) {
	srv := sseUpstream(t, nil, nil,
		"event: message_start\n"+`data: {"type":"message_start","message":{"id":"msg_02","type":"message","role":"assistant","model":"claude-real","content":[],"usage":{"input_tokens":3,"output_tokens":0}}}`+"\n\n",
		"event: error\n"+`data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`+"\n\n",
	)
	defer srv.Close()
	gw := newMessagesTestGateway(t, srv.URL, "")

	rec := serveMessages(t, gw, streamMessagesBody("claude-test"))
	evs := parseAnthropicEvents(t, rec.Body.String())
	if names := eventNames(evs); !equalStrings(names, []string{"message_start", "error"}) {
		t.Fatalf("events = %v, want [message_start error]", names)
	}
	if e := sub(evs[1].data, "error"); e["type"] != "overloaded_error" {
		t.Errorf("error = %v, want the upstream overloaded_error relayed as is", e)
	}
}

func TestHandleMessages_StreamingShapesAllStream(t *testing.T) {
	for _, stream := range []any{true, "true", float64(1)} {
		var got map[string]any
		srv := sseUpstream(t, &got, nil, anthropicStreamUpstream)
		gw := newMessagesTestGateway(t, srv.URL, "")
		body := streamMessagesBody("claude-test")
		body["stream"] = stream
		rec := serveMessages(t, gw, body)
		srv.Close()
		if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/event-stream") {
			t.Errorf("stream=%v: status %d Content-Type %q, want a 200 event stream", stream, rec.Code, rec.Header().Get("Content-Type"))
		}
		if got["stream"] != true {
			t.Errorf("stream=%v: upstream stream = %v, want true", stream, got["stream"])
		}
	}
}

const flood = 200000

func TestAnthropicStreamWriter_EmptyToolBlocksCannotGrowQueueUnbounded(t *testing.T) {
	sw := newAnthropicStreamWriter(httptest.NewRecorder(), "m")
	if _, err := sw.Write(oaiFrame(toolFrame(0, "call_a", "alpha", ""))); err != nil {
		t.Fatal(err)
	}
	var err error
	for i := 1; i <= flood && err == nil; i++ {
		_, err = sw.Write(oaiFrame(toolFrame(i, "", "", "")))
	}
	if !errors.Is(err, errUpstream) {
		t.Fatalf("err = %v, want errUpstream before the flood ended", err)
	}
	if len(sw.queue) > maxStreamToolBlocks {
		t.Fatalf("queue holds %d blocks", len(sw.queue))
	}
}

func TestAnthropicStreamWriter_ToolIndexCountBounded(t *testing.T) {
	sw := newAnthropicStreamWriter(httptest.NewRecorder(), "m")
	var err error
	for i := 0; i < flood && err == nil; i++ {
		_, err = sw.Write(oaiFrame(toolFrame(i, "", "", "")))
	}
	if !errors.Is(err, errUpstream) {
		t.Fatalf("err = %v, want errUpstream before the flood ended", err)
	}
	if len(sw.tools) > maxStreamToolBlocks {
		t.Fatalf("tools map holds %d entries", len(sw.tools))
	}
}

func TestAnthropicStreamWriter_QueuedBlockChargedFixedOverhead(t *testing.T) {
	sw := newAnthropicStreamWriter(httptest.NewRecorder(), "m")
	sw.queueCap = 10 * queuedBlockOverhead
	if _, err := sw.Write(oaiFrame(toolFrame(0, "call_a", "alpha", ""))); err != nil {
		t.Fatal(err)
	}
	var err error
	for i := 1; i <= 20 && err == nil; i++ {
		_, err = sw.Write(oaiFrame(toolFrame(i, "", "", "")))
	}
	if !errors.Is(err, errUpstream) {
		t.Fatalf("err = %v, want errUpstream once empty blocks exhaust the queue cap", err)
	}
}

func TestAnthropicStreamWriter_ToolBlocksUnderBoundStillWork(t *testing.T) {
	_, evs := runStreamWriter(t, usage{},
		toolFrame(0, "call_a", "alpha", `{"a":1}`),
		toolFrame(1, "call_b", "beta", `{"b":2}`),
		toolFrame(2, "call_c", "gamma", `{"c":3}`),
	)
	if starts := blockStarts(evs); len(starts) != 3 {
		t.Fatalf("starts = %v, want 3 blocks", starts)
	}
}

func TestAnthropicStreamWriter_IDChurnOnOneIndexBounded(t *testing.T) {
	sw := newAnthropicStreamWriter(httptest.NewRecorder(), "m")
	var err error
	for i := 0; i < flood && err == nil; i++ {
		_, err = sw.Write(oaiFrame(toolFrame(0, fmt.Sprintf("call_%d", i), "n", "")))
	}
	if !errors.Is(err, errUpstream) {
		t.Fatalf("err = %v, want errUpstream before the flood ended", err)
	}
	if len(sw.queue) > maxStreamToolBlocks {
		t.Fatalf("queue holds %d blocks", len(sw.queue))
	}
}

// assertAnthropicBlockSequence checks start/delta/stop nesting: a delta must
// target the one open block, blocks never overlap, indexes run 0..n-1.
// It returns the joined delta payload per block index.
func assertAnthropicBlockSequence(t *testing.T, events []anthEvent) map[int]string {
	t.Helper()
	joined := map[int]string{}
	open := -1
	next := 0
	for i, e := range events {
		idx, _ := e.data["index"].(float64)
		switch e.name {
		case "content_block_start":
			if open != -1 {
				t.Fatalf("event %d: start %d while block %d open", i, int(idx), open)
			}
			if int(idx) != next {
				t.Fatalf("event %d: start index %d, want %d", i, int(idx), next)
			}
			open = int(idx)
			next++
		case "content_block_delta":
			if int(idx) != open {
				t.Fatalf("event %d: delta for block %d while open block is %d", i, int(idx), open)
			}
			d := sub(e.data, "delta")
			for _, k := range []string{"partial_json", "text"} {
				if v, ok := d[k].(string); ok {
					joined[open] += v
				}
			}
		case "content_block_stop":
			if int(idx) != open {
				t.Fatalf("event %d: stop %d while open block is %d", i, int(idx), open)
			}
			open = -1
		case "message_delta":
			if open != -1 {
				t.Fatalf("event %d: message_delta with block %d open", i, open)
			}
		}
	}
	return joined
}

func toolFrame(index int, id, name, args string) string {
	return fmt.Sprintf(`{"id":"c1","choices":[{"delta":{"tool_calls":[{"index":%d,"id":%q,"function":{"name":%q,"arguments":%q}}]}}]}`, index, id, name, args)
}

func textFrame(text string) string {
	return fmt.Sprintf(`{"id":"c1","choices":[{"delta":{"content":%q}}]}`, text)
}

func blockStarts(evs []anthEvent) []map[string]any {
	var out []map[string]any
	for _, e := range evs {
		if e.name == "content_block_start" {
			out = append(out, sub(e.data, "content_block"))
		}
	}
	return out
}

func TestAnthropicStreamWriter_InterleavedToolArgumentsStayOnOpenBlock(t *testing.T) {
	_, evs := runStreamWriter(t, usage{},
		toolFrame(0, "call_a", "alpha", ""),
		toolFrame(1, "call_b", "beta", ""),
		toolFrame(0, "", "", `{"a":`),
		toolFrame(1, "", "", `{"b":2}`),
		toolFrame(0, "", "", `1}`),
	)
	joined := assertAnthropicBlockSequence(t, evs)
	starts := blockStarts(evs)
	if len(starts) != 2 || starts[0]["name"] != "alpha" || starts[1]["name"] != "beta" {
		t.Fatalf("starts = %v", starts)
	}
	if joined[0] != `{"a":1}` || joined[1] != `{"b":2}` {
		t.Fatalf("joined = %v", joined)
	}
}

func TestAnthropicStreamWriter_TextAfterToolCallThenMoreArguments(t *testing.T) {
	_, evs := runStreamWriter(t, usage{},
		toolFrame(0, "call_a", "alpha", `{"a":`),
		textFrame("hello "),
		textFrame("world"),
		toolFrame(0, "", "", `1}`),
	)
	joined := assertAnthropicBlockSequence(t, evs)
	starts := blockStarts(evs)
	if len(starts) != 2 || starts[0]["type"] != "tool_use" || starts[1]["type"] != "text" {
		t.Fatalf("starts = %v", starts)
	}
	if joined[0] != `{"a":1}` || joined[1] != "hello world" {
		t.Fatalf("joined = %v", joined)
	}
}

func TestAnthropicStreamWriter_SequentialToolCallsKeepAllArguments(t *testing.T) {
	_, evs := runStreamWriter(t, usage{},
		toolFrame(0, "call_a", "alpha", `{"a":1}`),
		toolFrame(1, "call_b", "beta", `{"b":2}`),
	)
	joined := assertAnthropicBlockSequence(t, evs)
	starts := blockStarts(evs)
	if len(starts) != 2 || starts[0]["name"] != "alpha" || starts[1]["name"] != "beta" {
		t.Fatalf("starts = %v", starts)
	}
	if joined[0] != `{"a":1}` || joined[1] != `{"b":2}` {
		t.Fatalf("joined = %v", joined)
	}
}

func TestAnthropicStreamWriter_SingleToolCallStreamsLive(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := newAnthropicStreamWriter(rec, "my-alias")
	for _, f := range []string{toolFrame(0, "call_a", "alpha", ""), toolFrame(0, "", "", `{"a":1}`)} {
		if _, err := sw.Write(oaiFrame(f)); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(rec.Body.String(), `partial_json`) {
		t.Fatalf("no delta written before finish: %s", rec.Body.String())
	}
}

func TestAnthropicStreamWriter_QueuedBlocksOverCapFail(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := newAnthropicStreamWriter(rec, "my-alias")
	sw.queueCap = 8
	if _, err := sw.Write(oaiFrame(toolFrame(0, "call_a", "alpha", ""))); err != nil {
		t.Fatal(err)
	}
	_, err := sw.Write(oaiFrame(textFrame("this text is longer than the cap")))
	if !errors.Is(err, errUpstream) {
		t.Fatalf("err = %v, want errUpstream", err)
	}
}
