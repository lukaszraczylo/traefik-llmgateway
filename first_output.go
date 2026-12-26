package traefikllmgateway

import (
	"bytes"
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// First output is the first stream event with text, reasoning text, a refusal or a tool call. Some
// servers send a role-only event before they read the prompt, so the first byte says nothing.

const (
	// defaultHoldMax ends the hold-back before a proxy in front, for example Cloudflare at 100 s,
	// cuts a request that has no response yet.
	defaultHoldMax = 90 * time.Second
	// holdMaxBytes caps the held events of one attempt.
	holdMaxBytes = 64 << 10
)

var (
	outputTextKeys  = [][]byte{[]byte(`"content"`), []byte(`"reasoning_content"`), []byte(`"reasoning"`), []byte(`"refusal"`), []byte(`"text"`), []byte(`"thinking"`), []byte(`"partial_json"`)}
	outputArrayKeys = [][]byte{[]byte(`"content"`), []byte(`"tool_calls"`), []byte(`"reasoning_details"`), []byte(`"images"`)}
	outputCallKeys  = [][]byte{[]byte(`"function_call"`), []byte(`"functionCall"`), []byte(`"inlineData"`), []byte(`"executableCode"`), []byte(`"audio"`)}
	outputTypeKey   = []byte(`"type"`)
	// A thinking block can open empty and stay silent, but the model has read the prompt by then.
	outputTypes = [][]byte{[]byte(`"tool_use"`), []byte(`"server_tool_use"`), []byte(`"mcp_tool_use"`), []byte(`"thinking"`), []byte(`"redacted_thinking"`)}
)

// jsonValueAt returns where the value of a key that ends at i starts, or -1 when no colon follows.
func jsonValueAt(data []byte, i int) int {
	i = skipJSONSpace(data, i)
	if i >= len(data) || data[i] != ':' {
		return -1
	}
	return skipJSONSpace(data, i+1)
}

// keyOpens reports whether key is followed by a value that starts with open and is not empty.
func keyOpens(data, key []byte, open, closing byte) bool {
	from := 0
	for from < len(data) {
		at := bytes.Index(data[from:], key)
		if at < 0 {
			return false
		}
		i := jsonValueAt(data, from+at+len(key))
		if i >= 0 && i < len(data) && data[i] == open {
			j := skipJSONSpace(data, i+1)
			if open == '"' {
				j = i + 1
			}
			if j < len(data) && data[j] != closing {
				return true
			}
		}
		from += at + len(key)
	}
	return false
}

// smartEventHasOutput reads one event payload of any provider format.
func smartEventHasOutput(data []byte) bool {
	for i := 0; i < len(outputTextKeys); i++ {
		if keyOpens(data, outputTextKeys[i], '"', '"') {
			return true
		}
	}
	for i := 0; i < len(outputArrayKeys); i++ {
		if keyOpens(data, outputArrayKeys[i], '[', ']') {
			return true
		}
	}
	for i := 0; i < len(outputCallKeys); i++ {
		if keyOpens(data, outputCallKeys[i], '{', '}') {
			return true
		}
	}
	at := bytes.Index(data, outputTypeKey)
	for at >= 0 {
		value := jsonValueAt(data, at+len(outputTypeKey))
		for i := 0; value >= 0 && i < len(outputTypes); i++ {
			if bytes.HasPrefix(data[value:], outputTypes[i]) {
				return true
			}
		}
		next := bytes.Index(data[at+1:], outputTypeKey)
		if next < 0 {
			break
		}
		at += 1 + next
	}
	return false
}

// outputDetector finds the first data line with output, across read boundaries.
type outputDetector struct {
	line []byte
}

func (d *outputDetector) feed(p []byte) bool {
	for {
		end := bytes.IndexAny(p, "\r\n")
		if end < 0 {
			d.line = append(d.line, p...)
			// A line this long is no role event.
			return len(d.line) > holdMaxBytes
		}
		line := p[:end]
		if len(d.line) > 0 {
			line = append(d.line, line...)
			d.line = d.line[:0]
		}
		line = bytes.TrimPrefix(line, []byte(sseBOM))
		if bytes.HasPrefix(line, []byte(sseDataField)) && smartEventHasOutput(line[len(sseDataField):]) {
			return true
		}
		p = p[end+1:]
	}
}

// outputProbe watches one streamed attempt for its first output.
type outputProbe struct {
	start time.Time
	at    time.Time
	// fb is the router's deadline, which the first output satisfies; nil without one.
	fb *firstByteGuard
	// hold keeps the events from the client until first output; nil when nothing is held.
	hold  *holdWriter
	det   outputDetector
	after time.Duration
	seen  bool
}

// begin restarts the probe for one HTTP try.
func (p *outputProbe) begin(start time.Time) {
	p.start = start
	p.det = outputDetector{}
}

// read feeds upstream bytes. It reports false when the deadline fired before the first output.
func (p *outputProbe) read(b []byte) bool {
	if p.seen || !p.det.feed(b) {
		return true
	}
	p.seen = true
	p.at = time.Now()
	p.after = p.at.Sub(p.start)
	if !p.fb.satisfy() {
		return false
	}
	if p.hold != nil {
		p.hold.release()
	}
	return true
}

type outputProbeCtxKey struct{ _ [5]int32 }

func withOutputProbe(ctx context.Context, p *outputProbe) context.Context {
	return context.WithValue(ctx, outputProbeCtxKey{}, p)
}

func outputProbeFromContext(ctx context.Context) *outputProbe {
	p, _ := ctx.Value(outputProbeCtxKey{}).(*outputProbe)
	return p
}

// holdWriter keeps headers and body from dst until release, so that another candidate can still
// answer. The hold budget and the size cap release it too. The adapter writes its own header map
// without a lock, so only a snapshot, taken on its goroutine at commit, ever goes to dst.
type holdWriter struct {
	dst http.ResponseWriter
	hdr http.Header
	// base is what hdr started as, so that release applies only the adapter's own changes.
	base http.Header
	// onCommit runs when the adapter commits, where the response used to start.
	onCommit func()
	// snap is hdr at the adapter's WriteHeader or first Write; nil before that.
	snap    http.Header
	timer   *time.Timer
	onPanic func(rec any)
	buf     []byte
	status  int
	mu      sync.Mutex
	done    bool
	// due means the hold ended before the adapter committed, so the commit releases.
	due bool
	// gone drops the attempt for good: nothing of it may reach dst.
	gone bool
	// stopped makes every later timer callback a no-op, also one that already waits for mu.
	stopped int32
}

func newHoldWriter(dst http.ResponseWriter, budget time.Duration, onPanic func(rec any), onCommit func()) *holdWriter {
	base := dst.Header().Clone()
	h := &holdWriter{dst: dst, base: base, hdr: base.Clone(), onPanic: onPanic, onCommit: onCommit}
	h.timer = time.AfterFunc(budget, h.expire)
	return h
}

func (h *holdWriter) expire() {
	defer func() {
		if rec := recover(); rec != nil {
			h.onPanic(rec)
		}
	}()
	h.mu.Lock()
	defer h.mu.Unlock()
	if atomic.LoadInt32(&h.stopped) == 0 {
		h.releaseLocked()
	}
}

func (h *holdWriter) Header() http.Header {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.done {
		return h.dst.Header()
	}
	return h.hdr
}

func (h *holdWriter) WriteHeader(status int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.done {
		h.dst.WriteHeader(status)
		return
	}
	h.status = status
	h.commitLocked()
	if h.due {
		h.releaseLocked()
	}
}

// commitLocked freezes the headers; only the adapter's goroutine calls it.
func (h *holdWriter) commitLocked() {
	if h.snap == nil {
		h.snap = h.hdr.Clone()
		if h.onCommit != nil {
			h.onCommit()
		}
	}
}

func (h *holdWriter) Write(b []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.done {
		return h.dst.Write(b)
	}
	if h.gone {
		return len(b), nil
	}
	h.buf = append(h.buf, b...)
	h.commitLocked()
	if h.due || len(h.buf) > holdMaxBytes {
		h.releaseLocked()
	}
	return len(b), nil
}

// Flush implements http.Flusher.
func (h *holdWriter) Flush() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if f, ok := h.dst.(http.Flusher); ok && h.done {
		f.Flush()
	}
}

func (h *holdWriter) holding() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.done
}

func (h *holdWriter) release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.releaseLocked()
}

func (h *holdWriter) releaseLocked() {
	if h.done || h.gone {
		return
	}
	if h.snap == nil {
		h.due = true
		return
	}
	h.done = true
	h.timer.Stop()
	applyHeaderChanges(h.dst.Header(), h.base, h.snap)
	if h.status != 0 {
		h.dst.WriteHeader(h.status)
	}
	// A failed write reaches the route through the status writer that dst is.
	// #nosec G705 -- the adapter's own response bytes, sent late, not markup built from input
	_, _ = h.dst.Write(h.buf) //nolint:gosec // see above
	h.buf = nil
	if f, ok := h.dst.(http.Flusher); ok {
		f.Flush()
	}
}

// stopTimer ends the timer's part: after it returns, the committed state changes only on the
// caller's goroutine.
func (h *holdWriter) stopTimer() {
	atomic.StoreInt32(&h.stopped, 1)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.timer.Stop()
}

// applyHeaderChanges writes what changed from base to snap, so a newer value in dst stays.
func applyHeaderChanges(dst, base, snap http.Header) {
	for k, v := range snap {
		if !sameValues(base[k], v) {
			dst[k] = v
		}
	}
	for k := range base {
		if _, ok := snap[k]; !ok {
			delete(dst, k)
		}
	}
}

func sameValues(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// abandon drops the held attempt after its adapter panicked.
func (h *holdWriter) abandon() {
	atomic.StoreInt32(&h.stopped, 1)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.gone = true
	h.timer.Stop()
	h.buf = nil
}

// finish releases what is held, unless discard drops an attempt that sent nothing.
func (h *holdWriter) finish(discard bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.done {
		return
	}
	if !discard {
		h.releaseLocked()
	}
	// Nothing to send, or dropped: a later write has no reader.
	h.done = true
	h.timer.Stop()
	h.buf = nil
}
