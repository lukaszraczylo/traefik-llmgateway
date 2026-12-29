package traefikllmgateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// defaultRequestTimeout is the idle-progress timeout when neither
// Config.RequestTimeout nor ProviderConfig.RequestTimeout is set (see README.md
// "Request timeout").
const defaultRequestTimeout = 5 * time.Minute

// errProviderTimeout marks an idle-progress abort. It never wraps
// context.Canceled, so callers can tell it from a client disconnect. The
// message does not blame the provider: the gateway can also be blocked writing
// to a slow client between reads.
var errProviderTimeout = errors.New("llmgateway: upstream progress stalled")

// resolveRequestTimeout parses a Go duration; empty gives the default. A bad or
// non-positive value is a construction error: "0s" must not bring back the
// wait-forever hang. label names the config field.
func resolveRequestTimeout(raw, label string) (time.Duration, error) {
	if raw == "" {
		return defaultRequestTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("llmgateway: %s: %w", label, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("llmgateway: %s must be positive, got %q", label, raw)
	}
	return d, nil
}

// resolveProviderTimeout lets a provider's own requestTimeout win over
// globalTimeout. The caller resolves the global value first, so that a bad one
// fails construction even when every provider overrides it.
func resolveProviderTimeout(providerName, providerRaw string, globalTimeout time.Duration) (time.Duration, error) {
	if providerRaw == "" {
		return globalTimeout, nil
	}
	return resolveRequestTimeout(providerRaw, fmt.Sprintf("provider %q: requestTimeout", providerName))
}

// watchdogBody aborts a response body after timeout without a successful read.
// It bounds only silence, never total duration (unlike http.Client.Timeout);
// Transport.ResponseHeaderTimeout bounds the header wait. The caller gives the
// CancelFunc of the request context; Close always calls it.
//
// onTimeout is the attemptRecorder, so that a stall after the headers counts as
// a failure. Such a request counts as two attempts: one success at header time
// and one failure.
//
// timedOut and the other flags use sync/atomic functions, not atomic.Bool,
// which Yaegi does not support. Latency fields are used only when armLatency
// got a recorder.
type watchdogBody struct {
	// Pointer-shaped fields first (fieldalignment).
	latencyStart    time.Time
	rc              io.ReadCloser
	fb              *firstByteGuard
	probe           *outputProbe
	cancel          context.CancelFunc
	timer           *time.Timer
	onTimeout       attemptRecorder
	onLatency       latencyRecorder
	label           string
	timeout         time.Duration
	ttfb            time.Duration
	timedOut        int32
	ttfbRecorded    int32
	latencyRecorded int32
	// idle is set by disarm: no read re-arms the timer after that.
	idle int32
	// done is set on a clean io.EOF. fire checks it, because a timer goroutine
	// that already started cannot be stopped.
	done int32
	// sse feeds the first-byte guard for a stream, where a keep-alive comment is not a first byte.
	sse       sseDataDetector
	streaming bool
	fbDone    bool
}

// newWatchdogBody arms the watchdog at once, when the headers have arrived, so
// the first body read is bounded too. label is formatted by the caller
// (provider or target). onTimeout may be nil.
func newWatchdogBody(rc io.ReadCloser, cancel context.CancelFunc, timeout time.Duration, label string, onTimeout attemptRecorder) *watchdogBody {
	wb := &watchdogBody{rc: rc, cancel: cancel, timeout: timeout, label: label, onTimeout: onTimeout}
	wb.timer = time.AfterFunc(timeout, wb.fire)
	return wb
}

// armLatency makes Close report one latencySample to rec; nil rec disables it.
// It is separate from newWatchdogBody, whose signature tests pin. start is
// taken before the request is sent, so TTFB includes the header round trip.
// streaming comes from the response Content-Type, not from the client's
// "stream" flag.
func (wb *watchdogBody) armLatency(start time.Time, streaming bool, rec latencyRecorder) {
	wb.onLatency = rec
	wb.latencyStart = start
	wb.streaming = streaming
}

// isEventStreamResponse reports a text/event-stream response.
func isEventStreamResponse(resp *http.Response) bool {
	return strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
}

// fire runs when timeout passes without progress: it marks timedOut, records
// the failure and cancels the request.
func (wb *watchdogBody) fire() {
	// After EOF or disarm, record no failure.
	if atomic.LoadInt32(&wb.done) == 1 || atomic.LoadInt32(&wb.idle) == 1 {
		return
	}
	atomic.StoreInt32(&wb.timedOut, 1)
	// Record before cancel: cancel unblocks a parked Read, whose caller must
	// find the failure already recorded.
	if wb.onTimeout != nil {
		wb.onTimeout(nil, wb.timeoutError())
	}
	wb.cancel()
}

// timeoutError wraps only errProviderTimeout: callers wrap errUpstream
// themselves.
func (wb *watchdogBody) timeoutError() error {
	return fmt.Errorf("%w: %s: no upstream progress for %s", errProviderTimeout, wb.label, wb.timeout)
}

// Read resets the timer only on err == nil and n > 0: a reader that returns (0,
// nil) must not hold the watchdog open. After fire, a failed read returns
// timeoutError; other errors pass through.
//
// TTFB is taken on n > 0 before the error check, because net/http can return
// the data and io.EOF in one Read. A clean EOF stops the timer at once: the
// caller can take long to write the body to the client before Close, and that
// must not count as a provider failure.
func (wb *watchdogBody) Read(p []byte) (int, error) {
	n, err := wb.rc.Read(p)
	if wb.fb != nil && !wb.fbDone && n > 0 && (!wb.streaming || wb.sse.feed(p[:n])) {
		wb.fbDone = true
		if !wb.fb.satisfy() {
			return 0, errFirstByteTimeout
		}
	}
	if wb.probe != nil && n > 0 && !wb.probe.read(p[:n]) {
		return 0, errFirstByteTimeout
	}
	if n > 0 && wb.onLatency != nil && atomic.LoadInt32(&wb.ttfbRecorded) == 0 {
		wb.ttfb = time.Since(wb.latencyStart)
		atomic.StoreInt32(&wb.ttfbRecorded, 1)
	}
	if err != nil {
		if err == io.EOF { //nolint:errorlint // io.EOF is returned bare per its own doc comment; wrapped by no known caller
			atomic.StoreInt32(&wb.done, 1)
			wb.timer.Stop()
		}
		if atomic.LoadInt32(&wb.timedOut) == 1 {
			return n, wb.timeoutError()
		}
		return n, err
	}
	if n > 0 && atomic.LoadInt32(&wb.idle) == 0 {
		wb.timer.Reset(wb.timeout)
	}
	return n, nil
}

// disarm stops the watchdog for a stream that may stay idle, such as an MCP
// event stream. The request context and Close still end it.
func (wb *watchdogBody) disarm() {
	atomic.StoreInt32(&wb.idle, 1)
	wb.timer.Stop()
}

// Close stops the timer, cancels the request context, closes the body and
// reports the latency sample once.
func (wb *watchdogBody) Close() error {
	wb.timer.Stop()
	wb.cancel()
	if wb.onLatency != nil && atomic.CompareAndSwapInt32(&wb.latencyRecorded, 0, 1) {
		sample := latencySample{
			duration:  time.Since(wb.latencyStart),
			streaming: wb.streaming,
		}
		if atomic.LoadInt32(&wb.ttfbRecorded) == 1 {
			sample.ttfb = wb.ttfb
			sample.hasTTFB = true
		}
		wb.onLatency(sample)
	}
	return wb.rc.Close()
}
