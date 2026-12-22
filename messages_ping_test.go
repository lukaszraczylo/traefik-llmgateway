package traefikllmgateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testPingEvery  = "10ms"
	testSilence    = 80 * time.Millisecond
	testPingFrame  = "event: ping\ndata: {\"type\":\"ping\"}\n\n"
	testFirstChunk = "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hi\"}}]}\n\n"
	testLastChunks = "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"chatcmpl-1\",\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":7}}\n\ndata: [DONE]\n\n"
	testErrorChunk = "data: {\"error\":{\"message\":\"boom\"}}\n\n"
)

// silentUpstream sends head, stays silent, then sends tail.
func silentUpstream(t *testing.T, silence time.Duration, head, tail string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, head)
		f.Flush()
		select {
		case <-r.Context().Done():
			return
		case <-time.After(silence):
		}
		_, _ = io.WriteString(w, tail)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newPingGateway(t *testing.T, every string, urls ...string) *Gateway {
	t.Helper()
	cfg := CreateConfig()
	cfg.Messages = &MessagesConfig{PingInterval: every}
	cfg.Providers = map[string]*ProviderConfig{}
	for i, u := range urls {
		name := []string{"first", "second"}[i]
		cfg.Providers[name] = &ProviderConfig{Type: providerTypeOpenAI, BaseURL: u, APIKey: "sk-oai-up", Models: []string{"gpt-test"}}
	}
	failover := len(urls) > 1
	cfg.Failover = FailoverConfig{Enabled: &failover}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice"}}}
	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return h.(*Gateway)
}

// hookWriter is deliberately unsynchronised: the race detector must catch a
// ping that writes beside the stream.
type hookWriter struct {
	*recordingWriter
	onWrite func(frame string) error
}

func (h *hookWriter) Write(b []byte) (int, error) {
	if h.onWrite != nil {
		if err := h.onWrite(string(b)); err != nil {
			return 0, err
		}
	}
	return h.recordingWriter.Write(b)
}

// plainWriter has no Flush method.
type plainWriter struct{ rw *recordingWriter }

func (p plainWriter) Header() http.Header         { return p.rw.Header() }
func (p plainWriter) WriteHeader(status int)      { p.rw.WriteHeader(status) }
func (p plainWriter) Write(b []byte) (int, error) { return p.rw.Write(b) }

func servePing(t *testing.T, gw *Gateway, w http.ResponseWriter) {
	t.Helper()
	gw.ServeHTTP(w, newMessagesRequest(t, streamMessagesBody("gpt-test"), "x-api-key", "sk-alice"))
}

func assertNoLateWrites(t *testing.T, w *recordingWriter) {
	t.Helper()
	n := w.buf.Len()
	time.Sleep(5 * 10 * time.Millisecond)
	if w.buf.Len() != n {
		t.Errorf("%d bytes written after the handler returned", w.buf.Len()-n)
	}
}

func withoutPings(body string) []string {
	var names []string
	for _, frame := range strings.Split(body, "\n\n") {
		name, _, _ := strings.Cut(strings.TrimPrefix(frame, "event: "), "\n")
		if name != "" && name != "ping" {
			names = append(names, name)
		}
	}
	return names
}

var textStreamEvents = []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop"}

func TestMessagesPing_SilentUpstream(t *testing.T) {
	tests := []struct {
		name  string
		every string
		want  bool
	}{
		{"on", testPingEvery, true},
		{"off", "0", false},
		{"default is longer than the silence", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := silentUpstream(t, testSilence, testFirstChunk, testLastChunks)
			gw := newPingGateway(t, tt.every, srv.URL)
			w := newRecordingWriter()
			servePing(t, gw, w)

			body := w.buf.String()
			if got := strings.Contains(body, testPingFrame); got != tt.want {
				t.Fatalf("pings = %v, want %v: %q", got, tt.want, body)
			}
			if !strings.HasPrefix(body, "event: message_start\n") {
				t.Errorf("stream does not start with message_start: %q", body)
			}
			if names := withoutPings(body); !equalStrings(names, textStreamEvents) {
				t.Errorf("events = %v, want %v", names, textStreamEvents)
			}
			parseAnthropicEvents(t, body)
			if in, out := userTokens(t, gw); in != 11 || out != 7 {
				t.Errorf("billed tokens in/out = %d/%d, want 11/7", in, out)
			}
			assertNoLateWrites(t, w)
		})
	}
}

// Silence before the first upstream byte gets no ping, so the response stays
// uncommitted: failover and a plain error status still work.
func TestMessagesPing_NoneBeforeFirstUpstreamByte(t *testing.T) {
	failing := func() *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(testSilence)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	t.Run("plain error status", func(t *testing.T) {
		gw := newPingGateway(t, testPingEvery, failing().URL)
		w := newRecordingWriter()
		servePing(t, gw, w)
		if w.status != http.StatusServiceUnavailable || strings.Contains(w.buf.String(), "ping") {
			t.Fatalf("status %d body %q, want a plain 503", w.status, w.buf.String())
		}
	})
	t.Run("failover", func(t *testing.T) {
		ok := silentUpstream(t, 0, testFirstChunk, testLastChunks)
		gw := newPingGateway(t, testPingEvery, failing().URL, ok.URL)
		w := newRecordingWriter()
		servePing(t, gw, w)
		if w.status != http.StatusOK || !equalStrings(withoutPings(w.buf.String()), textStreamEvents) {
			t.Fatalf("status %d body %q, want the second provider's stream", w.status, w.buf.String())
		}
	})
}

// The upstream ends or fails about when a ping is due. Nothing may follow the terminal event.
func TestMessagesPing_EndRacesPing(t *testing.T) {
	tests := []struct{ name, tail, last string }{
		{"ends", testLastChunks, "message_stop"},
		{"fails", testErrorChunk, "error"},
		{"truncated", "", "error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := silentUpstream(t, 2*time.Millisecond, testFirstChunk, tt.tail)
			gw := newPingGateway(t, "1ms", srv.URL)
			for i := 0; i < 20; i++ {
				w := newRecordingWriter()
				servePing(t, gw, w)
				body := w.buf.String()
				frames := strings.Split(strings.TrimSuffix(body, "\n\n"), "\n\n")
				if !strings.HasPrefix(frames[len(frames)-1], "event: "+tt.last+"\n") {
					t.Fatalf("last frame = %q, want %s", frames[len(frames)-1], tt.last)
				}
				n := w.buf.Len()
				time.Sleep(3 * time.Millisecond)
				if w.buf.Len() != n {
					t.Fatalf("write after return: %q", w.buf.String()[n:])
				}
			}
		})
	}
}

func TestMessagesPing_ClientHangsUpWhileSilent(t *testing.T) {
	srv := silentUpstream(t, time.Minute, testFirstChunk, testLastChunks)
	gw := newPingGateway(t, testPingEvery, srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var pings int32
	w := &hookWriter{recordingWriter: newRecordingWriter()}
	w.onWrite = func(frame string) error {
		if frame == testPingFrame && atomic.AddInt32(&pings, 1) == 2 {
			cancel()
		}
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		gw.ServeHTTP(w, newMessagesRequest(t, streamMessagesBody("gpt-test"), "x-api-key", "sk-alice").WithContext(ctx))
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after the client hung up")
	}
	assertNoLateWrites(t, w.recordingWriter)
}

// A ping is the first write to see a dead client: the stream is billed and ends as a client cancel.
func TestMessagesPing_WriteFails(t *testing.T) {
	srv := silentUpstream(t, testSilence, testFirstChunk, testLastChunks)
	gw := newPingGateway(t, testPingEvery, srv.URL)
	var pings int32
	w := &hookWriter{recordingWriter: newRecordingWriter()}
	w.onWrite = func(frame string) error {
		if frame == testPingFrame {
			atomic.AddInt32(&pings, 1)
			return errors.New("broken pipe")
		}
		return nil
	}
	out := captureStderr(t, func() { servePing(t, gw, w) })
	if n := atomic.LoadInt32(&pings); n != 1 {
		t.Errorf("ping writes = %d, want 1: a failed write ends the pings", n)
	}
	if !strings.Contains(out, "client went away") {
		t.Errorf("log = %q, want a client disconnect", out)
	}
	if in, _ := userTokens(t, gw); in == 0 {
		t.Error("stream was not billed")
	}
}

func TestMessagesPing_Panics(t *testing.T) {
	t.Run("in the handler", func(t *testing.T) {
		srv := silentUpstream(t, testSilence, testFirstChunk, testLastChunks)
		gw := newPingGateway(t, testPingEvery, srv.URL)
		w := &hookWriter{recordingWriter: newRecordingWriter()}
		w.onWrite = func(frame string) error {
			if strings.HasPrefix(frame, "event: content_block_start") {
				panic("boom")
			}
			return nil
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			servePing(t, gw, w)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("handler did not return: the ping lock was not released")
		}
		assertNoLateWrites(t, w.recordingWriter)
	})
	// A panic on the timer goroutine would end the whole process.
	t.Run("in the ping", func(t *testing.T) {
		srv := silentUpstream(t, testSilence, testFirstChunk, testLastChunks)
		gw := newPingGateway(t, testPingEvery, srv.URL)
		w := &hookWriter{recordingWriter: newRecordingWriter()}
		w.onWrite = func(frame string) error {
			if frame == testPingFrame {
				panic("boom")
			}
			return nil
		}
		out := captureStderr(t, func() { servePing(t, gw, w) })
		if !strings.Contains(out, "ping write panicked") {
			t.Errorf("log = %q, want the recovered panic", out)
		}
		if names := withoutPings(w.buf.String()); !equalStrings(names, textStreamEvents) {
			t.Errorf("events = %v, want %v", names, textStreamEvents)
		}
	})
}

func TestMessagesPing_WriterWithoutFlusher(t *testing.T) {
	srv := silentUpstream(t, testSilence, testFirstChunk, testLastChunks)
	gw := newPingGateway(t, testPingEvery, srv.URL)
	rw := newRecordingWriter()
	servePing(t, gw, plainWriter{rw: rw})
	if body := rw.buf.String(); !strings.Contains(body, testPingFrame) || !equalStrings(withoutPings(body), textStreamEvents) {
		t.Fatalf("body = %q", body)
	}
	assertNoLateWrites(t, rw)
}
