package traefikllmgateway

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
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

// openUpload sends the headers of a messages request and the first bytes of its body.
func openUpload(t *testing.T, addr, key, sent string, length int) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_, err = fmt.Fprintf(conn, "POST /v1/messages HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s", key, length, sent)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	return conn
}

func readStatus(t *testing.T, conn net.Conn) int {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.ReadAll(resp.Body)
	return resp.StatusCode
}

func waitHeld(t *testing.T, gw *Gateway, user string, n int) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		gw.userSlots.mu.Lock()
		got := gw.userSlots.held[user]
		gw.userSlots.mu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("slots held by %s = %d, want %d", user, got, n)
		}
	}
}

func TestBodyReadTimeout(t *testing.T) {
	gw, sink := newLogGateway(t, nil, func(c *Config) { c.BodyReadTimeout = "200ms" })
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)
	conn := openUpload(t, srv.Listener.Addr().String(), "sk-alice-secret", `{"model":`, 100)
	if got := readStatus(t, conn); got != http.StatusRequestTimeout {
		t.Fatalf("status = %d, want 408", got)
	}
	waitHeld(t, gw, "alice", 0)
	if len(gw.bodyAdmission) != 0 {
		t.Errorf("global slots held = %d", len(gw.bodyAdmission))
	}
	for deadline := time.Now().Add(3 * time.Second); sink.String() == "" && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	// The gateway ended this read, so the line must not blame the client.
	if line := sink.one(t); line["status"] != 408.0 || line["outcome"] != "error" || line["clientCanceled"] != false {
		t.Errorf("line = %v", line)
	}
}

func TestBodyReadTimeout_Off(t *testing.T) {
	gw, _ := newLogGateway(t, nil, func(c *Config) { c.BodyReadTimeout = "0" })
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)
	body := deadlineBody
	conn := openUpload(t, srv.Listener.Addr().String(), "sk-alice-secret", body[:10], len(body))
	time.Sleep(300 * time.Millisecond)
	_, _ = io.WriteString(conn, body[10:])
	if got := readStatus(t, conn); got != http.StatusOK {
		t.Fatalf("status = %d, want 200", got)
	}
}

// pacedReader hands out chunk bytes after each pause.
type pacedReader struct {
	pause time.Duration
	left  int
	chunk int
}

func (p *pacedReader) Read(b []byte) (int, error) {
	if p.left == 0 {
		return 0, io.EOF
	}
	time.Sleep(p.pause)
	n := p.chunk
	if n > len(b) {
		n = len(b)
	}
	if n > p.left {
		n = p.left
	}
	p.left -= n
	return n, nil
}

func (p *pacedReader) Close() error { return nil }

func TestBodyReadTimeout_MovesWithProgress(t *testing.T) {
	gw, _ := newLogGateway(t, nil, nil)
	_, rw, r := gw.beginRequest(httptest.NewRecorder(), logRequest("POST", "/v1/messages", "", ""))
	// 40 KiB every 100 ms is above the floor rate, for longer than the 200 ms grace.
	r.Body = &pacedReader{pause: 100 * time.Millisecond, chunk: 40 << 10, left: 320 << 10}
	gw.bodyReadTimeout = 200 * time.Millisecond
	b := gw.guardBody(r, "alice")
	defer b.finish()
	n, err := io.Copy(io.Discard, r.Body)
	if err != nil || n != 320<<10 || rw.sealed {
		t.Errorf("read %d bytes, err %v, sealed %v", n, err, rw.sealed)
	}
}

func TestMaxBodySlotsPerUser(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
		want  int
	}{{"default is half", 0, 503}, {"global count restores", 8, 200}} {
		t.Run(tc.name, func(t *testing.T) {
			gw, _ := newLogGateway(t, nil, func(c *Config) {
				c.MaxInFlightBodyRequests = 8
				c.MaxBodySlotsPerUser = tc.limit
			})
			srv := httptest.NewServer(gw)
			t.Cleanup(srv.Close)
			addr := srv.Listener.Addr().String()
			for i := 0; i < 4; i++ {
				openUpload(t, addr, "sk-alice-secret", "{", 100)
			}
			waitHeld(t, gw, "alice", 4)
			conn := openUpload(t, addr, "sk-alice-secret", deadlineBody, len(deadlineBody))
			if got := readStatus(t, conn); got != tc.want {
				t.Fatalf("fifth request of alice = %d, want %d", got, tc.want)
			}
			// Another user still has room.
			other := openUpload(t, addr, "sk-bob-secret", deadlineBody, len(deadlineBody))
			if got := readStatus(t, other); got == http.StatusServiceUnavailable {
				t.Errorf("bob = %d", got)
			}
		})
	}
}

func TestMaxBodySlotsPerUser_Default(t *testing.T) {
	gw, _ := newLogGateway(t, nil, nil)
	want := cap(gw.bodyAdmission) / 2
	if gw.userSlots.limit != want {
		t.Errorf("limit = %d, want %d", gw.userSlots.limit, want)
	}
}

// Three global slots are below the share rule: one user can use all of them, as before.
func TestMaxBodySlotsPerUser_SmallPoolHasNoShare(t *testing.T) {
	gw, _ := newLogGateway(t, nil, func(c *Config) { c.MaxInFlightBodyRequests = 3 })
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)
	var conns []net.Conn
	for i := 0; i < 3; i++ {
		conns = append(conns, openUpload(t, srv.Listener.Addr().String(), "sk-alice-secret", deadlineBody[:10], len(deadlineBody)))
	}
	waitHeld(t, gw, "alice", 3)
	for i, conn := range conns {
		_, _ = io.WriteString(conn, deadlineBody[10:])
		if got := readStatus(t, conn); got != http.StatusOK {
			t.Errorf("upload %d = %d, want 200", i, got)
		}
	}
}

func TestMaxBodySlotsPerUser_RefusalNamesTheUser(t *testing.T) {
	gw, sink := newLogGateway(t, nil, func(c *Config) {
		c.MaxInFlightBodyRequests = 3
		c.MaxBodySlotsPerUser = 1
	})
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().String()
	openUpload(t, addr, "sk-alice-secret", "{", 100)
	waitHeld(t, gw, "alice", 1)
	for i := 0; i < 3; i++ {
		if got := readStatus(t, openUpload(t, addr, "sk-alice-secret", deadlineBody, len(deadlineBody))); got != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", got)
		}
	}
	events := gw.events.ring.snapshot(eventRingCap)
	if len(events) != 1 || events[0].Kind != eventKindCapacity || events[0].User != "alice" || events[0].Message != userSlotsFullReason {
		t.Errorf("events = %+v, want one capacity event for alice", events)
	}
	for deadline := time.Now().Add(3 * time.Second); len(sink.lines(t)) < 3 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	for _, line := range sink.lines(t) {
		if line["reason"] != userSlotsFullReason {
			t.Errorf("line = %v, want the reason", line)
		}
	}
}

func TestBodyRefusal_PassthroughPeekNeverReachesTheUpstream(t *testing.T) {
	big := `{"pad":"` + strings.Repeat("a", maxModelPeekBytes) + `","model":"m1"}`
	for _, tc := range []struct {
		name   string
		status int
		hold   bool
	}{{"no slot", http.StatusServiceUnavailable, true}, {"too slow", http.StatusRequestTimeout, false}} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			gw, _ := newLogGateway(t, func(http.ResponseWriter, *http.Request) { atomic.AddInt32(&calls, 1) }, func(c *Config) {
				c.BodyReadTimeout = "200ms"
				c.MaxBodySlotsPerUser = 1
				c.Users.Inline[0].Limits = &LimitsConfig{CostPerDayUSD: 5}
				c.Pricing = map[string]*ModelPricing{"m1": {InputPerM: 1, OutputPerM: 1}}
			})
			srv := httptest.NewServer(gw)
			t.Cleanup(srv.Close)
			if tc.hold && !gw.userSlots.acquire("alice") {
				t.Fatal("cannot hold the slot")
			}
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			sent := big
			if !tc.hold {
				sent = big[:maxModelPeekBytes+10]
			}
			go func() {
				_, _ = fmt.Fprintf(conn, "POST /openai/v1/chat/completions HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer sk-alice-secret\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(big), sent)
			}()
			if got := readStatus(t, conn); got != tc.status {
				t.Fatalf("status = %d, want %d", got, tc.status)
			}
			time.Sleep(50 * time.Millisecond)
			if n := atomic.LoadInt32(&calls); n != 0 {
				t.Errorf("upstream calls = %d, want 0", n)
			}
		})
	}
}

// maxTotalDuration must end a body read that is still waiting, with and without bodyReadTimeout.
func TestBodyRead_TotalDeadline(t *testing.T) {
	for _, timeout := range []string{"1m", "0"} {
		t.Run(timeout, func(t *testing.T) {
			gw, _ := newLogGateway(t, nil, func(c *Config) { c.BodyReadTimeout, c.MaxTotalDuration = timeout, "200ms" })
			srv := httptest.NewServer(gw)
			t.Cleanup(srv.Close)
			conn := openUpload(t, srv.Listener.Addr().String(), "sk-alice-secret", `{"model":`, 100)
			if got := readStatus(t, conn); got != http.StatusGatewayTimeout {
				t.Fatalf("status = %d, want 504", got)
			}
			waitHeld(t, gw, "alice", 0)
		})
	}
}

// A 408 that loses against the total deadline must not leave the request without an answer.
func TestSlotBody_RefusalAfterTheDeadlineStaysOpen(t *testing.T) {
	gw, _ := newLogGateway(t, nil, nil)
	raw := httptest.NewRecorder()
	guard := &deadlineGuard{state: deadlineFired}
	rec := &requestRecord{writer: &responseRecorder{ResponseWriter: raw, guard: guard}, raw: raw}
	b := &slotBody{rec: rec, slots: gw.userSlots}
	b.refuse(http.StatusRequestTimeout, "invalid_request_error", "slow")
	if rec.writer.sealed {
		t.Error("sealed without an answer: answerDeadline cannot write the 504")
	}
}

func newAdmissionGateway(slots, waiters int) *Gateway {
	return &Gateway{
		bodyAdmission: make(chan struct{}, slots), bodyWaiting: make(chan struct{}, waiters),
	}
}

func claimForTest(ctx context.Context, g *Gateway) (*httptest.ResponseRecorder, func(), bool) {
	rec := httptest.NewRecorder()
	release, ok := g.acquireBodyAdmission(ctx, &statusTrackingWriter{ResponseWriter: rec}, writeOAIError)
	return rec, release, ok
}

func TestBodyAdmission_WaitsForASlot(t *testing.T) {
	t.Parallel()
	g := newAdmissionGateway(1, 1)
	g.bodyAdmission <- struct{}{}
	timer := time.AfterFunc(20*time.Millisecond, func() { <-g.bodyAdmission })
	defer timer.Stop()

	rec, release, ok := claimForTest(context.Background(), g)
	require.True(t, ok, rec.Body.String())
	assert.Len(t, g.bodyAdmission, 1)
	assert.Empty(t, g.bodyWaiting, "an admitted request leaves the queue")
	release()
	assert.Empty(t, g.bodyAdmission)
}

func TestBodyAdmission_RefusesAtOnceWhenTheQueueIsFull(t *testing.T) {
	t.Parallel()
	g := newAdmissionGateway(1, 1)
	g.bodyAdmission <- struct{}{}
	g.bodyWaiting <- struct{}{}

	start := time.Now()
	rec, release, ok := claimForTest(context.Background(), g)
	release()
	assert.False(t, ok)
	assert.Less(t, time.Since(start), bodyAdmissionWait/2)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
	assert.Len(t, g.bodyAdmission, 1, "a refusal releases no slot of another request")
}

func TestBodyAdmission_WaitEndsWithTheRequest(t *testing.T) {
	t.Parallel()
	g := newAdmissionGateway(1, 1)
	g.bodyAdmission <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, release, ok := claimForTest(ctx, g)
	release()
	assert.False(t, ok)
	assert.Less(t, time.Since(start), bodyAdmissionWait/2)
	assert.Empty(t, g.bodyWaiting)
	assert.Len(t, g.bodyAdmission, 1)
}

func TestBodyAdmission_BurstIsServedWithinTheCap(t *testing.T) {
	t.Parallel()
	const slots, burst = 3, 40
	g := newAdmissionGateway(slots, burst)
	var mu sync.Mutex
	held, most, served := 0, 0, 0
	var wg sync.WaitGroup
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, release, ok := claimForTest(context.Background(), g)
			defer release()
			if !ok {
				return
			}
			mu.Lock()
			held++
			served++
			if held > most {
				most = held
			}
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			held--
			mu.Unlock()
		}()
	}
	wg.Wait()
	assert.Equal(t, burst, served)
	assert.LessOrEqual(t, most, slots)
	assert.Empty(t, g.bodyAdmission)
	assert.Empty(t, g.bodyWaiting)
}
