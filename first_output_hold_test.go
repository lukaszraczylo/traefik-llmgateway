package traefikllmgateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The budget can end while the adapter still sets headers; the timer must not read them.
func TestHoldTimerNeverRacesTheAdapterHeaders(t *testing.T) {
	for i := 0; i < 300; i++ {
		dst := httptest.NewRecorder()
		h := newHoldWriter(dst, time.Duration(i%20)*time.Microsecond, func(any) {}, nil)
		header := h.Header()
		for j := 0; j < 50; j++ {
			header.Set("X-Attempt", "a")
			header.Del("X-Attempt")
		}
		header.Set("Content-Type", "text/event-stream")
		_, err := h.Write([]byte("data: a\n\n"))
		require.NoError(t, err)
		h.stopTimer()
		h.finish(false)
		require.Equal(t, "text/event-stream", dst.Header().Get("Content-Type"), "iteration %d", i)
		require.Equal(t, "data: a\n\n", dst.Body.String())
	}
}

func TestHoldBudgetBeforeWriteHeaderLosesNoHeader(t *testing.T) {
	t.Parallel()
	dst := httptest.NewRecorder()
	h := newHoldWriter(dst, time.Hour, func(any) {}, nil)
	header := h.Header()
	h.expire()
	assert.Empty(t, dst.Header(), "the timer touches no header map before the adapter committed")
	header.Set("Content-Type", "text/event-stream")
	h.WriteHeader(http.StatusOK)
	assert.Equal(t, "text/event-stream", dst.Header().Get("Content-Type"))
	assert.False(t, h.holding(), "the due release happens on the adapter's goroutine")
}

func TestHoldStopTimerBeatsAParkedCallback(t *testing.T) {
	dst := httptest.NewRecorder()
	h := newHoldWriter(dst, time.Hour, func(any) {}, nil)
	_, err := h.Write([]byte("data: a\n\n"))
	require.NoError(t, err)

	h.mu.Lock()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); h.expire() }()
	time.Sleep(20 * time.Millisecond)
	go func() { defer wg.Done(); h.stopTimer() }()
	time.Sleep(20 * time.Millisecond)
	h.mu.Unlock()
	wg.Wait()

	assert.True(t, h.holding(), "a callback that began before stopTimer releases nothing")
	assert.Zero(t, dst.Body.Len())
}

type panicResponse struct{ *httptest.ResponseRecorder }

func (panicResponse) Write([]byte) (int, error) { panic("client writer") }

func TestHoldTimerPanicLeavesTheWriterUsable(t *testing.T) {
	t.Parallel()
	var got any
	h := newHoldWriter(panicResponse{httptest.NewRecorder()}, time.Hour, func(rec any) { got = rec }, nil)
	_, err := h.Write([]byte("data: a\n\n"))
	require.NoError(t, err)
	h.expire()
	assert.Equal(t, "client writer", got)
	h.stopTimer()
	h.finish(true)
}

// newDroppingUpstream sends lead with a 200 and then drops the connection.
func newDroppingUpstream(t *testing.T, lead string) *timedUpstream {
	t.Helper()
	u := &timedUpstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, lead)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func TestFirstOutputDroppedStreamFailsOver(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		h, gw := firstOutputGateway(t, newDroppingUpstream(t, roleEvent), newTimedUpstream(t, 0, 0, roleEvent, textEvent+finishEvent), nil)
		shortDeadline(gw, 5*time.Second)
		sink := &logSink{}
		gw.requestOut = sink
		rec := streamChat(t, h, path)
		require.Equal(t, 200, rec.Code, "%s: %s", path, rec.Body.String())
		assert.Equal(t, "beta/b1", rec.Header().Get(headerRoutedModel), path)
		assert.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"), path)
		assert.NotContains(t, rec.Body.String(), "error", path)
		line := sink.one(t)
		assert.Equal(t, float64(2), line["attempts"], path)
		assert.Equal(t, float64(0), line["promptTokens"], "%s: the dropped attempt reported no usage, so nothing is billed for it", path)
	}
}

func TestFirstOutputDroppedStreamWithoutASecondModel(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		up := newDroppingUpstream(t, roleEvent)
		h, gw := firstOutputGateway(t, up, up, func(rc *SmartRouterConfig) { rc.Tiers[0].Models = []string{"a1"} })
		shortDeadline(gw, 5*time.Second)
		rec := streamChat(t, h, path)
		assert.Equal(t, http.StatusBadGateway, rec.Code, "%s: %s", path, rec.Body.String())
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"), path)
		assert.NotContains(t, rec.Body.String(), "data:", path)
	}
}
