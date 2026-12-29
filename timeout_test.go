package traefikllmgateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newTimeoutTestAdapter builds an openaiAdapter with the timeout applied as buildAdapters does, including the
// HTTP client's ResponseHeaderTimeout.
func newTimeoutTestAdapter(baseURL string, timeout time.Duration) *openaiAdapter {
	a := newOpenAIAdapter("p1", baseURL, "sk-test")
	a.timeout = timeout
	a.client = newAdapterHTTPClient(timeout)
	return a
}

// newStallingServer runs prewrite (may be nil) and blocks until release is called. It does not wait on
// r.Context().Done(): under httptest a client-side timeout or cancel does not reliably end that wait, and
// Server.Close then hangs.
func newStallingServer(prewrite func(http.ResponseWriter)) (srv *httptest.Server, release func()) {
	done := make(chan struct{})
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if prewrite != nil {
			prewrite(w)
		}
		<-done
	}))
	return srv, func() {
		close(done)
		srv.Close()
	}
}

// TestChatCompletion_StreamKeepsEmittingPastTimeout_CompletesIntact: the timeout bounds the idle gap, not the
// total duration, so watchdogBody.Read must reset the timer.
func TestChatCompletion_StreamKeepsEmittingPastTimeout_CompletesIntact(t *testing.T) {
	const (
		timeout   = 80 * time.Millisecond
		chunkGap  = 30 * time.Millisecond
		numChunks = 6 // 6*30ms = 180ms total: past the timeout, although no gap reaches it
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

	a := newTimeoutTestAdapter(srv.URL, timeout)
	rec := httptest.NewRecorder()

	if _, err := a.chatCompletion(context.Background(), rec, map[string]any{"model": "gpt-5", "messages": []any{}, "stream": true}); err != nil {
		t.Fatalf("chatCompletion: %v (a stream whose total duration exceeds the timeout, but whose every gap stays under it, must complete — a total-duration cap was explicitly rejected)", err)
	}
	body := rec.Body.String()
	for i := 0; i < numChunks; i++ {
		want := fmt.Sprintf("tok%d", i)
		if !strings.Contains(body, want) {
			t.Errorf("rec.Body missing %q — stream was truncated: %s", want, body)
		}
	}
	if !strings.Contains(body, "[DONE]") {
		t.Errorf("rec.Body missing [DONE] terminator — stream did not complete: %s", body)
	}
}

// TestChatCompletion_NeverSendsHeaders_AbortedAtTimeout: only Transport.ResponseHeaderTimeout bounds a provider
// that sends no headers.
func TestChatCompletion_NeverSendsHeaders_AbortedAtTimeout(t *testing.T) {
	const timeout = 60 * time.Millisecond
	srv, release := newStallingServer(nil)
	defer release()

	a := newTimeoutTestAdapter(srv.URL, timeout)
	rec := httptest.NewRecorder()

	start := time.Now()
	_, err := a.chatCompletion(context.Background(), rec, map[string]any{"model": "gpt-5", "messages": []any{}})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("chatCompletion: want an error for a provider that never sends headers, got nil")
	}
	if !errors.Is(err, errUpstream) {
		t.Errorf("err = %v, want it to wrap errUpstream", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("chatCompletion took %s to abort a %s ResponseHeaderTimeout", elapsed, timeout)
	}
}

// TestChatCompletion_Stream_StallsMidBody_AbortedAtTimeout: after the headers, only watchdogBody bounds a silent
// body.
func TestChatCompletion_Stream_StallsMidBody_AbortedAtTimeout(t *testing.T) {
	const timeout = 60 * time.Millisecond
	srv, release := newStallingServer(func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		fl.Flush()
	})
	defer release()

	a := newTimeoutTestAdapter(srv.URL, timeout)
	rec := httptest.NewRecorder()

	start := time.Now()
	_, err := a.chatCompletion(context.Background(), rec, map[string]any{"model": "gpt-5", "messages": []any{}, "stream": true})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("chatCompletion: want an error for a stream that stalls mid-body, got nil")
	}
	if !errors.Is(err, errProviderTimeout) {
		t.Errorf("err = %v, want errors.Is(err, errProviderTimeout)", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("chatCompletion took %s to abort a %s idle timeout", elapsed, timeout)
	}
}

// TestChatCompletion_NonStream_StallsMidBody_AbortedAtTimeout: the same watchdog covers the non-streaming read.
func TestChatCompletion_NonStream_StallsMidBody_AbortedAtTimeout(t *testing.T) {
	const timeout = 60 * time.Millisecond
	srv, release := newStallingServer(func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		_, _ = fmt.Fprint(w, `{"id":"c1",`) // deliberately incomplete JSON: a real close never arrives
		fl.Flush()
	})
	defer release()

	a := newTimeoutTestAdapter(srv.URL, timeout)
	rec := httptest.NewRecorder()

	start := time.Now()
	_, err := a.chatCompletion(context.Background(), rec, map[string]any{"model": "gpt-5", "messages": []any{}})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("chatCompletion: want an error for a non-streaming body that stalls mid-write, got nil")
	}
	if !errors.Is(err, errProviderTimeout) {
		t.Errorf("err = %v, want errors.Is(err, errProviderTimeout)", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("chatCompletion took %s to abort a %s idle timeout", elapsed, timeout)
	}
}

// TestChatCompletion_Timeout_ClassifiedAsProviderFailure_DistinctFromClientDisconnect: a watchdog timeout wraps
// errProviderTimeout and is never context.Canceled. handleAdapterErrorEnvelope relies on this to choose between
// a 502 and a log line.
func TestChatCompletion_Timeout_ClassifiedAsProviderFailure_DistinctFromClientDisconnect(t *testing.T) {
	t.Run("watchdog timeout wraps errProviderTimeout, names the provider, never context.Canceled", func(t *testing.T) {
		const timeout = 60 * time.Millisecond
		srv, release := newStallingServer(func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
		})
		defer release()

		a := newTimeoutTestAdapter(srv.URL, timeout)
		rec := httptest.NewRecorder()
		_, err := a.chatCompletion(context.Background(), rec, map[string]any{"model": "gpt-5", "messages": []any{}, "stream": true})
		if err == nil {
			t.Fatal("want an error")
		}
		if !errors.Is(err, errProviderTimeout) {
			t.Errorf("err = %v, want errors.Is(err, errProviderTimeout)", err)
		}
		if errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, must NOT satisfy errors.Is(err, context.Canceled) — a watchdog firing is a provider failure, not a client disconnect", err)
		}
		if !strings.Contains(err.Error(), `"p1"`) {
			t.Errorf("err = %v, want it to name the provider (%q)", err, "p1")
		}
	})

	t.Run("client cancellation before headers wraps context.Canceled, never errProviderTimeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(200 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		a := newTimeoutTestAdapter(srv.URL, 5*time.Second) // generous: must never fire
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()
		rec := httptest.NewRecorder()
		_, err := a.chatCompletion(ctx, rec, map[string]any{"model": "gpt-5", "messages": []any{}})
		if err == nil {
			t.Fatal("want an error")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want errors.Is(err, context.Canceled)", err)
		}
		if errors.Is(err, errProviderTimeout) {
			t.Errorf("err = %v, must NOT satisfy errors.Is(err, errProviderTimeout) — this is a client disconnect, not a provider failure", err)
		}
	})

	t.Run("client cancellation mid-stream (after headers) wraps context.Canceled, never errProviderTimeout", func(t *testing.T) {
		srv, release := newStallingServer(func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl := w.(http.Flusher)
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
			fl.Flush()
		})
		defer release()

		a := newTimeoutTestAdapter(srv.URL, 5*time.Second) // generous: must never fire
		ctx, cancel := context.WithCancel(context.Background())
		rec := httptest.NewRecorder()
		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()
		_, err := a.chatCompletion(ctx, rec, map[string]any{"model": "gpt-5", "messages": []any{}, "stream": true})
		if err == nil {
			t.Fatal("want an error")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want errors.Is(err, context.Canceled)", err)
		}
		if errors.Is(err, errProviderTimeout) {
			t.Errorf("err = %v, must NOT satisfy errors.Is(err, errProviderTimeout) — watchdogBody must pass a real client cancel through unchanged", err)
		}
	})
}

// TestResolveRequestTimeout: empty means the default, while zero and negative values are errors and never mean
// "no timeout".
func TestResolveRequestTimeout(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    time.Duration
		wantErr bool
	}{
		{name: "empty means default", raw: "", want: defaultRequestTimeout},
		{name: "valid minutes", raw: "5m", want: 5 * time.Minute},
		{name: "valid seconds", raw: "90s", want: 90 * time.Second},
		{name: "malformed string is an error", raw: "not-a-duration", wantErr: true},
		{name: "zero is an error, not unlimited", raw: "0s", wantErr: true},
		{name: "negative is an error", raw: "-5s", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := resolveRequestTimeout(c.raw, "requestTimeout")
			if c.wantErr {
				if err == nil {
					t.Fatalf("resolveRequestTimeout(%q) = (%v, nil), want an error", c.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveRequestTimeout(%q): %v", c.raw, err)
			}
			if got != c.want {
				t.Errorf("resolveRequestTimeout(%q) = %v, want %v", c.raw, got, c.want)
			}
		})
	}
}

// TestResolveProviderTimeout_OverrideBeatsGlobal: a per-provider value wins, and an empty one inherits the
// global.
func TestResolveProviderTimeout_OverrideBeatsGlobal(t *testing.T) {
	const global = 2 * time.Minute

	got, err := resolveProviderTimeout("p1", "30s", global)
	if err != nil {
		t.Fatalf("resolveProviderTimeout: %v", err)
	}
	if got != 30*time.Second {
		t.Errorf("provider override: got %v, want 30s (must win over the 2m global)", got)
	}

	got, err = resolveProviderTimeout("p1", "", global)
	if err != nil {
		t.Fatalf("resolveProviderTimeout: %v", err)
	}
	if got != global {
		t.Errorf("empty provider override: got %v, want %v (inherit the global)", got, global)
	}

	if _, err := resolveProviderTimeout("p1", "0s", global); err == nil {
		t.Error("resolveProviderTimeout(\"p1\", \"0s\", ...): want an error, got nil")
	}
}

// TestBuildAdapters_RequestTimeout: a malformed global value fails construction even when every provider
// overrides it.
func TestBuildAdapters_RequestTimeout(t *testing.T) {
	t.Run("unset everywhere yields the five-minute default", func(t *testing.T) {
		cfg := CreateConfig()
		cfg.Providers = map[string]*ProviderConfig{"p1": {Type: "openai", APIKey: "k"}}
		adapters, err := buildAdapters(cfg)
		if err != nil {
			t.Fatalf("buildAdapters: %v", err)
		}
		oa := adapters["p1"].(*openaiAdapter)
		if oa.timeout != defaultRequestTimeout {
			t.Errorf("oa.timeout = %v, want %v", oa.timeout, defaultRequestTimeout)
		}
	})

	t.Run("global default applies when the provider sets no override", func(t *testing.T) {
		cfg := CreateConfig()
		cfg.RequestTimeout = "2m"
		cfg.Providers = map[string]*ProviderConfig{"p1": {Type: "openai", APIKey: "k"}}
		adapters, err := buildAdapters(cfg)
		if err != nil {
			t.Fatalf("buildAdapters: %v", err)
		}
		oa := adapters["p1"].(*openaiAdapter)
		if oa.timeout != 2*time.Minute {
			t.Errorf("oa.timeout = %v, want 2m", oa.timeout)
		}
	})

	t.Run("provider override wins over the global", func(t *testing.T) {
		cfg := CreateConfig()
		cfg.RequestTimeout = "2m"
		cfg.Providers = map[string]*ProviderConfig{"p1": {Type: "openai", APIKey: "k", RequestTimeout: "30s"}}
		adapters, err := buildAdapters(cfg)
		if err != nil {
			t.Fatalf("buildAdapters: %v", err)
		}
		oa := adapters["p1"].(*openaiAdapter)
		if oa.timeout != 30*time.Second {
			t.Errorf("oa.timeout = %v, want 30s (override must win over the 2m global)", oa.timeout)
		}
	})

	t.Run("malformed global fails construction even when every provider overrides it", func(t *testing.T) {
		cfg := CreateConfig()
		cfg.RequestTimeout = "not-a-duration"
		cfg.Providers = map[string]*ProviderConfig{"p1": {Type: "openai", APIKey: "k", RequestTimeout: "30s"}}
		if _, err := buildAdapters(cfg); err == nil {
			t.Fatal("buildAdapters: want an error for a malformed global requestTimeout, got nil (it must be validated even when shadowed)")
		}
	})

	t.Run("zero global is a construction error", func(t *testing.T) {
		cfg := CreateConfig()
		cfg.RequestTimeout = "0s"
		cfg.Providers = map[string]*ProviderConfig{"p1": {Type: "openai", APIKey: "k"}}
		if _, err := buildAdapters(cfg); err == nil {
			t.Fatal("buildAdapters: want an error for requestTimeout: \"0s\", got nil")
		}
	})

	t.Run("negative provider override is a construction error", func(t *testing.T) {
		cfg := CreateConfig()
		cfg.Providers = map[string]*ProviderConfig{"p1": {Type: "openai", APIKey: "k", RequestTimeout: "-1s"}}
		if _, err := buildAdapters(cfg); err == nil {
			t.Fatal("buildAdapters: want an error for a provider requestTimeout of \"-1s\", got nil")
		}
	})
}

// TestNewAdapterHTTPClient_SetsResponseHeaderTimeout: the timeout reaches Transport.ResponseHeaderTimeout.
func TestNewAdapterHTTPClient_SetsResponseHeaderTimeout(t *testing.T) {
	const want = 42 * time.Second
	c := newAdapterHTTPClient(want)
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("client.Transport is %T, want *http.Transport", c.Transport)
	}
	if tr.ResponseHeaderTimeout != want {
		t.Errorf("Transport.ResponseHeaderTimeout = %v, want %v", tr.ResponseHeaderTimeout, want)
	}
	if c.Timeout != 0 {
		t.Errorf("Client.Timeout = %v, want 0 (unset) — it would bound the whole request including body read, truncating a healthy long stream", c.Timeout)
	}
}

// fakeReadCloser blocks in Read until unblock is closed.
type fakeReadCloser struct {
	unblock chan struct{}
	closed  chan struct{}
}

func newFakeReadCloser() *fakeReadCloser {
	return &fakeReadCloser{unblock: make(chan struct{}), closed: make(chan struct{})}
}

func (f *fakeReadCloser) Read(p []byte) (int, error) {
	<-f.unblock
	return 0, io.EOF
}

func (f *fakeReadCloser) Close() error {
	select {
	case <-f.closed:
	default:
		close(f.closed)
	}
	return nil
}

// TestWatchdogBody_Close_StopsTimer_FireNeverRuns: Close must stop the timer. A goroutine count cannot show a
// timer that has not fired.
func TestWatchdogBody_Close_StopsTimer_FireNeverRuns(t *testing.T) {
	const timeout = 30 * time.Millisecond
	frc := newFakeReadCloser()
	ctx, cancel := context.WithCancel(context.Background())
	wb := newWatchdogBody(frc, cancel, timeout, "p1", nil)

	if err := wb.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	time.Sleep(3 * timeout) // well past when an un-stopped timer would fire

	if got := atomic.LoadInt32(&wb.timedOut); got != 0 {
		t.Errorf("wb.timedOut = %d after Close, want 0 — the timer must not fire once stopped", got)
	}
	select {
	case <-ctx.Done():
		// Close calls cancel itself, so only wb.timedOut shows whether fire ran.
	default:
		t.Error("ctx.Done() not closed after wb.Close() — Close must call cancel unconditionally")
	}
}

// TestWatchdogBody_NoBlockingGoroutineLeak_AcrossManyRequests: neither successful nor timed-out requests leave a
// goroutine behind.
func TestWatchdogBody_NoBlockingGoroutineLeak_AcrossManyRequests(t *testing.T) {
	const (
		iterations  = 40
		fastTimeout = 2 * time.Second // generous: must never fire for the success path
		hangTimeout = 20 * time.Millisecond
	)

	fastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"c1","choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer fastSrv.Close()

	// Send headers before stalling: without them Client.Do fails on ResponseHeaderTimeout and no watchdogBody
	// exists.
	hangSrv, release := newStallingServer(func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
	})

	runtime.GC()
	baseline := runtime.NumGoroutine()

	fast := newTimeoutTestAdapter(fastSrv.URL, fastTimeout)
	for i := 0; i < iterations; i++ {
		rec := httptest.NewRecorder()
		if _, err := fast.chatCompletion(context.Background(), rec, map[string]any{"model": "gpt-5", "messages": []any{}}); err != nil {
			t.Fatalf("fast request %d: %v", i, err)
		}
	}

	hang := newTimeoutTestAdapter(hangSrv.URL, hangTimeout)
	for i := 0; i < iterations; i++ {
		rec := httptest.NewRecorder()
		if _, err := hang.chatCompletion(context.Background(), rec, map[string]any{"model": "gpt-5", "messages": []any{}}); err == nil {
			t.Fatalf("hung request %d: want a timeout error, got nil", i)
		}
	}
	// Release the parked handlers before counting goroutines, or they swamp the watchdog's own.
	release()

	deadline := time.Now().Add(3 * time.Second)
	var final int
	const slack = 5 // runtime and http.Transport bookkeeping goroutines
	for {
		runtime.GC()
		final = runtime.NumGoroutine()
		if final <= baseline+slack || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if final > baseline+slack {
		t.Errorf("goroutines after %d fast + %d timed-out requests = %d, baseline = %d (slack %d) — possible leak", iterations, iterations, final, baseline, slack)
	}
}

// TestHandlePassthrough_StalledUpstream_AbortedAtTimeout: proxyUpstream applies the provider's requestTimeout
// through the same watchdog.
func TestHandlePassthrough_StalledUpstream_AbortedAtTimeout(t *testing.T) {
	srv, release := newStallingServer(nil)
	defer release()

	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"openai": {Type: "openai", BaseURL: srv.URL, APIKey: "sk-up", RequestTimeout: "60ms"},
	}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{
		{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: &LimitsConfig{}},
	}}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw := h.(*Gateway)
	gw.limiter.spawn = func(f func()) { f() }

	req := httptest.NewRequest(http.MethodPost, "/openai/v1/native-endpoint", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()

	start := time.Now()
	h.ServeHTTP(rec, req)
	elapsed := time.Since(start)

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502, body=%s", rec.Code, rec.Body.String())
	}
	if elapsed > 3*time.Second {
		t.Errorf("passthrough took %s to abort a 60ms provider requestTimeout", elapsed)
	}
}

// TestNewGateway_TargetTimeout_ResolvedFromConfig: the MCP and A2A proxy takes Config.RequestTimeout for both
// the watchdog and targetClient's ResponseHeaderTimeout.
func TestNewGateway_TargetTimeout_ResolvedFromConfig(t *testing.T) {
	cfg := CreateConfig()
	cfg.RequestTimeout = "90s"
	cfg.Providers = map[string]*ProviderConfig{"p1": {Type: "openai", APIKey: "k"}}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw := h.(*Gateway)
	if gw.targetTimeout != 90*time.Second {
		t.Errorf("gw.targetTimeout = %v, want 90s", gw.targetTimeout)
	}
	tr, ok := gw.targetClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("targetClient.Transport is %T, want *http.Transport", gw.targetClient.Transport)
	}
	if tr.ResponseHeaderTimeout != 90*time.Second {
		t.Errorf("targetClient Transport.ResponseHeaderTimeout = %v, want 90s", tr.ResponseHeaderTimeout)
	}
}

// TestChatCompletion_Stream_StallsMidBody_RecordsProviderFailure: a mid-body watchdog timeout records a
// failure; else a stalling provider looks healthy.
func TestChatCompletion_Stream_StallsMidBody_RecordsProviderFailure(t *testing.T) {
	const timeout = 60 * time.Millisecond
	srv, release := newStallingServer(func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
	})
	defer release()

	a := newTimeoutTestAdapter(srv.URL, timeout)

	type recorded struct {
		resp *http.Response
		err  error
	}
	var mu sync.Mutex
	var calls []recorded
	rec := attemptRecorder(func(resp *http.Response, err error) {
		mu.Lock()
		calls = append(calls, recorded{resp, err})
		mu.Unlock()
	})
	ctx := withAttemptRecorder(context.Background(), rec)

	rw := httptest.NewRecorder()
	if _, err := a.chatCompletion(ctx, rw, map[string]any{"model": "gpt-5", "messages": []any{}, "stream": true}); err == nil {
		t.Fatal("chatCompletion: want an error for a stream that stalls mid-body, got nil")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("attemptRecorder invoked %d times, want 2 (header-time success, then watchdog-fire failure): %+v", len(calls), calls)
	}
	if calls[0].err != nil {
		t.Errorf("first call err = %v, want nil (the header-arrival attempt succeeded)", calls[0].err)
	}
	if calls[1].resp != nil {
		t.Errorf("second call resp = %v, want nil", calls[1].resp)
	}
	if !errors.Is(calls[1].err, errProviderTimeout) {
		t.Errorf("second call err = %v, want errors.Is(err, errProviderTimeout)", calls[1].err)
	}
}

// zeroByteReadCloser returns (0, nil) until Close, then (0, io.EOF).
type zeroByteReadCloser struct {
	closed chan struct{}
}

func newZeroByteReadCloser() *zeroByteReadCloser {
	return &zeroByteReadCloser{closed: make(chan struct{})}
}

func (z *zeroByteReadCloser) Read([]byte) (int, error) {
	select {
	case <-z.closed:
		return 0, io.EOF
	default:
		return 0, nil
	}
}

func (z *zeroByteReadCloser) Close() error {
	select {
	case <-z.closed:
	default:
		close(z.closed)
	}
	return nil
}

// TestWatchdogBody_ZeroByteRead_DoesNotResetTimer: a Read that returns (0, nil) must not reset the timer, or
// such a reader holds the watchdog open forever. The fixture ignores cancellation, so the test checks
// wb.timedOut.
func TestWatchdogBody_ZeroByteRead_DoesNotResetTimer(t *testing.T) {
	const timeout = 20 * time.Millisecond
	zrc := newZeroByteReadCloser()
	defer zrc.Close()
	_, cancel := context.WithCancel(context.Background())
	wb := newWatchdogBody(zrc, cancel, timeout, "p1", nil)
	defer wb.Close()

	buf := make([]byte, 16)
	deadline := time.Now().Add(10 * timeout)
	for time.Now().Before(deadline) && atomic.LoadInt32(&wb.timedOut) == 0 {
		n, _ := wb.Read(buf) // always (0, nil) from this fixture, until Close
		if n != 0 {
			t.Fatalf("Read returned n=%d, want 0 (fixture bug)", n)
		}
		time.Sleep(time.Millisecond)
	}

	if got := atomic.LoadInt32(&wb.timedOut); got != 1 {
		t.Fatalf("wb.timedOut = %d after %s of continuous (0, nil) reads (timeout=%s), want 1 — a Read returning (0, nil) must not keep resetting the watchdog", got, 10*timeout, timeout)
	}
}

// eofReadCloser returns (0, io.EOF).
type eofReadCloser struct{}

func (eofReadCloser) Read([]byte) (int, error) { return 0, io.EOF }
func (eofReadCloser) Close() error             { return nil }

// TestWatchdogBody_Read_EOF_StopsTimer_FireNeverRuns: io.EOF stops the timer, else it can fire while a
// finished body is written to a slow client. Close is called only after the assertion.
func TestWatchdogBody_Read_EOF_StopsTimer_FireNeverRuns(t *testing.T) {
	const timeout = 30 * time.Millisecond
	frc := eofReadCloser{}
	_, cancel := context.WithCancel(context.Background())
	wb := newWatchdogBody(frc, cancel, timeout, "p1", nil)

	if _, err := wb.Read(make([]byte, 16)); err != io.EOF { //nolint:errorlint // io.EOF returned bare by the fixture above
		t.Fatalf("Read: err = %v, want io.EOF", err)
	}
	if got := atomic.LoadInt32(&wb.done); got != 1 {
		t.Fatalf("wb.done = %d after a Read returning io.EOF, want 1", got)
	}

	time.Sleep(3 * timeout) // well past when an un-stopped timer would fire

	if got := atomic.LoadInt32(&wb.timedOut); got != 0 {
		t.Errorf("wb.timedOut = %d after a Read returning io.EOF, want 0 — the timer must be stopped at EOF, not left armed until Close", got)
	}
	_ = wb.Close()
}

// TestWatchdogBody_TimeoutError_UsesCallerLabel_NotHardcodedProvider: an MCP or A2A target is not a provider,
// so the error uses the caller's label verbatim.
func TestWatchdogBody_TimeoutError_UsesCallerLabel_NotHardcodedProvider(t *testing.T) {
	const timeout = 20 * time.Millisecond
	const label = `mcp target (name "foo")`
	frc := newFakeReadCloser()
	_, cancel := context.WithCancel(context.Background())
	wb := newWatchdogBody(frc, cancel, timeout, label, nil)
	defer wb.Close()

	time.Sleep(3 * timeout) // let the watchdog fire
	close(frc.unblock)      // simulate the underlying connection erroring out once canceled
	_, err := wb.Read(make([]byte, 16))
	if err == nil {
		t.Fatal("Read: want an error once the watchdog has fired, got nil")
	}
	if !strings.Contains(err.Error(), label) {
		t.Errorf("err = %v, want it to contain the caller's own label (%q) verbatim", err, label)
	}
	if strings.Contains(err.Error(), `provider "mcp target`) {
		t.Errorf(`err = %v, must not wrap the label in a hardcoded "provider %%q" — an MCP/A2A target is not a provider`, err)
	}
}

// A reader unblocked by the watchdog's cancel must find the failure already recorded.
func TestWatchdogFire_RecordsTimeoutBeforeCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelledAtRecord := make(chan bool, 1)
	rec := func(_ *http.Response, _ error) {
		time.Sleep(20 * time.Millisecond)
		cancelledAtRecord <- ctx.Err() != nil
	}
	wb := newWatchdogBody(io.NopCloser(strings.NewReader("")), cancel, time.Hour, "p1", rec)
	wb.fire()
	if <-cancelledAtRecord {
		t.Fatal("context was cancelled before onTimeout recorded the failure")
	}
	if ctx.Err() == nil {
		t.Fatal("context not cancelled after fire")
	}
}
