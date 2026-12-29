package traefikllmgateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// delayedReadCloser sleeps firstReadDelay before its one byte and afterFirstRead before EOF, so a test
// controls the time before and after the first read.
type delayedReadCloser struct {
	firstReadDelay time.Duration
	afterFirstRead time.Duration
	read           int
}

func (d *delayedReadCloser) Read(p []byte) (int, error) {
	d.read++
	switch d.read {
	case 1:
		time.Sleep(d.firstReadDelay)
		p[0] = 'x'
		return 1, nil
	default:
		time.Sleep(d.afterFirstRead)
		return 0, io.EOF
	}
}

func (d *delayedReadCloser) Close() error { return nil }

// net/http can return a small buffered body as one Read with both data and io.EOF, which is the common
// non-streaming case. TTFB must still be captured.
func TestChatCompletion_NonStreaming_SmallBufferedBody_HasTTFB(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer srv.Close()

	a := newTimeoutTestAdapter(srv.URL, 5*time.Second)

	var mu sync.Mutex
	var samples []latencySample
	ctx := withLatencyRecorder(context.Background(), func(s latencySample) {
		mu.Lock()
		samples = append(samples, s)
		mu.Unlock()
	})

	rec := httptest.NewRecorder()
	if _, err := a.chatCompletion(ctx, rec, map[string]any{"model": "gpt-5", "messages": []any{}}); err != nil {
		t.Fatalf("chatCompletion: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(samples) != 1 {
		t.Fatalf("latencyRecorder invoked %d times, want 1: %+v", len(samples), samples)
	}
	if samples[0].streaming {
		t.Error("streaming = true, want false (Content-Type: application/json)")
	}
	if !samples[0].hasTTFB {
		t.Fatal("hasTTFB = false, want true — a small, fully-buffered non-streaming response must still report a TTFB, even when its data arrives combined with io.EOF in one Read call")
	}
	if samples[0].ttfb <= 0 {
		t.Errorf("ttfb = %s, want > 0", samples[0].ttfb)
	}
	if samples[0].ttfb > samples[0].duration {
		t.Errorf("ttfb (%s) > duration (%s) — ttfb must never exceed the total duration it is a prefix of", samples[0].ttfb, samples[0].duration)
	}
}

// TTFB is taken at the first Read with data, not at armLatency or at Close.
func TestWatchdogBody_ArmLatency_TTFBAtFirstRead_NotConstructionOrClose(t *testing.T) {
	const (
		firstReadDelay = 60 * time.Millisecond
		afterFirstRead = 120 * time.Millisecond
	)
	rc := &delayedReadCloser{firstReadDelay: firstReadDelay, afterFirstRead: afterFirstRead}
	_, cancel := context.WithCancel(context.Background())
	wb := newWatchdogBody(rc, cancel, 5*time.Second, "p1", nil)

	var mu sync.Mutex
	var got *latencySample
	wb.armLatency(time.Now(), false, func(s latencySample) {
		mu.Lock()
		got = &s
		mu.Unlock()
	})

	buf := make([]byte, 16)
	if _, err := wb.Read(buf); err != nil {
		t.Fatalf("first Read: %v", err)
	}
	if _, err := wb.Read(buf); err != io.EOF {
		t.Fatalf("second Read: err = %v, want io.EOF", err)
	}
	if err := wb.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if got == nil {
		t.Fatal("latencyRecorder never invoked")
	}
	if !got.hasTTFB {
		t.Fatal("hasTTFB = false, want true — one successful read did happen")
	}
	if got.ttfb < firstReadDelay {
		t.Errorf("ttfb = %s, want >= %s (the first read's own delay)", got.ttfb, firstReadDelay)
	}
	if got.ttfb >= firstReadDelay+afterFirstRead {
		t.Errorf("ttfb = %s, want < %s — ttfb must not include time spent waiting on the SECOND read, proving it was captured at the FIRST read, not re-derived at Close", got.ttfb, firstReadDelay+afterFirstRead)
	}
	if got.duration < firstReadDelay+afterFirstRead {
		t.Errorf("duration = %s, want >= %s (the whole body's lifetime, both reads)", got.duration, firstReadDelay+afterFirstRead)
	}
}

// An unarmed watchdogBody (metrics off) reads and closes without building a latencySample.
func TestWatchdogBody_ArmLatency_NeverArmed_NoSampleEmitted(t *testing.T) {
	rc := &delayedReadCloser{firstReadDelay: time.Millisecond, afterFirstRead: time.Millisecond}
	_, cancel := context.WithCancel(context.Background())
	wb := newWatchdogBody(rc, cancel, 5*time.Second, "p1", nil)

	buf := make([]byte, 16)
	if _, err := wb.Read(buf); err != nil {
		t.Fatalf("first Read: %v", err)
	}
	if _, err := wb.Read(buf); err != io.EOF {
		t.Fatalf("second Read: err = %v, want io.EOF", err)
	}
	if err := wb.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if wb.onLatency != nil {
		t.Error("wb.onLatency is non-nil despite armLatency never being called")
	}
}

// A steady stream with a fast first chunk must report a small TTFB and a large duration.
func TestChatCompletion_Stream_LongSteadyStream_ReportsSmallTTFBLargeDuration(t *testing.T) {
	const (
		chunkGap  = 40 * time.Millisecond
		numChunks = 5 // 5*40ms = 200ms total: a large duration by this test's own standard
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		for i := 0; i < numChunks; i++ {
			time.Sleep(chunkGap)
			_, _ = fmt.Fprintf(w, "data: {\"id\":\"c\",\"choices\":[{\"delta\":{\"content\":\"tok%d\"}}]}\n\n", i)
			fl.Flush()
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	a := newTimeoutTestAdapter(srv.URL, 5*time.Second) // generous: the idle watchdog must never fire

	var mu sync.Mutex
	var samples []latencySample
	ctx := withLatencyRecorder(context.Background(), func(s latencySample) {
		mu.Lock()
		samples = append(samples, s)
		mu.Unlock()
	})

	rec := httptest.NewRecorder()
	if _, err := a.chatCompletion(ctx, rec, map[string]any{"model": "gpt-5", "messages": []any{}, "stream": true}); err != nil {
		t.Fatalf("chatCompletion: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(samples) != 1 {
		t.Fatalf("latencyRecorder invoked %d times, want 1: %+v", len(samples), samples)
	}
	s := samples[0]
	if !s.streaming {
		t.Error("streaming = false, want true (Content-Type: text/event-stream)")
	}
	if !s.hasTTFB {
		t.Fatal("hasTTFB = false, want true — the stream's first chunk was read successfully")
	}
	if s.ttfb >= 2*chunkGap {
		t.Errorf("ttfb = %s, want well under %s (roughly one chunkGap, not the whole stream)", s.ttfb, 2*chunkGap)
	}
	wantMinDuration := time.Duration(numChunks) * chunkGap
	if s.duration < wantMinDuration {
		t.Errorf("duration = %s, want at least %s (the whole stream's wall-clock time)", s.duration, wantMinDuration)
	}
	if s.duration <= 2*s.ttfb {
		t.Errorf("duration (%s) is not meaningfully larger than ttfb (%s) — a long, steadily-emitting stream must report a small TTFB and a large duration, the whole point of this feature", s.duration, s.ttfb)
	}
}

// proxyUpstream arms latency from the context recorder and derives streaming from the response
// Content-Type, because passthrough never decodes the request. cfg.Metrics is unset, so the handler
// does not replace the injected recorder.
func TestProxyUpstream_Latency_ArmedFromContext_StreamingDerivedFromContentType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "data: {\"hello\":\"world\"}\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"openai": {Type: "openai", BaseURL: srv.URL, APIKey: "sk-up"},
	}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{
		{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: &LimitsConfig{}},
	}}
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw := h.(*Gateway)
	gw.limiter.spawn = func(f func()) { f() }

	var mu sync.Mutex
	var samples []latencySample

	req := httptest.NewRequest(http.MethodPost, "/openai/v1/native-endpoint", nil)
	req.Header.Set("Authorization", "Bearer sk-alice")
	req = req.WithContext(withAttemptRecorder(req.Context(), func(*http.Response, error) {}))
	req = req.WithContext(withLatencyRecorder(req.Context(), func(s latencySample) {
		mu.Lock()
		samples = append(samples, s)
		mu.Unlock()
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	mu.Lock()
	defer mu.Unlock()
	if len(samples) != 1 {
		t.Fatalf("latencyRecorder invoked %d times, want 1", len(samples))
	}
	if !samples[0].streaming {
		t.Error("streaming = false, want true (Content-Type: text/event-stream)")
	}
}
