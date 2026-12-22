package traefikllmgateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	// bodyReadFloorRate (bytes per second) moves the read deadline with progress: a body that
	// arrives at this rate or faster is never cut, whatever its size.
	bodyReadFloorRate = 64 << 10
	// bodyReadChunk bounds the private buffer of one timed read.
	bodyReadChunk = 64 << 10
)

// userSlotsFullReason tells a full user share apart from a full server.
const userSlotsFullReason = "one user holds too many request body slots"

var errBodyRefused = errors.New("llmgateway: the gateway stopped reading the request body")

// userSlots caps how many body-admission slots one user holds, so that one user's slow uploads
// leave slots for the others.
type userSlots struct {
	held  map[string]int
	limit int
	mu    sync.Mutex
}

func newUserSlots(limit int) *userSlots {
	return &userSlots{held: make(map[string]int), limit: limit}
}

func (s *userSlots) acquire(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held[name] >= s.limit {
		return false
	}
	s.held[name]++
	return true
}

func (s *userSlots) release(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held[name]--
	if s.held[name] <= 0 {
		delete(s.held, name)
	}
}

type bodyRead struct {
	err      error
	panicked any
	n        int
}

// slotBody takes the user's slot at the first read, so that no wait before the read holds it, and
// bounds the whole read. One goroutine reads it.
type slotBody struct {
	start time.Time
	io.ReadCloser
	// ctx ends when maxTotalDuration fires or the client leaves.
	ctx       context.Context
	slots     *userSlots
	rec       *requestRecord
	gate      func()
	err       error
	user      string
	timeout   time.Duration
	read      int64
	anthropic bool
	held      bool
	done      bool
}

// guardBody wraps r's body for a route that reads it under a body-admission slot. The caller
// defers finish.
func (g *Gateway) guardBody(r *http.Request, userName string) *slotBody {
	rec := recordOf(r.Context())
	if rec == nil || g.userSlots == nil || r.Body == nil {
		return nil
	}
	b := &slotBody{
		ReadCloser: r.Body, ctx: r.Context(), slots: g.userSlots, rec: rec, user: userName,
		timeout: g.bodyReadTimeout, anthropic: anthropicRoute(rec.route),
	}
	b.gate = func() { g.recordUserSlotsFull(rec) }
	r.Body = b
	return b
}

// finish releases the slot and stops guarding: later reads go straight to the body.
func (b *slotBody) finish() {
	if b == nil {
		return
	}
	b.done = true
	if b.held {
		b.held = false
		b.slots.release(b.user)
	}
}

func (b *slotBody) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	if b.done {
		return b.ReadCloser.Read(p)
	}
	if !b.held {
		if !b.slots.acquire(b.user) {
			b.rec.writer.Header().Set("Retry-After", strconv.Itoa(bodyAdmissionRetryAfterSeconds))
			b.rec.deny(userSlotsFullReason)
			if b.gate != nil {
				b.gate()
			}
			b.refuse(http.StatusServiceUnavailable, "server_error", "you have too many request bodies in progress; try again shortly")
			return 0, b.err
		}
		b.held = true
		b.start = time.Now()
	}
	n, err := b.timedRead(p)
	b.read += int64(n)
	if err != nil && b.err == nil {
		b.finish()
	}
	return n, err
}

func (b *slotBody) timedRead(p []byte) (int, error) {
	guard := b.rec.writer.guard
	if b.timeout <= 0 && guard == nil {
		return b.ReadCloser.Read(p)
	}
	// Stays nil with bodyReadTimeout off: only the context can end the wait then.
	var expired <-chan time.Time
	if b.timeout > 0 {
		allowed := b.timeout + time.Duration(float64(b.read)/bodyReadFloorRate*float64(time.Second))
		wait := allowed - time.Since(b.start)
		if wait <= 0 {
			return b.timeOut()
		}
		t := time.NewTimer(wait)
		defer t.Stop()
		expired = t.C
	}
	size := len(p)
	if size > bodyReadChunk {
		size = bodyReadChunk
	}
	// A blocked Read cannot be interrupted, so it runs aside with a buffer of its own.
	buf := make([]byte, size)
	ch := make(chan bodyRead, 1)
	go readBodyChunk(b.ReadCloser, buf, ch)
	select {
	case res := <-ch:
		// Raised again here, where recoverPanic can reach it.
		if res.panicked != nil {
			panic(res.panicked)
		}
		return copy(p, buf[:res.n]), res.err
	case <-expired:
		return b.timeOut()
	case <-b.ctx.Done():
		b.abandon()
		return 0, b.err
	}
}

// abandon gives up a read that still waits. The caller answers, or answerDeadline does.
func (b *slotBody) abandon() {
	b.err = errBodyRefused
	b.finish()
	// Without this the server waits for the rest of the body before it sends the answer.
	b.rec.writer.Header().Set("Connection", "close")
	// Behind a wrapper that does not allow it, the read ends when the connection closes.
	_ = http.NewResponseController(b.rec.raw).SetReadDeadline(time.Now())
}

// readBodyChunk recovers: a panic on this goroutine would end the process.
func readBodyChunk(r io.Reader, buf []byte, ch chan bodyRead) {
	res := bodyRead{}
	defer func() {
		res.panicked = recover()
		ch <- res
	}()
	res.n, res.err = r.Read(buf)
}

func (b *slotBody) timeOut() (int, error) {
	// The server cancels the context of a request whose read it cuts. That is not the client.
	b.rec.readCut = true
	b.abandon()
	b.refuse(http.StatusRequestTimeout, "invalid_request_error", "the request body arrived too slowly")
	return 0, b.err
}

// refuse answers in the route's error shape and drops what the handler writes afterwards.
func (b *slotBody) refuse(status int, errType, msg string) {
	b.err = errBodyRefused
	b.finish()
	w := b.rec.writer
	if b.anthropic {
		writeAnthropicError(w, status, errType, msg)
	} else {
		writeOAIError(w, status, errType, msg)
	}
	w.Flush()
	// An answer that lost against maxTotalDuration leaves the writer open for the 504.
	w.sealed = w.status != 0
}

func (g *Gateway) recordUserSlotsFull(rec *requestRecord) {
	log, suppressed := g.userSlotsGate.shouldLog(time.Now())
	if !log {
		return
	}
	g.logf("request body refused: %s (user %q)%s", userSlotsFullReason, rec.user, suppressedSuffix(suppressed))
	g.recordEvent(gatewayEvent{
		RequestID: rec.id, User: rec.user, Group: rec.group, Route: rec.route, Kind: eventKindCapacity,
		Status: http.StatusServiceUnavailable, Message: userSlotsFullReason,
	})
}
