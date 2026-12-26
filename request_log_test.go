package traefikllmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type logSink struct {
	buf bytes.Buffer
	mu  sync.Mutex
}

func (s *logSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *logSink) lines(t *testing.T) []map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimRight(s.buf.String(), "\n"), "\n") {
		if l == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("not one JSON object per line: %q: %v", l, err)
		}
		out = append(out, m)
	}
	return out
}

func (s *logSink) one(t *testing.T) map[string]any {
	t.Helper()
	l := s.lines(t)
	if len(l) != 1 {
		t.Fatalf("log lines = %d, want 1: %v", len(l), l)
	}
	return l[0]
}

func (s *logSink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

const upstreamReply = `{"id":"c","object":"chat.completion","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"SECRET-ANSWER"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`

func newLogGateway(t *testing.T, upstream http.HandlerFunc, mutate func(*Config)) (*Gateway, *logSink) {
	t.Helper()
	if upstream == nil {
		upstream = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Request-Id", "up-123")
			_, _ = io.WriteString(w, upstreamReply)
		}
	}
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: "openai", BaseURL: srv.URL, APIKey: "sk-up-Z9", Models: []string{"m1"}}} // #nosec G101 -- test key
	cfg.Groups = map[string]*GroupConfig{"default": {}, "none": {Providers: []string{"-none-"}}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{
		{Name: "alice", Group: "default", APIKey: "sk-alice-secret"},
		{Name: "bob", Group: "none", APIKey: "sk-bob-secret"},
	}}
	if mutate != nil {
		mutate(cfg)
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw, ok := h.(*Gateway)
	if !ok {
		t.Fatal("handler is not *Gateway")
	}
	sink := &logSink{}
	gw.requestOut = sink
	return gw, sink
}

func logRequest(method, path, key, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	return r
}

func TestRequestLog_Exits(t *testing.T) {
	tests := []struct {
		name, method, path, key, body string
		route, outcome                string
		status                        float64
	}{
		{"success", "GET", "/v1/models", "sk-alice-secret", "", "models", "ok", 200},
		{"bad key", "GET", "/v1/models", "sk-wrong", "", "models", "denied", 401},
		{"provider denied", "POST", "/openai/v1/x", "sk-bob-secret", "{}", "passthrough", "denied", 403},
		{"unknown route", "GET", "/nothing", "", "", "unknown", "error", 404},
		{"passthrough", "POST", "/openai/v1/chat/completions", "sk-alice-secret", `{"model":"m1","messages":[{"role":"user","content":"SECRET-PROMPT"}]}`, "passthrough", "ok", 200},
		{"messages", "POST", "/v1/messages", "sk-alice-secret", `{"model":"openai/m1","max_tokens":5,"messages":[{"role":"user","content":"SECRET-PROMPT"}]}`, "messages", "ok", 200},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gw, sink := newLogGateway(t, nil, nil)
			r := logRequest(tc.method, tc.path+"?q=SECRET-QUERY", tc.key, tc.body)
			rec := httptest.NewRecorder()
			gw.ServeHTTP(rec, r)
			line := sink.one(t)
			if line["status"] != tc.status || line["route"] != tc.route || line["outcome"] != tc.outcome {
				t.Errorf("line = %v, want status %v route %s outcome %s", line, tc.status, tc.route, tc.outcome)
			}
			if rec.Code != int(tc.status) {
				t.Errorf("response status = %d, want %v", rec.Code, tc.status)
			}
			if id := rec.Header().Get("X-Request-Id"); id == "" || id != line["requestId"] {
				t.Errorf("response id %q, logged %v", id, line["requestId"])
			}
			for _, secret := range []string{"SECRET", "sk-alice", "sk-bob", "sk-wrong", "sk-up-", "Bearer"} {
				if strings.Contains(sink.String(), secret) {
					t.Errorf("log holds %q: %s", secret, sink.String())
				}
			}
		})
	}
}

func TestRequestLog_PassthroughFields(t *testing.T) {
	gw, sink := newLogGateway(t, nil, nil)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, logRequest("POST", "/openai/v1/chat/completions", "sk-alice-secret", `{"model":"m1"}`))
	line := sink.one(t)
	want := map[string]any{"user": "alice", "group": "default", "provider": "openai", "servedModel": "m1", "attempts": 1.0, "promptTokens": 3.0, "completionTokens": 2.0}
	for k, v := range want {
		if line[k] != v {
			t.Errorf("%s = %v, want %v", k, line[k], v)
		}
	}
	if got := rec.Header().Get(upstreamIDHeader); got != "up-123" {
		t.Errorf("upstream id = %q, want up-123", got)
	}
}

type panicWriter struct{ *httptest.ResponseRecorder }

func (panicWriter) Write([]byte) (int, error) { panic("boom") }

type panicBody struct{}

func (panicBody) Read([]byte) (int, error) { panic("boom") }

func TestRequestLog_Panic(t *testing.T) {
	t.Run("before headers", func(t *testing.T) {
		gw, sink := newLogGateway(t, nil, nil)
		r := logRequest("POST", "/v1/messages", "sk-alice-secret", "")
		r.Body = io.NopCloser(panicBody{})
		gw.ServeHTTP(httptest.NewRecorder(), r)
		line := sink.one(t)
		if line["status"] != 500.0 || line["outcome"] != "panic" {
			t.Errorf("line = %v, want 500 panic", line)
		}
	})
	t.Run("after headers", func(t *testing.T) {
		gw, sink := newLogGateway(t, nil, nil)
		gw.ServeHTTP(panicWriter{httptest.NewRecorder()}, logRequest("GET", "/v1/models", "sk-alice-secret", ""))
		line := sink.one(t)
		if line["status"] != 200.0 || line["outcome"] != "panic" {
			t.Errorf("line = %v, want 200 panic", line)
		}
	})
}

func TestRequestLog_ClientCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	gw, sink := newLogGateway(t, func(_ http.ResponseWriter, r *http.Request) {
		// The server sees a closed connection only after the body is read.
		_, _ = io.ReadAll(r.Body)
		cancel()
		<-r.Context().Done()
	}, nil)
	body := `{"model":"openai/m1","max_tokens":5,"messages":[{"role":"user","content":"x"}]}`
	gw.ServeHTTP(httptest.NewRecorder(), logRequest("POST", "/v1/messages", "sk-alice-secret", body).WithContext(ctx))
	line := sink.one(t)
	if line["clientCanceled"] != true || line["outcome"] != "canceled" || line["status"] != 0.0 {
		t.Errorf("line = %v, want a cancel with status 0", line)
	}
}

func TestRequestLog_NotOurs(t *testing.T) {
	gw, sink := newLogGateway(t, nil, func(c *Config) { c.PassthroughUnknown = true })
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, logRequest("GET", "/app", "", ""))
	if rec.Code != http.StatusTeapot || len(sink.lines(t)) != 0 || rec.Header().Get("X-Request-Id") != "" {
		t.Errorf("status %d, lines %d, id %q; want 418, none, none", rec.Code, len(sink.lines(t)), rec.Header().Get("X-Request-Id"))
	}
}

func TestRequestLog_Stream(t *testing.T) {
	gw, sink := newLogGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(50 * time.Millisecond)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}, nil)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, logRequest("POST", "/openai/v1/chat/completions", "sk-alice-secret", `{"model":"m1","stream":true}`))
	line := sink.one(t)
	if line["stream"] != true || !rec.Flushed {
		t.Errorf("line = %v, flushed = %v", line, rec.Flushed)
	}
	if first, total := line["firstByteMs"].(float64), line["durationMs"].(float64); total-first < 40 {
		t.Errorf("firstByteMs %v, durationMs %v: want the first byte well before the end", first, total)
	}
}

func TestRequestLog_HeadersAndBounds(t *testing.T) {
	gw, sink := newLogGateway(t, nil, func(c *Config) { c.RequestLog = &RequestLogConfig{Headers: []string{"x-trace"}} })
	r := logRequest("POST", "/v1/messages", "sk-alice-secret",
		`{"model":"a\n{\"log\":\"request\"}`+strings.Repeat("m", 4000)+`","max_tokens":1,"messages":[]}`)
	r.URL.Path = "/v1/messages"
	r.Header.Set("X-Trace", strings.Repeat("t", 4000))
	r.Header.Set("X-Other", "SECRET-OTHER")
	gw.ServeHTTP(httptest.NewRecorder(), r)
	line := sink.one(t)
	if m, _ := line["model"].(string); len(m) > maxLogFieldLen {
		t.Errorf("model = %d bytes", len(m))
	}
	h, _ := line["headers"].(map[string]any)
	if v, _ := h["X-Trace"].(string); len(v) != maxLogFieldLen {
		t.Errorf("headers = %d bytes of X-Trace", len(v))
	}
	if strings.Contains(sink.String(), "SECRET-OTHER") {
		t.Error("an unlisted header was logged")
	}
}

func TestRequestLog_Disabled(t *testing.T) {
	off := false
	gw, sink := newLogGateway(t, nil, func(c *Config) { c.RequestLog = &RequestLogConfig{Enabled: &off} })
	gw.ServeHTTP(httptest.NewRecorder(), logRequest("GET", "/v1/models", "sk-alice-secret", ""))
	if sink.String() != "" {
		t.Errorf("log = %q, want none", sink.String())
	}
}

func TestDenialEvents(t *testing.T) {
	gw, _ := newLogGateway(t, nil, nil)
	for i := 0; i < 5; i++ {
		gw.ServeHTTP(httptest.NewRecorder(), logRequest("GET", "/v1/models", "sk-wrong", ""))
	}
	r := logRequest("POST", "/openai/v1/x", "sk-bob-secret", "{}")
	r.Header.Set("X-Request-Id", "trace-403")
	gw.ServeHTTP(httptest.NewRecorder(), r)
	gw.ServeHTTP(httptest.NewRecorder(), logRequest("GET", "/nothing", "", ""))
	events := gw.events.ring.snapshot(eventRingCap)
	if len(events) != 2 {
		t.Fatalf("events = %+v, want one for 401 and one for 403", events)
	}
	if e := events[0]; e.Kind != eventKindDenied || e.Status != 403 || e.User != "bob" || e.RequestID != "trace-403" || e.Message == "" {
		t.Errorf("403 event = %+v", e)
	}
	if e := events[1]; e.Status != 401 || e.RequestID == "" || strings.Contains(e.Message, "sk-") {
		t.Errorf("401 event = %+v", e)
	}
}

func TestDenialEvents_UnknownModel(t *testing.T) {
	gw, sink := newLogGateway(t, nil, nil)
	body := `{"model":"nope","max_tokens":1,"messages":[{"role":"user","content":"x"}]}`
	gw.ServeHTTP(httptest.NewRecorder(), logRequest("POST", "/v1/messages", "sk-alice-secret", body))
	if line := sink.one(t); line["outcome"] != "denied" || line["status"] != 404.0 {
		t.Errorf("line = %v", line)
	}
	events := gw.events.ring.snapshot(1)
	if len(events) != 1 || events[0].Model != "nope" || events[0].Status != 404 {
		t.Errorf("events = %+v", events)
	}
}

func TestRequestLog_NotOursKeepsAnOuterRequestIDHeader(t *testing.T) {
	gw, _ := newLogGateway(t, nil, func(c *Config) { c.PassthroughUnknown = true })
	rec := httptest.NewRecorder()
	rec.Header().Set("X-Request-Id", "outer-7")
	gw.ServeHTTP(rec, logRequest("GET", "/app", "", ""))
	if got := rec.Header().Get("X-Request-Id"); got != "outer-7" {
		t.Errorf("header = %q, want the outer middleware's value", got)
	}
}

// Run with -race: a ping writes through the recorder from a timer goroutine.
func TestRequestLog_ClientLeavesDuringPings(t *testing.T) {
	srv := silentUpstream(t, time.Minute, testFirstChunk, testLastChunks)
	gw := newPingGateway(t, "1ms", srv.URL)
	sink := &logSink{}
	gw.requestOut = sink
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var pings int32
	w := &hookWriter{recordingWriter: newRecordingWriter()}
	w.onWrite = func(frame string) error {
		if frame == testPingFrame && atomic.AddInt32(&pings, 1) >= 3 {
			cancel()
			return errors.New("client gone")
		}
		return nil
	}
	gw.ServeHTTP(w, newMessagesRequest(t, streamMessagesBody("gpt-test"), "x-api-key", "sk-alice").WithContext(ctx))
	line := sink.one(t)
	if line["clientCanceled"] != true || line["status"] != 200.0 || line["streamCut"] == true {
		t.Errorf("line = %v, want a client cancel of a started stream", line)
	}
}

func withClaude(c *Config) {
	c.Providers["claude"] = &ProviderConfig{Type: "anthropic", BaseURL: c.Providers["openai"].BaseURL, APIKey: "k", Models: []string{"c1"}}
}

// multipartUpload is a transcription body whose audio part holds a marker.
func multipartUpload(t *testing.T) (body, contentType string) {
	t.Helper()
	var b strings.Builder
	mw := multipart.NewWriter(&b)
	require.NoError(t, mw.WriteField("model", "m1"))
	part, err := mw.CreateFormFile("file", "SECRET-NAME.wav")
	require.NoError(t, err)
	_, err = io.WriteString(part, "SECRET-AUDIO")
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	return b.String(), mw.FormDataContentType()
}

func TestRequestLog_MediaAndCountTokens(t *testing.T) {
	upload, uploadType := multipartUpload(t)
	for _, tc := range []struct {
		name, path, body, contentType, provider, model string
		attempts                                       float64
	}{
		{"images", "/v1/images/generations", `{"model":"m1","prompt":"SECRET-PROMPT"}`, "application/json", "openai", "m1", 1},
		{"speech", "/v1/audio/speech", `{"model":"m1","input":"SECRET-TEXT","voice":"v"}`, "application/json", "openai", "m1", 1},
		{"transcription", "/v1/audio/transcriptions", upload, uploadType, "openai", "m1", 1},
		{"count forwarded", "/v1/messages/count_tokens", `{"model":"c1","messages":[{"role":"user","content":"SECRET-PROMPT"}]}`, "application/json", "claude", "c1", 1},
		{"count estimated", "/v1/messages/count_tokens", `{"model":"m1","messages":[{"role":"user","content":"SECRET-PROMPT"}]}`, "application/json", "openai", "m1", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw, sink := newLogGateway(t, nil, withClaude)
			r := logRequest(http.MethodPost, tc.path, "sk-alice-secret", tc.body)
			r.Header.Set("Content-Type", tc.contentType)
			w := httptest.NewRecorder()
			gw.ServeHTTP(w, r)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			line := sink.one(t)
			assert.Equal(t, tc.model, line["model"])
			assert.Equal(t, tc.model, line["servedModel"])
			assert.Equal(t, tc.provider, line["provider"])
			assert.Equal(t, tc.attempts, line["attempts"])
			assert.NotContains(t, sink.String(), "SECRET")
		})
	}
}

func TestDeadline_IsNotLoggedAsAClientCancel(t *testing.T) {
	hang := func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		<-r.Context().Done()
	}
	for _, tc := range []struct{ name, path, model string }{
		{"unified", "/v1/chat/completions", "m1"},
		{"media", "/v1/images/generations", "m1"},
		{"count_tokens", "/v1/messages/count_tokens", "c1"},
		{"passthrough", "/openai/v1/x", "m1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw, sink := newLogGateway(t, hang, func(c *Config) {
				c.MaxTotalDuration = "100ms"
				withClaude(c)
			})
			capture := captureStderrStart()
			w := httptest.NewRecorder()
			gw.ServeHTTP(w, logRequest(http.MethodPost, tc.path, "sk-alice-secret", `{"model":"`+tc.model+`","messages":[]}`))
			logged := captureStderrStop(capture)
			assert.Equal(t, http.StatusGatewayTimeout, w.Code)
			assert.NotContains(t, logged, "client canceled")
			assert.Contains(t, logged, "maxTotalDuration")
			line := sink.one(t)
			assert.Equal(t, "deadline", line["outcome"])
			assert.Equal(t, false, line["clientCanceled"])
		})
	}
}

func TestRequestLog_UpstreamError(t *testing.T) {
	refused := func(status float64, extra map[string]any) map[string]any {
		out := map[string]any{"provider": "openai", "status": status}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	tests := []struct {
		want       map[string]any
		name, body string
	}{
		{refused(400, map[string]any{"type": "BadRequestError", "param": "messages.role", "cause": "systemOrder"}), "nested", `{"error":{"message":"System message must be at the beginning. SECRET","type":"BadRequestError","param":"messages[0].role","code":400}}`},
		{refused(400, map[string]any{"type": "invalid_request_error", "code": "model_not_found"}), "flat", `{"object":"error","message":"SECRET","type":"invalid_request_error","param":null,"code":"model_not_found"}`},
		{refused(400, map[string]any{"type": "INVALID_ARGUMENT"}), "gemini", `{"error":{"code":400,"message":"SECRET","status":"INVALID_ARGUMENT"}}`},
		{refused(400, map[string]any{"type": "other", "code": "other", "param": "other"}), "one word and a key", `{"error":{"type":"SECRET","code":"sk-alice-secret","param":"SECRET"}}`},
		{refused(400, map[string]any{"param": "tools.other.name"}), "unknown name inside a path", `{"error":{"param":"tools.SECRET.name"}}`},
		{refused(400, map[string]any{"param": "other"}), "deep path", `{"error":{"param":"` + strings.Repeat("messages.", 40) + `role"}}`},
		{refused(400, nil), "numbers and objects", `{"error":{"type":{"SECRET":1},"code":4111111111111111,"param":1e308}}`},
		{refused(400, nil), "echo outside the message", `{"error":{"message":"bad temperature","input":"my tool choice, the context window"}}`},
		{refused(429, nil), "rate limit is not an overflow", `{"error":{"message":"Too many tokens, please wait"}}`},
		{refused(413, map[string]any{"cause": "contextOverflow"}), "overflow", `{"error":{"message":"maximum context length is 5"}}`},
		{refused(400, nil), "plain text", `maximum context length SECRET`},
		{refused(400, nil), "empty", ``},
		{refused(400, nil), "over the decode limit", `{"error":{"type":"BadRequestError","message":"` + strings.Repeat("x", 70<<10) + `"}}`},
	}
	for _, tc := range tests {
		for _, stream := range []string{"false", "true"} {
			t.Run(tc.name+" stream "+stream, func(t *testing.T) {
				gw, sink := newLogGateway(t, func(w http.ResponseWriter, _ *http.Request) {
					status, _ := tc.want["status"].(float64)
					w.WriteHeader(int(status))
					_, _ = io.WriteString(w, tc.body)
				}, nil)
				body := `{"model":"openai/m1","stream":` + stream + `,"messages":[{"role":"user","content":"hi"}]}`
				gw.ServeHTTP(httptest.NewRecorder(), logRequest("POST", "/v1/chat/completions", "sk-alice-secret", body))
				assert.Equal(t, tc.want, sink.one(t)["upstreamError"])
				for _, secret := range []string{"SECRET", "sk-alice", "111111111111"} {
					assert.NotContains(t, sink.String(), secret)
				}
			})
		}
	}
}

func TestRequestLog_UpstreamErrorNamesTheRefusingProvider(t *testing.T) {
	tests := []struct {
		next http.HandlerFunc
		name string
	}{
		{func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, upstreamReply)
		}, "the next one answers"},
		{func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, "the next one drops the connection"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.next)
			t.Cleanup(srv.Close)
			gw, sink := newLogGateway(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":{"type":"rate_limit_error"}}`)
			}, func(cfg *Config) {
				yes := true
				cfg.Failover = FailoverConfig{Enabled: &yes}
				cfg.Providers["zeta"] = &ProviderConfig{Type: "openai", BaseURL: srv.URL, APIKey: "sk-up-B", Models: []string{"m1"}} // #nosec G101 -- test key
			})
			gw.ServeHTTP(httptest.NewRecorder(), logRequest("POST", "/v1/chat/completions", "sk-alice-secret", `{"model":"m1","messages":[{"role":"user","content":"hi"}]}`))
			line := sink.one(t)
			assert.Equal(t, "zeta", line["provider"])
			assert.Equal(t, map[string]any{"provider": "openai", "status": 429.0, "type": "rate_limit_error"}, line["upstreamError"])
		})
	}
}

func TestRequestLog_UpstreamErrorAbsentOnSuccess(t *testing.T) {
	gw, sink := newLogGateway(t, nil, nil)
	gw.ServeHTTP(httptest.NewRecorder(), logRequest("POST", "/v1/chat/completions", "sk-alice-secret", `{"model":"openai/m1","messages":[{"role":"user","content":"hi"}]}`))
	assert.NotContains(t, sink.one(t), "upstreamError")
}
