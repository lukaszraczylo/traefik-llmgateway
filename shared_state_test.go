package traefikllmgateway

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

type sharedClock struct {
	t  time.Time
	mu sync.Mutex
}

func (c *sharedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *sharedClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// sharedRecStore wraps a counterStore, logging every key touched and optionally failing reads.
type sharedRecStore struct {
	counterStore
	failGet  error
	failIncr error
	reads    []string
	writes   []counterIncr
	mu       sync.Mutex
}

func (r *sharedRecStore) getMulti(keys []string) ([]int64, error) {
	r.mu.Lock()
	r.reads = append(r.reads, keys...)
	fail := r.failGet
	r.mu.Unlock()
	if fail != nil {
		return nil, fail
	}
	return r.counterStore.getMulti(keys)
}

func (r *sharedRecStore) incrMulti(e []counterIncr) ([]int64, error) {
	r.mu.Lock()
	if r.failIncr != nil {
		err := r.failIncr
		r.mu.Unlock()
		return nil, err
	}
	r.writes = append(r.writes, e...)
	r.mu.Unlock()
	return r.counterStore.incrMulti(e)
}

func (r *sharedRecStore) incrAndGetMulti(e []counterIncr, reads []string) ([]int64, []int64, error) {
	r.mu.Lock()
	if r.failIncr != nil {
		err := r.failIncr
		r.mu.Unlock()
		return nil, nil, err
	}
	r.writes = append(r.writes, e...)
	r.mu.Unlock()
	return r.counterStore.incrAndGetMulti(e, reads)
}

func (r *sharedRecStore) writesTo(suffix string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, w := range r.writes {
		if strings.HasSuffix(w.key, suffix) {
			n++
		}
	}
	return n
}

func (r *sharedRecStore) setFailIncr(err error) {
	r.mu.Lock()
	r.failIncr = err
	r.mu.Unlock()
}

func (r *sharedRecStore) setFail(err error) {
	r.mu.Lock()
	r.failGet = err
	r.mu.Unlock()
}

func sharedTestEnv() (*sharedRecStore, *sharedClock) {
	clk := &sharedClock{t: time.Unix(1_800_000_000, 0)}
	mem := newMemoryStore()
	mem.nowFn = clk.now
	return &sharedRecStore{counterStore: mem}, clk
}

// sharedTestLoop is one "pod": its own loop, writes run synchronously, no goroutine until touch.
func sharedTestLoop(store counterStore, clk *sharedClock) *sharedStateLoop {
	l := newSharedStateLoop(store, nil, nil)
	l.nowFn = clk.now
	sync := func(f func()) { f() }
	l.lossy = sync
	// Tests drive refresh by hand; closed keeps touch from starting the goroutine.
	l.closed = true
	return l
}

const (
	testBrkOpenBase = 30 * time.Second
	testBrkOpenMax  = 5 * time.Minute
	testBrkWindow   = time.Minute
)

func testBreaker(l *sharedStateLoop) *sharedBreaker {
	return newSharedBreaker(l, "req", []string{"p"}, 3, testBrkOpenBase, testBrkOpenMax, testBrkWindow)
}

func TestSharedBreakerTripsFleetWide(t *testing.T) {
	store, clk := sharedTestEnv()
	la, lb, lc := sharedTestLoop(store, clk), sharedTestLoop(store, clk), sharedTestLoop(store, clk)
	a, b, c := testBreaker(la), testBreaker(lb), testBreaker(lc)

	a.recordFailure("p")
	a.recordFailure("p")
	la.refresh()
	lc.refresh()
	if c.sharedOpen("p") {
		t.Fatal("C open after 2 fleet failures, want closed")
	}
	b.recordFailure("p")
	lb.refresh()
	if c.sharedOpen("p") {
		t.Fatal("C open before refresh, sharedOpen must not read the store")
	}
	lc.refresh()
	if !c.sharedOpen("p") {
		t.Fatal("C closed after threshold failures and a refresh, want open")
	}
	clk.advance(testBrkOpenBase + time.Second)
	if c.sharedOpen("p") {
		t.Fatal("C still open after the open window")
	}
}

func TestSharedBreakerOnlyOneOpener(t *testing.T) {
	store, clk := sharedTestEnv()
	loops := []*sharedStateLoop{sharedTestLoop(store, clk), sharedTestLoop(store, clk)}
	brks := []*sharedBreaker{testBreaker(loops[0]), testBreaker(loops[1])}
	// A flushes 2 (0 to 2), B flushes 2 (2 to 4, crosses 3), A flushes 1 more (reset after the trip, 1 to 2).
	brks[0].recordFailure("p")
	brks[0].recordFailure("p")
	loops[0].refresh()
	brks[1].recordFailure("p")
	brks[1].recordFailure("p")
	loops[1].refresh()
	brks[0].recordFailure("p")
	loops[0].refresh()
	if got := store.writesTo(":open"); got != 1 {
		t.Errorf("writes to open = %d, want 1", got)
	}
	if got := store.writesTo(":opens"); got != 1 {
		t.Errorf("increments of opens = %d, want 1", got)
	}
}

func TestSharedBreakerSuccessResets(t *testing.T) {
	store, clk := sharedTestEnv()
	la, lb, lc := sharedTestLoop(store, clk), sharedTestLoop(store, clk), sharedTestLoop(store, clk)
	a, b, c := testBreaker(la), testBreaker(lb), testBreaker(lc)

	a.recordFailure("p")
	a.recordFailure("p")
	la.refresh()
	lb.refresh()
	b.recordSuccess("p")
	// A's own local count stays; the fleet count is what C reads.
	lc.refresh()
	a2 := testBreaker(sharedTestLoop(store, clk))
	a2.recordFailure("p")
	a2.recordFailure("p")
	a2.loop.refresh()
	lc.refresh()
	if c.sharedOpen("p") {
		t.Fatal("C open after success reset then 2 failures, want closed")
	}
	a2.recordFailure("p")
	a2.loop.refresh()
	lc.refresh()
	if !c.sharedOpen("p") {
		t.Fatal("C closed after 3 failures since the reset, want open")
	}
}

func TestSharedBreakerSuccessWithoutFailuresWritesNothing(t *testing.T) {
	store, clk := sharedTestEnv()
	l := sharedTestLoop(store, clk)
	b := testBreaker(l)
	l.refresh()
	for i := 0; i < 5; i++ {
		b.recordSuccess("p")
	}
	if len(store.writes) != 0 {
		t.Errorf("healthy successes wrote %d entries, want 0", len(store.writes))
	}
}

func TestSharedBreakerBackoffDoubles(t *testing.T) {
	store, clk := sharedTestEnv()
	l := sharedTestLoop(store, clk)
	b := testBreaker(l)
	openKey := sharedBreakerKey("req", "p", "open")
	read := func() time.Duration {
		got, _ := store.getMulti([]string{openKey})
		return time.UnixMilli(got[0]).Sub(clk.now())
	}
	trip := func() {
		for i := 0; i < 3; i++ {
			b.recordFailure("p")
		}
		l.refresh()
	}
	want := []time.Duration{testBrkOpenBase, 2 * testBrkOpenBase, 4 * testBrkOpenBase, 8 * testBrkOpenBase, testBrkOpenMax, testBrkOpenMax}
	for i, w := range want {
		trip()
		if got := read(); got != w {
			t.Fatalf("trip %d open for %v, want %v", i+1, got, w)
		}
		clk.advance(w + time.Second)
	}
}

func TestSharedBreakerOpenDurationTable(t *testing.T) {
	b := testBreaker(nil)
	for _, tc := range []struct {
		opens int64
		want  time.Duration
	}{
		{1, 30 * time.Second}, {2, time.Minute}, {3, 2 * time.Minute}, {4, 4 * time.Minute},
		{5, 5 * time.Minute}, {100, 5 * time.Minute},
	} {
		if got := b.openDuration(tc.opens); got != tc.want {
			t.Errorf("openDuration(%d) = %v, want %v", tc.opens, got, tc.want)
		}
	}
}

func inflightEnv(maxReq time.Duration) (*sharedRecStore, *sharedClock, func() (*sharedStateLoop, *sharedInflight)) {
	store, clk := sharedTestEnv()
	return store, clk, func() (*sharedStateLoop, *sharedInflight) {
		l := sharedTestLoop(store, clk)
		return l, newSharedInflight(l, []string{"p"}, maxReq)
	}
}

func TestSharedInflightSums(t *testing.T) {
	store, _, mk := inflightEnv(10 * time.Minute)
	la, a := mk()
	lb, b := mk()
	lc, c := mk()
	end1 := a.begin("p")
	a.begin("p")
	b.begin("p")
	if got := store.writesTo(":s"); got != 0 {
		t.Fatalf("begin wrote %d entries before a flush, want 0", got)
	}
	la.refresh()
	lb.refresh()
	lc.refresh()
	if got := c.shared("p"); got != 3 {
		t.Fatalf("shared = %d, want 3", got)
	}
	end1()
	end1() // a second end must not double-count
	la.refresh()
	lc.refresh()
	if got := c.shared("p"); got != 2 {
		t.Fatalf("shared after one end = %d, want 2", got)
	}
	if got := c.merged("p", 5); got != 5 {
		t.Errorf("merged(local 5) = %d, want 5", got)
	}
	if got := c.merged("p", 1); got != 2 {
		t.Errorf("merged(local 1) = %d, want 2", got)
	}
}

func TestSharedInflightCrashLeakExpires(t *testing.T) {
	_, clk, mk := inflightEnv(10 * time.Minute)
	la, a := mk()
	lc, c := mk()
	a.begin("p") // never ended: the pod crashed
	la.refresh()
	lc.refresh()
	if got := c.shared("p"); got != 1 {
		t.Fatalf("shared = %d, want 1", got)
	}
	clk.advance(time.Duration(c.epochs) * sharedInflightEpoch)
	lc.refresh()
	if got := c.shared("p"); got != 0 {
		t.Fatalf("shared after %d epochs = %d, want 0", c.epochs, got)
	}
}

func TestSharedInflightEndInLaterEpochCreditsStartEpoch(t *testing.T) {
	_, clk, mk := inflightEnv(10 * time.Minute)
	la, a := mk()
	lc, c := mk()
	end := a.begin("p")
	la.refresh()
	clk.advance(sharedInflightEpoch + time.Second)
	end()
	la.refresh()
	lc.refresh()
	if got := c.shared("p"); got != 0 {
		t.Fatalf("shared = %d, want 0 (end credited to the start epoch)", got)
	}
}

func TestSharedInflightNegativeEpochClamped(t *testing.T) {
	store, clk, mk := inflightEnv(10 * time.Minute)
	lc, c := mk()
	e := c.epochOf(clk.now())
	// Epoch e-1 saw more finishes than starts; epoch e has 2 open.
	if _, err := store.incrMulti([]counterIncr{
		{key: c.epochKey("p", e-1, "s"), delta: 1, ttl: time.Hour},
		{key: c.epochKey("p", e-1, "f"), delta: 3, ttl: time.Hour},
		{key: c.epochKey("p", e, "s"), delta: 2, ttl: time.Hour},
	}); err != nil {
		t.Fatal(err)
	}
	lc.refresh()
	if got := c.shared("p"); got != 2 {
		t.Fatalf("shared = %d, want 2", got)
	}
}

func TestSharedInflightLearnedLimit(t *testing.T) {
	_, clk, mk := inflightEnv(time.Minute)
	_, a := mk()
	lc, c := mk()
	if got := c.learnedLimit("p", 7); got != 7 {
		t.Fatalf("before any shared limit = %d, want local 7", got)
	}
	a.setLearnedLimit("p", 4)
	a.setLearnedLimit("p", 6) // last writer wins
	lc.refresh()
	if got := c.learnedLimit("p", 7); got != 6 {
		t.Fatalf("learnedLimit = %d, want shared 6", got)
	}
	clk.advance(sharedInflightLimitTTL + time.Second)
	lc.refresh()
	if got := c.learnedLimit("p", 7); got != 7 {
		t.Fatalf("after TTL = %d, want local 7", got)
	}
}

func TestSharedStateStoreErrorFallsBackLocal(t *testing.T) {
	store, clk := sharedTestEnv()
	la, lc := sharedTestLoop(store, clk), sharedTestLoop(store, clk)
	a, c := testBreaker(la), testBreaker(lc)
	for i := 0; i < 3; i++ {
		a.recordFailure("p")
	}
	la.refresh()
	lc.refresh()
	if !c.sharedOpen("p") {
		t.Fatal("setup: C should see the shared open")
	}

	store.setFail(errors.New("redis down"))
	lc.refresh()
	lc.refresh()
	if !lc.stale() {
		t.Error("loop not marked stale after failed refreshes")
	}
	if !c.sharedOpen("p") {
		t.Error("last-known shared open dropped before 3 failed refreshes")
	}
	lc.refresh()
	if c.sharedOpen("p") {
		t.Error("shared open still used after 3 failed refreshes, want absent")
	}

	store.setFail(nil)
	lc.refresh()
	if lc.stale() {
		t.Error("loop still stale after a good refresh")
	}
}

func TestSharedStateChunkedRefresh(t *testing.T) {
	store, clk := sharedTestEnv()
	l := sharedTestLoop(store, clk)
	ids := make([]string, 0, 700)
	for i := 0; i < 700; i++ {
		ids = append(ids, "prov"+string(rune('a'+i%26))+strings.Repeat("x", i/26))
	}
	b := newSharedBreaker(l, "req", ids, 3, testBrkOpenBase, testBrkOpenMax, testBrkWindow)
	b.recordFailure(ids[699])
	l.refresh()
	if want := 700 * sharedBreakerKeysPerID; len(store.reads) != want {
		t.Fatalf("keys read = %d, want %d", len(store.reads), want)
	}
	if l.stale() {
		t.Error("stale after a chunked successful refresh")
	}
}

func TestSharedStateOffNoKeys(t *testing.T) {
	store, _ := sharedTestEnv()
	b := newSharedBreaker(nil, "req", []string{"p"}, 3, testBrkOpenBase, testBrkOpenMax, testBrkWindow)
	in := newSharedInflight(nil, []string{"p"}, time.Minute)
	for i := 0; i < 4; i++ {
		b.recordFailure("p")
		b.recordSuccess("p")
		b.sharedOpen("p")
	}
	in.begin("p")()
	in.shared("p")
	in.merged("p", 1)
	in.setLearnedLimit("p", 3)
	in.learnedLimit("p", 1)
	if len(store.reads) != 0 || len(store.writes) != 0 {
		t.Fatalf("nil loop touched the store: %d reads, %d writes", len(store.reads), len(store.writes))
	}
}

func TestSharedStateConfigValidation(t *testing.T) {
	on, off := true, false
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	for _, tc := range []struct {
		redis   *RedisConfig
		name    string
		wantErr bool
		wantLp  bool
	}{
		{&RedisConfig{SharedState: &on}, "on without address", true, false},
		{&RedisConfig{SharedState: &off}, "off without address", true, false}, // pre-existing address error
		{&RedisConfig{Address: "127.0.0.1:0", SharedState: &on}, "on with address", false, true},
		{&RedisConfig{Address: "127.0.0.1:0", SharedState: &off}, "off with address", false, false},
		{&RedisConfig{Address: "127.0.0.1:0"}, "nil with address", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := CreateConfig()
			cfg.Providers = map[string]*ProviderConfig{"openai": {Type: "openai", APIKey: "k"}}
			cfg.Redis = tc.redis
			h, err := New(context.Background(), next, cfg, "llmgw")
			if tc.wantErr {
				if err == nil {
					t.Fatal("want error")
				}
				if tc.redis.SharedState != nil && *tc.redis.SharedState && !strings.Contains(err.Error(), "sharedState") {
					t.Errorf("error %q does not name sharedState", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			gw := h.(*Gateway)
			defer gw.Close()
			if got := gw.sharedState != nil; got != tc.wantLp {
				t.Errorf("sharedState loop present = %v, want %v", got, tc.wantLp)
			}
		})
	}
}

func TestSharedStateNoRedisNoLoop(t *testing.T) {
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: "openai", APIKey: "k"}}
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	if err != nil {
		t.Fatal(err)
	}
	if h.(*Gateway).sharedState != nil {
		t.Error("loop built with no Redis")
	}
}

func TestSharedStateLoopLifecycle(t *testing.T) {
	store, clk := sharedTestEnv()
	l := newSharedStateLoop(store, nil, nil)
	l.nowFn = clk.now
	l.every = 5 * time.Millisecond
	b := testBreaker(l)
	b.recordFailure("p") // touch starts the goroutine
	deadline := time.Now().Add(2 * time.Second)
	for {
		l.mu.Lock()
		running := l.running
		l.mu.Unlock()
		if running || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	// Idle past the stop interval: the next tick ends the goroutine.
	clk.advance(sharedStateIdleStop + time.Second)
	l.mu.Lock()
	done := l.done
	l.mu.Unlock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not stop on idle")
	}
	l.mu.Lock()
	if l.running {
		t.Error("running still set after idle stop")
	}
	l.mu.Unlock()

	// A new use restarts it; close stops it for good and blocks restarts.
	b.sharedOpen("p")
	l.mu.Lock()
	stop, done := l.stop, l.done
	l.mu.Unlock()
	l.close()
	select {
	case <-stop:
	default:
		t.Fatal("close did not signal stop")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not stop on close")
	}
	b.sharedOpen("p")
	l.mu.Lock()
	if l.running {
		t.Error("closed loop restarted")
	}
	l.mu.Unlock()
}

func TestSharedStateLoopRecoversFromPanic(t *testing.T) {
	store, clk := sharedTestEnv()
	l := newSharedStateLoop(store, nil, nil)
	l.nowFn = clk.now
	l.every = 5 * time.Millisecond
	l.register(panicPrimitive{})
	l.touch()
	l.mu.Lock()
	done := l.done
	l.mu.Unlock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("panicking refresh did not end the goroutine cleanly")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running {
		t.Error("running still set after panic")
	}
}

type panicPrimitive struct{}

func (panicPrimitive) keys(time.Time) []string { return []string{"k"} }
func (panicPrimitive) apply([]int64)           { panic("boom") }

func TestSharedStateIDs(t *testing.T) {
	cfg := &Config{
		Providers: map[string]*ProviderConfig{"b": {}, "a": {}},
		SmartRouters: map[string]*SmartRouterConfig{
			"r": {Decision: &SmartRouterDecisionConfig{Provider: "c"}},
			"s": {},
			"t": nil,
		},
	}
	got := strings.Join(sharedStateIDs(cfg), ",")
	if got != "a,b,c" {
		t.Errorf("ids = %q, want a,b,c", got)
	}
}

func TestSharedInflightFlushErrorRetains(t *testing.T) {
	store, _, mk := inflightEnv(10 * time.Minute)
	la, a := mk()
	lc, c := mk()
	end := a.begin("p")
	a.begin("p")
	a.begin("p")
	end()
	store.setFailIncr(&notAppliedError{err: errors.New("redis down")})
	la.refresh()
	a.begin("p") // lands on top of the retained deltas
	la.refresh()
	lc.refresh()
	if got := c.shared("p"); got != 0 {
		t.Fatalf("shared during outage = %d, want 0", got)
	}
	store.setFailIncr(nil)
	la.refresh()
	lc.refresh()
	if got := c.shared("p"); got != 3 {
		t.Fatalf("shared after recovery = %d, want 3 (4 started, 1 finished)", got)
	}
	if got := store.writesTo(":s"); got != 1 {
		t.Errorf("start-counter writes = %d, want 1 summed delta", got)
	}
	for _, w := range store.writes {
		if strings.HasSuffix(w.key, ":s") && w.delta != 4 {
			t.Errorf("start delta = %d, want 4", w.delta)
		}
	}
	la.refresh()
	if got := store.writesTo(":s"); got != 1 {
		t.Errorf("a flushed delta was written again: %d writes", got)
	}
}

func TestSharedInflightDropsDeadEpochDeltas(t *testing.T) {
	store, clk, mk := inflightEnv(10 * time.Minute)
	la, a := mk()
	a.begin("p")
	store.setFailIncr(errors.New("redis down"))
	clk.advance(time.Duration(a.epochs+1) * sharedInflightEpoch)
	la.refresh()
	store.setFailIncr(nil)
	la.refresh()
	if got := store.writesTo(":s"); got != 0 {
		t.Errorf("wrote %d counters for an epoch past its TTL, want 0", got)
	}
	a.mu.Lock()
	n := len(a.acc)
	a.mu.Unlock()
	if n != 0 {
		t.Errorf("accumulator holds %d dead entries", n)
	}
}

func TestSharedInflightNoGoroutinePerRequest(t *testing.T) {
	store, _, mk := inflightEnv(10 * time.Minute)
	_, a := mk()
	before := runtime.NumGoroutine()
	for i := 0; i < 1000; i++ {
		a.begin("p")()
	}
	if after := runtime.NumGoroutine(); after > before+1 {
		t.Errorf("goroutines %d -> %d across 1000 begin/end", before, after)
	}
	if len(store.writes) != 0 {
		t.Errorf("begin/end wrote %d entries to the store, want 0", len(store.writes))
	}
}

func TestSharedStateCloseFlushes(t *testing.T) {
	store, clk := sharedTestEnv()
	l := newSharedStateLoop(store, nil, nil)
	l.nowFn = clk.now
	l.every = time.Hour
	in := newSharedInflight(l, []string{"p"}, time.Minute)
	b := testBreaker(l)
	b.recordFailure("p")
	in.begin("p")
	l.close()
	if got := store.writesTo(":s"); got != 1 {
		t.Errorf("close flushed %d in-flight writes, want 1", got)
	}
	if got := store.writesTo(":fails"); got != 1 {
		t.Errorf("close flushed %d failure writes, want 1", got)
	}
}

func TestSharedStateNoIdleStopWithPendingDeltas(t *testing.T) {
	store, clk := sharedTestEnv()
	l := newSharedStateLoop(store, nil, nil)
	l.nowFn = clk.now
	l.every = 5 * time.Millisecond
	in := newSharedInflight(l, []string{"p"}, 20*time.Minute)
	store.setFailIncr(&notAppliedError{err: errors.New("redis down")})
	in.begin("p")
	clk.advance(sharedStateIdleStop + time.Second)
	time.Sleep(50 * time.Millisecond)
	l.mu.Lock()
	running := l.running
	l.mu.Unlock()
	if !running {
		t.Fatal("loop idle-stopped with unflushed deltas")
	}
	store.setFailIncr(nil)
	deadline := time.Now().Add(2 * time.Second)
	for store.writesTo(":s") == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if store.writesTo(":s") != 1 {
		t.Error("pending delta never flushed")
	}
	l.close()
}

func TestSharedBreakerSuccessClosesOpen(t *testing.T) {
	store, clk := sharedTestEnv()
	la, lb, lc := sharedTestLoop(store, clk), sharedTestLoop(store, clk), sharedTestLoop(store, clk)
	a, b, c := testBreaker(la), testBreaker(lb), testBreaker(lc)
	for i := 0; i < 3; i++ {
		a.recordFailure("p")
	}
	la.refresh()
	lb.refresh()
	if !b.sharedOpen("p") {
		t.Fatal("B shared view closed after the trip")
	}
	b.recordSuccess("p")
	lc.refresh()
	if c.sharedOpen("p") {
		t.Fatal("C still sees open after B's success")
	}
	if b.sharedOpen("p") {
		t.Fatal("B still sees open right after its own success")
	}
}

func freshBreakerKeys(kind string, ids []string) []string {
	var out []string
	for _, id := range ids {
		out = append(out, sharedBreakerKey(kind, id, "open"), sharedBreakerKey(kind, id, "fails"), sharedBreakerKey(kind, id, "opens"))
	}
	return out
}

func freshInflightKeys(s *sharedInflight, now time.Time) []string {
	e := s.epochOf(now)
	var out []string
	for _, id := range s.ids {
		for i := 0; i < s.epochs; i++ {
			out = append(out, s.epochKey(id, e-int64(i), "s"), s.epochKey(id, e-int64(i), "f"))
		}
		out = append(out, sharedInflightKey(id, "limit"))
	}
	return out
}

func TestSharedBreakerKeys_MatchFreshBuild(t *testing.T) {
	ids := []string{"a", "b", "c"}
	b := newSharedBreaker(nil, sharedKindRequest, ids, 3, time.Second, time.Minute, time.Minute)
	want := freshBreakerKeys(sharedKindRequest, ids)
	assert.Equal(t, want, b.keys(time.Unix(0, 0)))
	assert.Equal(t, want, b.keys(time.Unix(1e9, 0)))
	assert.Equal(t, want, b.keys(time.Unix(0, 0)))
}

func TestSharedInflightKeys_MatchFreshBuild(t *testing.T) {
	s := newSharedInflight(nil, []string{"a", "b"}, 15*time.Minute)
	t0 := time.Unix(1_700_000_000, 0)
	sameEpoch := t0.Add(10 * time.Second)
	assert.Equal(t, s.epochOf(t0), s.epochOf(sameEpoch))
	next := t0.Add(sharedInflightEpoch)
	for _, now := range []time.Time{t0, sameEpoch, t0, next, next, t0, next.Add(time.Hour)} {
		assert.Equal(t, freshInflightKeys(s, now), s.keys(now))
	}
}

func TestShareDecisionBreakers_KeysOnlyDecisionProviders(t *testing.T) {
	routers := map[string]*smartRouter{}
	for name, prov := range map[string]string{"r1": "p3", "r2": "p1", "r3": "p3", "r4": ""} {
		rt := &smartRouter{name: name}
		if prov != "" {
			rt.decision = &smartDecisionCfg{provider: prov, dec: newSmartDecider(time.Now)}
		}
		routers[name] = rt
	}
	l := newSharedStateLoop(newMemoryStore(), func(f func()) {}, nil)
	g := &Gateway{sharedState: l, registry: &modelRegistry{routers: routers}}
	g.shareDecisionBreakers()

	prims := l.snapshot()
	if !assert.Len(t, prims, 1) {
		return
	}
	assert.Equal(t, freshBreakerKeys(sharedKindDecision, []string{"p1", "p3"}), prims[0].keys(time.Now()))
	for _, rt := range []*smartRouter{routers["r1"], routers["r2"], routers["r3"]} {
		assert.NotNil(t, rt.decision.dec.shared)
		assert.Equal(t, rt.decision.provider, rt.decision.dec.key)
	}
}

func sharedConcurrencyCfg(c *Config) {
	c.ConcurrencyAutodetect = true
	c.MaxConcurrency = 1
	rc := c.SmartRouters[routerName]
	rc.KeywordRules = nil
	rc.SaturationDowngrade = true
	rc.Tiers = []SmartRouterTier{
		{Name: "t0", MinScore: 0, Models: []string{"a1"}},
		{Name: "t1", MinScore: 100, Models: []string{"b1"}},
		{Name: "t2", MinScore: 400, Models: []string{"c1"}},
	}
}

func TestSharedInflightAcrossGateways(t *testing.T) {
	a, b, _, _, _ := sharedGatewayPair(t, sharedConcurrencyCfg)
	rt := b.registry.routers[routerName]

	if got := planOf(t, b, rt, userReq(downgradeAsk)); got.downgradedFrom != "" {
		t.Fatalf("B downgraded with nothing in flight: %q", got.downgradedFrom)
	}
	end := a.concurrency.begin("beta")
	a.sharedState.refresh()
	b.sharedState.refresh()
	if in, lim := b.concurrency.load("beta"); in != 1 || lim != 1 {
		t.Fatalf("B load = (%d, %d), want (1, 1)", in, lim)
	}
	plan := planOf(t, b, rt, userReq(downgradeAsk))
	if plan.downgradedFrom != "t1" || plan.startTier != "t0" {
		t.Fatalf("B plan = start %q from %q, want t0 downgraded from t1", plan.startTier, plan.downgradedFrom)
	}
	end()
	end()
	a.sharedState.refresh()
	b.sharedState.refresh()
	if in, _ := b.concurrency.load("beta"); in != 0 {
		t.Fatalf("B in-flight = %d after A ended, want 0", in)
	}
}

func TestSharedLearnedLimitAcrossGateways(t *testing.T) {
	a, b, _, _, _ := sharedGatewayPair(t, func(c *Config) { c.ConcurrencyAutodetect = true })
	var ends []func()
	for i := 0; i < 4; i++ {
		ends = append(ends, a.concurrency.begin("alpha"))
	}
	a.sharedState.refresh()
	a.concurrency.observe("alpha", &http.Response{StatusCode: http.StatusTooManyRequests}, nil)
	b.sharedState.refresh()
	if got := b.concurrency.limit("alpha"); got != 2 {
		t.Fatalf("B limit = %d, want 2 (half of the fleet in-flight)", got)
	}
	for _, e := range ends {
		e()
	}
}

func TestSharedStateOffIdenticalConcurrency(t *testing.T) {
	gw, _ := sharedOffGateway(t)
	gw.concurrency = newConcurrencyLearner(0)
	gw.wireSharedState(&Config{})
	rec, _ := sharedTestEnv()
	gw.limiter.store = rec
	ref := newConcurrencyLearner(0)
	var gwEnds, refEnds []func()
	for i := 0; i < 5; i++ {
		gwEnds = append(gwEnds, gw.concurrency.begin("alpha"))
		refEnds = append(refEnds, ref.begin("alpha"))
	}
	resp := &http.Response{StatusCode: http.StatusTooManyRequests}
	ok := &http.Response{StatusCode: http.StatusOK}
	for _, r := range []*http.Response{resp, ok, ok, ok, ok, ok} {
		gw.concurrency.observe("alpha", r, nil)
		ref.observe("alpha", r, nil)
		gi, gl := gw.concurrency.load("alpha")
		ri, rl := ref.load("alpha")
		if gi != ri || gl != rl || gw.concurrency.limit("alpha") != ref.limit("alpha") {
			t.Fatalf("diverged: gw (%d,%d) ref (%d,%d)", gi, gl, ri, rl)
		}
	}
	for i := range gwEnds {
		gwEnds[i]()
		refEnds[i]()
	}
	if len(rec.reads) != 0 || len(rec.writes) != 0 {
		t.Fatalf("store touched with sharedState off: %d reads, %d writes", len(rec.reads), len(rec.writes))
	}
}

func TestMaxProviderTimeout(t *testing.T) {
	cases := []struct {
		cfg  *Config
		name string
		want time.Duration
	}{
		{&Config{}, "default", defaultRequestTimeout},
		{&Config{RequestTimeout: "10s"}, "global", 10 * time.Second},
		{&Config{RequestTimeout: "10s", Providers: map[string]*ProviderConfig{"a": {RequestTimeout: "20m"}, "b": nil}}, "provider longer", 20 * time.Minute},
		{&Config{RequestTimeout: "10m", Providers: map[string]*ProviderConfig{"a": {RequestTimeout: "1m"}}}, "provider shorter", 10 * time.Minute},
		{&Config{RequestTimeout: "x"}, "bad global falls back", defaultRequestTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := maxProviderTimeout(tc.cfg); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// sharedGatewayPair builds two gateways from one config over one shared store and fake clock, as two pods of a fleet.
func sharedGatewayPair(t *testing.T, mut func(*Config)) (a, b *Gateway, store *sharedRecStore, clk *sharedClock, cfg *Config) {
	t.Helper()
	ba := newRouterBackend(200, successRespBody)
	bb := newRouterBackend(200, successRespBody)
	bc := newRouterBackend(200, successRespBody)
	t.Cleanup(func() { closeBackends(ba, bb, bc) })
	cfg = routerTestConfig(ba, bb, bc, threeTiers())
	if mut != nil {
		mut(cfg)
	}
	store, clk = sharedTestEnv()
	pod := func() *Gateway {
		_, gw := buildRouterGateway(t, cfg)
		gw.sharedState = sharedTestLoop(store, clk)
		gw.wireSharedState(cfg)
		return gw
	}
	return pod(), pod(), store, clk, cfg
}

// sharedOffGateway is a gateway with redis.sharedState off: no loop, so wireSharedState must change nothing.
func sharedOffGateway(t *testing.T) (*Gateway, *Config) {
	t.Helper()
	ba := newRouterBackend(200, successRespBody)
	bb := newRouterBackend(200, successRespBody)
	bc := newRouterBackend(200, successRespBody)
	t.Cleanup(func() { closeBackends(ba, bb, bc) })
	cfg := routerTestConfig(ba, bb, bc, threeTiers())
	_, gw := buildRouterGateway(t, cfg)
	if gw.sharedState != nil {
		t.Fatal("sharedState loop built with the switch off")
	}
	gw.wireSharedState(cfg)
	return gw, cfg
}

func TestSharedRequestBreakerAcrossGateways(t *testing.T) {
	a, b, _, _, _ := sharedGatewayPair(t, nil)
	for i := 0; i < requestBreakerFailureThreshold; i++ {
		a.failoverHealth.record("alpha", false)
	}
	if b.failoverHealth.healthy("alpha") != true {
		t.Fatal("B unhealthy before any refresh, healthy must not read the store")
	}
	a.sharedState.refresh()
	b.sharedState.refresh()
	if b.failoverHealth.healthy("alpha") {
		t.Fatal("B healthy after A tripped the breaker and one refresh, want unhealthy")
	}
	if !b.failoverHealth.healthy("beta") {
		t.Fatal("B beta unhealthy, a trip on alpha must not leak to other providers")
	}
	b.failoverHealth.record("alpha", true)
	b.sharedState.refresh()
	if !b.failoverHealth.healthy("alpha") {
		t.Fatal("B still unhealthy after a success, want closed")
	}
}

func TestSharedRequestBreakerLocalWhileStoreDown(t *testing.T) {
	a, _, store, _, _ := sharedGatewayPair(t, nil)
	store.setFail(errors.New("redis down"))
	for i := 0; i < requestBreakerFailureThreshold; i++ {
		a.failoverHealth.record("alpha", false)
	}
	a.sharedState.refresh()
	if a.failoverHealth.healthy("alpha") {
		t.Fatal("A healthy after its own threshold failures with the store down, want the local breaker open")
	}
}

func TestSharedRequestBreakerClosesAfterWindow(t *testing.T) {
	a, b, _, clk, _ := sharedGatewayPair(t, nil)
	for i := 0; i < requestBreakerFailureThreshold; i++ {
		a.failoverHealth.record("alpha", false)
	}
	a.sharedState.refresh()
	b.sharedState.refresh()
	clk.advance(requestBreakerOpenDuration + time.Second)
	if !b.failoverHealth.healthy("alpha") {
		t.Fatal("B unhealthy after the open window elapsed")
	}
}

func TestSharedStateOffIdenticalRequestBreaker(t *testing.T) {
	gw, _ := sharedOffGateway(t)
	rec, _ := sharedTestEnv()
	gw.limiter.store = rec
	off := gw.failoverHealth
	ref := newRequestHealthTracker()
	now := time.Unix(1_800_000_000, 0)
	off.nowFn = func() time.Time { return now }
	ref.nowFn = off.nowFn
	steps := []struct {
		ok      bool
		advance time.Duration
	}{{false, 0}, {false, 0}, {false, 0}, {false, time.Second}, {false, 40 * time.Second}, {false, 0}, {true, 0}, {false, 0}}
	for i, s := range steps {
		now = now.Add(s.advance)
		off.record("alpha", s.ok)
		ref.record("alpha", s.ok)
		if got, want := off.healthy("alpha"), ref.healthy("alpha"); got != want {
			t.Fatalf("step %d: healthy = %v, want %v", i, got, want)
		}
	}
	if len(rec.reads) != 0 || len(rec.writes) != 0 {
		t.Fatalf("store touched with sharedState off: %d reads, %d writes", len(rec.reads), len(rec.writes))
	}
}

func TestSharedDiscoveryBreaker(t *testing.T) {
	a, b, _, clk, _ := sharedGatewayPair(t, nil)
	boom := errors.New("discovery down")
	now := time.Now()
	for i := 0; i < defaultBreakerFailureThreshold; i++ {
		a.registry.finishRefresh(a.registry.states["alpha"], now, nil, boom)
	}
	if a.registry.discoveryHealthy("alpha") {
		t.Fatal("A healthy after threshold failures, local breaker must open")
	}
	if !b.registry.discoveryHealthy("alpha") {
		t.Fatal("B unhealthy before any refresh, discoveryHealthy must not read the store")
	}
	known := b.registry.states["alpha"].knownIDs()
	a.sharedState.refresh()
	b.sharedState.refresh()
	if b.registry.discoveryHealthy("alpha") {
		t.Fatal("B healthy after A tripped the discovery breaker and one refresh")
	}
	if !b.registry.discoveryHealthy("beta") {
		t.Fatal("B beta unhealthy, a trip on alpha must not leak")
	}
	if got := b.registry.states["alpha"].knownIDs(); !reflect.DeepEqual(got, known) {
		t.Fatalf("B model set changed by a shared trip: %v, want %v", got, known)
	}

	// A discovery success on B closes the fleet breaker.
	b.registry.finishRefresh(b.registry.states["alpha"], now, []string{"a1"}, nil)
	b.sharedState.refresh()
	if !b.registry.discoveryHealthy("alpha") {
		t.Fatal("B unhealthy after its own successful discovery")
	}

	// The open window ends on its own.
	for i := 0; i < defaultBreakerFailureThreshold; i++ {
		a.registry.finishRefresh(a.registry.states["beta"], now, nil, boom)
	}
	a.sharedState.refresh()
	b.sharedState.refresh()
	if b.registry.discoveryHealthy("beta") {
		t.Fatal("B beta healthy right after the trip")
	}
	clk.advance(defaultBreakerOpenDuration + time.Second)
	if !b.registry.discoveryHealthy("beta") {
		t.Fatal("B beta unhealthy after the open window elapsed")
	}
}

func TestSharedStateOffIdenticalDiscoveryBreaker(t *testing.T) {
	gw, _ := sharedOffGateway(t)
	rec, _ := sharedTestEnv()
	gw.limiter.store = rec
	st := gw.registry.states["alpha"]
	ref := newHealthTestState(st.interval, defaultBreakerFailureThreshold, defaultBreakerOpenDuration, defaultBreakerMaxOpenDuration)
	boom := errors.New("boom")
	now := time.Now()
	steps := []error{boom, boom, boom, boom, nil, boom}
	for i, err := range steps {
		ids := []string(nil)
		if err == nil {
			ids = []string{"a1"}
		}
		st.finishRefresh(now, ids, err)
		ref.finishRefresh(now, ids, err)
		if st.discoveryHealthy() != ref.discoveryHealthy() || st.health != ref.health || st.consecutiveFailures != ref.consecutiveFailures || st.backoff != ref.backoff {
			t.Fatalf("step %d: diverged from the local-only state machine", i)
		}
	}
	if len(rec.reads) != 0 || len(rec.writes) != 0 {
		t.Fatalf("store touched with sharedState off: %d reads, %d writes", len(rec.reads), len(rec.writes))
	}
}

// One failed round on every instance must not trip the fleet breaker: only an instance whose own consecutive
// failures reach the threshold trips it (formal SharedState local_gate_no_trip_before_t, local_gate_trips_at_t).
func TestSharedDiscoveryBreakerCountsPerInstance(t *testing.T) {
	a, b, _, _, _ := sharedGatewayPair(t, nil)
	boom := errors.New("discovery down")
	now := time.Now()
	for i := 0; i < defaultBreakerFailureThreshold-1; i++ {
		a.registry.finishRefresh(a.registry.states["alpha"], now, nil, boom)
		b.registry.finishRefresh(b.registry.states["alpha"], now, nil, boom)
	}
	a.sharedState.refresh()
	b.sharedState.refresh()
	a.sharedState.refresh()
	b.sharedState.refresh()
	if !a.registry.discoveryHealthy("alpha") || !b.registry.discoveryHealthy("alpha") {
		t.Fatalf("fleet breaker open after %d failures per instance, below the threshold of %d on each", defaultBreakerFailureThreshold-1, defaultBreakerFailureThreshold)
	}
	a.registry.finishRefresh(a.registry.states["alpha"], now, nil, boom)
	a.sharedState.refresh()
	b.sharedState.refresh()
	if b.registry.discoveryHealthy("alpha") {
		t.Fatal("B healthy after A reached the threshold on its own")
	}
}

func TestSharedDiscoveryHalfOpenFailureRetripsFleet(t *testing.T) {
	a, b, store, clk, _ := sharedGatewayPair(t, nil)
	boom := errors.New("discovery down")
	st := a.registry.states["alpha"]
	for i := 0; i < defaultBreakerFailureThreshold; i++ {
		a.registry.finishRefresh(st, clk.now(), nil, boom)
	}
	a.sharedState.refresh()
	opens := store.writesTo(":opens")
	if opens != 1 {
		t.Fatalf("opens increments after the first trip = %d, want 1", opens)
	}
	clk.advance(st.breakerOpenMax + time.Second)
	b.sharedState.refresh()
	if !b.registry.discoveryHealthy("alpha") {
		t.Fatal("B unhealthy after the fleet open window elapsed")
	}
	st.mu.Lock()
	st.health = breakerHalfOpen
	st.mu.Unlock()
	a.registry.finishRefresh(st, clk.now(), nil, boom)
	a.sharedState.refresh()
	if got := store.writesTo(":opens"); got != opens+1 {
		t.Fatalf("opens increments after a failed half-open probe = %d, want %d", got, opens+1)
	}
	b.sharedState.refresh()
	if b.registry.discoveryHealthy("alpha") {
		t.Fatal("B healthy after A's half-open probe failed, want the fleet breaker open again")
	}
}

func TestSharedDiscoverySuccessAfterUnsharedFailuresWritesNothing(t *testing.T) {
	a, _, store, clk, _ := sharedGatewayPair(t, nil)
	st := a.registry.states["alpha"]
	for i := 0; i < defaultBreakerFailureThreshold-1; i++ {
		a.registry.finishRefresh(st, clk.now(), nil, errors.New("discovery down"))
	}
	a.sharedState.refresh()
	before := len(store.writes)
	a.registry.finishRefresh(st, clk.now(), []string{"m"}, nil)
	a.sharedState.refresh()
	if got := len(store.writes); got != before {
		t.Fatalf("store writes after a success that followed only unshared failures = %d, want %d", got-before, 0)
	}
}

func sharedDecisionCfg(c *Config) {
	pc := c.Providers["alpha"]
	pc.PathBaseURLs = map[string]string{"/v1/decide": pc.BaseURL}
	rc := c.SmartRouters[routerName]
	rc.Classifier = smartClassifierV2
	rc.Decision = &SmartRouterDecisionConfig{Provider: "alpha"}
	other := *rc
	c.SmartRouters["other"] = &other
}

func decisionOf(g *Gateway, router string) *smartDecider {
	return g.registry.routers[router].decision.dec
}

func TestSharedDecisionBreaker(t *testing.T) {
	a, b, _, clk, _ := sharedGatewayPair(t, sharedDecisionCfg)
	for i := 0; i < decisionBreakerFails; i++ {
		decisionOf(a, routerName).record(false)
	}
	if decisionOf(b, routerName).breakerOpen() {
		t.Fatal("B open before any refresh, breakerOpen must not read the store")
	}
	a.sharedState.refresh()
	b.sharedState.refresh()
	if !decisionOf(b, routerName).breakerOpen() {
		t.Fatal("B closed after A tripped the decision breaker and one refresh")
	}
	if !decisionOf(b, "other").breakerOpen() {
		t.Fatal("a second router on the same decision provider did not share the breaker")
	}

	decisionOf(b, routerName).record(true)
	b.sharedState.refresh()
	if decisionOf(b, routerName).breakerOpen() || decisionOf(b, "other").breakerOpen() {
		t.Fatal("B still open after a successful decision call")
	}

	for i := 0; i < decisionBreakerFails; i++ {
		decisionOf(a, routerName).record(false)
	}
	a.sharedState.refresh()
	b.sharedState.refresh()
	clk.advance(decisionBreakerOpen + time.Second)
	if decisionOf(b, routerName).breakerOpen() {
		t.Fatal("B open after the open window elapsed")
	}
}

func TestSharedStateOffIdenticalDecisionBreaker(t *testing.T) {
	gw, _ := sharedOffGateway(t)
	rec, _ := sharedTestEnv()
	gw.limiter.store = rec
	now := time.Unix(1_800_000_000, 0)
	nowFn := func() time.Time { return now }
	got, want := newSmartDecider(nowFn), newSmartDecider(nowFn)
	steps := []struct {
		ok      bool
		advance time.Duration
	}{{false, 0}, {false, 0}, {false, 0}, {true, 0}, {false, 0}, {false, 31 * time.Second}, {false, 0}, {false, 0}}
	for i, s := range steps {
		now = now.Add(s.advance)
		got.record(s.ok)
		want.record(s.ok)
		if got.breakerOpen() != want.breakerOpen() {
			t.Fatalf("step %d: breakerOpen = %v, want %v", i, got.breakerOpen(), want.breakerOpen())
		}
	}
	if len(rec.reads) != 0 || len(rec.writes) != 0 {
		t.Fatalf("store touched with sharedState off: %d reads, %d writes", len(rec.reads), len(rec.writes))
	}
}

func TestSharedBreakerSuccessResetsBackoff(t *testing.T) {
	store, clk := sharedTestEnv()
	l := sharedTestLoop(store, clk)
	b := testBreaker(l)
	openKey := sharedBreakerKey("req", "p", "open")
	openFor := func() time.Duration {
		got, _ := store.getMulti([]string{openKey})
		return time.UnixMilli(got[0]).Sub(clk.now())
	}
	trip := func() {
		for i := 0; i < 3; i++ {
			b.recordFailure("p")
		}
		l.refresh()
		l.refresh()
	}
	trip()
	if got := openFor(); got != testBrkOpenBase {
		t.Fatalf("first trip open for %v, want %v", got, testBrkOpenBase)
	}
	clk.advance(testBrkOpenBase + time.Second)
	b.recordSuccess("p")
	l.refresh()
	trip()
	if got := openFor(); got != testBrkOpenBase {
		t.Fatalf("trip after a success open for %v, want %v (backoff must reset)", got, testBrkOpenBase)
	}
}

// fussyStore applies a write and still fails it, short-changes the reply, or fails writes to one key suffix.
type fussyStore struct {
	counterStore
	incrErr       error
	failSuffix    string
	applyThenFail int
	mu            sync.Mutex
	incrApply     bool
	shortReply    bool
}

func (f *fussyStore) incrAndGetMulti(e []counterIncr, reads []string) ([]int64, []int64, error) {
	f.mu.Lock()
	apply, short, suffix := f.applyThenFail > 0, f.shortReply, f.failSuffix
	if apply {
		f.applyThenFail--
	}
	f.mu.Unlock()
	if suffix != "" && strings.HasSuffix(e[0].key, suffix) {
		return nil, nil, errors.New("opens write failed")
	}
	post, got, err := f.counterStore.incrAndGetMulti(e, reads)
	if err != nil {
		return nil, nil, err
	}
	if apply {
		return nil, nil, errors.New("reply lost")
	}
	if short {
		return post[:len(post)-1], got, nil
	}
	return post, got, nil
}

func fussyEnv() (*fussyStore, *sharedClock, *sharedStateLoop, *sharedBreaker) {
	clk := &sharedClock{t: time.Unix(1_800_000_000, 0)}
	mem := newMemoryStore()
	mem.nowFn = clk.now
	st := &fussyStore{counterStore: mem}
	l := sharedTestLoop(st, clk)
	return st, clk, l, testBreaker(l)
}

func openUntilOf(t *testing.T, st counterStore, id string) int64 {
	t.Helper()
	got, err := st.getMulti([]string{sharedBreakerKey("req", id, "open")})
	if err != nil {
		t.Fatal(err)
	}
	return got[0]
}

func TestSharedBreakerTripsAfterAppliedButFailedIncr(t *testing.T) {
	st, _, l, b := fussyEnv()
	b.recordFailure("p")
	b.recordFailure("p")
	l.refresh()
	b.recordFailure("p")
	st.mu.Lock()
	st.applyThenFail = 1
	st.mu.Unlock()
	l.refresh() // INCR applied (count 3), reply lost: delta retained
	if openUntilOf(t, st, "p") != 0 {
		t.Fatal("tripped before any flush saw the reply")
	}
	l.refresh() // resend: count 4, post-delta is already past the threshold
	if openUntilOf(t, st, "p") == 0 {
		t.Fatal("fleet never tripped after an applied-but-failed incr")
	}
}

func TestSharedBreakerRetriesTripAfterOpensIncrFailure(t *testing.T) {
	st, _, l, b := fussyEnv()
	st.mu.Lock()
	st.failSuffix = ":opens"
	st.mu.Unlock()
	for i := 0; i < 3; i++ {
		b.recordFailure("p")
	}
	l.refresh()
	if openUntilOf(t, st, "p") != 0 {
		t.Fatal("tripped although the opens incr failed")
	}
	st.mu.Lock()
	st.failSuffix = ""
	st.mu.Unlock()
	b.recordFailure("p")
	l.refresh()
	if openUntilOf(t, st, "p") == 0 {
		t.Fatal("fleet never tripped after the opens incr failed once")
	}
}

func TestSharedBreakerNoRetripWhileOpen(t *testing.T) {
	st, _, l, b := fussyEnv()
	for i := 0; i < 3; i++ {
		b.recordFailure("p")
	}
	l.refresh()
	l.refresh() // the loop now sees the open mark
	for i := 0; i < 5; i++ {
		b.recordFailure("p")
		l.refresh()
	}
	got, _ := st.getMulti([]string{sharedBreakerKey("req", "p", "opens")})
	if got[0] != 1 {
		t.Errorf("opens = %d after failures during the open window, want 1", got[0])
	}
}

func TestSharedBreakerShortReplyKeepsDeltas(t *testing.T) {
	st, _, l, b := fussyEnv()
	st.mu.Lock()
	st.shortReply = true
	st.mu.Unlock()
	b.recordFailure("p")
	err := b.flush(l, l.nowFn())
	if err == nil {
		t.Fatal("flush with a short reply returned nil, want an error")
	}
	if !b.pending() {
		t.Fatal("deltas dropped after a short reply")
	}
}

func (f *fussyStore) incrMulti(e []counterIncr) ([]int64, error) {
	f.mu.Lock()
	err, apply := f.incrErr, f.incrApply
	f.mu.Unlock()
	if err == nil {
		return f.counterStore.incrMulti(e)
	}
	if apply {
		_, _ = f.counterStore.incrMulti(e)
	}
	return nil, err
}

func (f *fussyStore) failIncr(err error, applied bool) {
	f.mu.Lock()
	f.incrErr, f.incrApply = err, applied
	f.mu.Unlock()
}

func startedTotal(t *testing.T, st counterStore, clk *sharedClock, epochs int) int64 {
	t.Helper()
	in := newSharedInflight(nil, []string{"p"}, time.Minute)
	var keys []string
	for i := 0; i < epochs; i++ {
		keys = append(keys, in.epochKey("p", in.epochOf(clk.now())-int64(i), "s"))
	}
	got, err := st.getMulti(keys)
	if err != nil {
		t.Fatal(err)
	}
	var sum int64
	for _, v := range got {
		sum += v
	}
	return sum
}

func TestSharedInflightAmbiguousFailureResendsOnce(t *testing.T) {
	st, clk, _, _ := fussyEnv()
	l := sharedTestLoop(st, clk)
	in := newSharedInflight(l, []string{"p"}, time.Minute)
	for i := 0; i < 3; i++ {
		in.begin("p")
	}
	st.failIncr(errors.New("reply lost"), true)
	l.refresh() // applied, reply lost
	l.refresh() // resent once, applied again, reply lost: dropped now
	st.failIncr(nil, false)
	l.refresh()
	l.refresh()
	if in.pending() {
		t.Error("deltas still queued after two ambiguous failures")
	}
	if got := startedTotal(t, st, clk, in.epochs); got > 6 {
		t.Errorf("started total = %d for 3 begins, want at most 2x one batch (6)", got)
	}
}

func TestSharedInflightNotWrittenFailureKeepsExactTotal(t *testing.T) {
	st, clk, _, _ := fussyEnv()
	l := sharedTestLoop(st, clk)
	in := newSharedInflight(l, []string{"p"}, time.Minute)
	st.failIncr(&notAppliedError{err: errors.New("dial refused")}, false)
	for i := 0; i < 4; i++ {
		in.begin("p")
		l.refresh()
	}
	if !in.pending() {
		t.Fatal("deltas dropped after failures that never wrote")
	}
	st.failIncr(nil, false)
	l.refresh()
	if got := startedTotal(t, st, clk, in.epochs); got != 4 {
		t.Errorf("started total = %d, want exactly 4", got)
	}
	if in.pending() {
		t.Error("deltas queued after the successful flush")
	}
}

func TestSharedInflightNewDeltasSurviveAfterAmbiguousDrop(t *testing.T) {
	st, clk, _, _ := fussyEnv()
	l := sharedTestLoop(st, clk)
	in := newSharedInflight(l, []string{"p"}, time.Minute)
	in.begin("p")
	st.failIncr(errors.New("reply lost"), false)
	l.refresh()
	in.begin("p") // new delta lands on the once-sent batch
	l.refresh()   // batch of 1 dropped, new delta kept
	st.failIncr(nil, false)
	l.refresh()
	if got := startedTotal(t, st, clk, in.epochs); got != 1 {
		t.Errorf("started total = %d, want 1 (the dropped batch is gone, the new delta lands once)", got)
	}
}

func waitLoop(t *testing.T, l *sharedStateLoop, running bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		l.mu.Lock()
		got := l.running
		l.mu.Unlock()
		if got == running {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("loop running never became %v", running)
}

func TestSharedInflightEndRestartsIdleStoppedLoop(t *testing.T) {
	store, clk := sharedTestEnv()
	l := newSharedStateLoop(store, nil, nil)
	l.nowFn = clk.now
	l.every = 5 * time.Millisecond
	in := newSharedInflight(l, []string{"p"}, 30*time.Minute)
	end := in.begin("p")
	waitLoop(t, l, true)
	clk.advance(sharedStateIdleStop + time.Second)
	waitLoop(t, l, false)
	end()
	waitLoop(t, l, true)
	deadline := time.Now().Add(2 * time.Second)
	for store.writesTo(":f") == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if store.writesTo(":f") != 1 {
		t.Error("finish delta stranded after the loop idle-stopped")
	}
	l.close()
}

func TestSharedBreakerDropsDeltasPastFailWindow(t *testing.T) {
	store, clk := sharedTestEnv()
	l := sharedTestLoop(store, clk)
	b := testBreaker(l)
	store.setFailIncr(errors.New("redis down"))
	b.recordFailure("p")
	l.refresh()
	if !b.pending() {
		t.Fatal("delta dropped inside the fail window")
	}
	clk.advance(testBrkWindow + time.Second)
	if b.pending() {
		t.Error("failure delta older than the fail window still pending")
	}
}

func TestSharedStateIdleStopsDuringOutageAfterFailWindow(t *testing.T) {
	store, clk := sharedTestEnv()
	l := newSharedStateLoop(store, nil, nil)
	l.nowFn = clk.now
	l.every = 5 * time.Millisecond
	b := testBreaker(l)
	store.setFailIncr(errors.New("redis down"))
	b.recordFailure("p")
	waitLoop(t, l, true)
	clk.advance(sharedStateIdleStop + time.Second)
	waitLoop(t, l, false)
	l.close()
}

func TestSharedStateErrorLogsAreRateLimited(t *testing.T) {
	store, clk := sharedTestEnv()
	var mu sync.Mutex
	var lines []string
	l := newSharedStateLoop(store, nil, func(f string, a ...any) {
		mu.Lock()
		lines = append(lines, f)
		mu.Unlock()
	})
	l.nowFn = clk.now
	l.closed = true
	l.lossy = func(f func()) { f() }
	b := testBreaker(l)
	store.setFail(errors.New("redis down"))
	store.setFailIncr(errors.New("redis down"))
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(lines)
	}
	for i := 0; i < 50; i++ {
		b.recordFailure("p")
		l.refresh()
		l.write([]counterIncr{{key: "k", delta: 1, ttl: time.Minute}})
	}
	if got := count(); got != 1 {
		t.Fatalf("%d error lines inside one interval, want 1", got)
	}
	clk.advance(sharedStateErrorLogEvery + time.Second)
	b.recordFailure("p")
	l.refresh()
	if got := count(); got != 2 {
		t.Errorf("%d error lines after the interval, want 2", got)
	}
}

// batchStore records each incrMulti call as one batch of keys.
type batchStore struct {
	counterStore
	batches [][]string
	mu      sync.Mutex
}

func (s *batchStore) incrMulti(e []counterIncr) ([]int64, error) {
	keys := make([]string, len(e))
	for i, x := range e {
		keys[i] = x.key
	}
	s.mu.Lock()
	s.batches = append(s.batches, keys)
	s.mu.Unlock()
	return s.counterStore.incrMulti(e)
}

func TestSharedCalibratorCountersRideTheAccountBatch(t *testing.T) {
	body := `{"id":"x","object":"chat.completion","model":"a1","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":2}}`
	a := newRouterBackend(200, body)
	b := newRouterBackend(200, successRespBody)
	c := newRouterBackend(200, successRespBody)
	defer closeBackends(a, b, c)
	cfg := routerTestConfig(a, b, c, threeTiers())
	h, gw := buildRouterGateway(t, cfg)
	rec, clk := sharedTestEnv()
	bs := &batchStore{counterStore: rec}
	gw.sharedState = sharedTestLoop(bs, clk)
	gw.wireSharedState(cfg)
	shareLimiterStore(gw, bs)

	if r := routerChat(t, h, routerName, strings.Repeat("plain words ", 400), nil); r.Code != 200 {
		t.Fatalf("status = %d", r.Code)
	}
	var calBatches, mixed int
	bs.mu.Lock()
	defer bs.mu.Unlock()
	for _, keys := range bs.batches {
		cal, other := false, false
		for _, k := range keys {
			if strings.Contains(k, ":"+calibKind+":") {
				cal = true
			} else {
				other = true
			}
		}
		if cal {
			calBatches++
			if other {
				mixed++
			}
		}
	}
	if calBatches != 1 || mixed != 1 {
		t.Errorf("calibrator counters in %d batches (%d shared with usage counters), want 1 batch shared with them", calBatches, mixed)
	}
}

func TestFleetLatencyEntriesOnlyWithStore(t *testing.T) {
	a, _, store, _, _ := sharedGatewayPair(t, nil)
	a.limiter.statsLatency = true
	lat := latencySample{duration: 300 * time.Millisecond, ttfb: 100 * time.Millisecond, hasTTFB: true}
	sumKey := func() string {
		return windowKeyForBucket(kindProvider, "alpha", metricLatDurSum, windowDay, bucketsFor(a.limiter.now()).day)
	}
	read := func(s counterStore) int64 {
		got, _ := s.getMulti([]string{sumKey()})
		return got[0]
	}
	a.limiter.accountWith(nil, usage{}, 0, accountExtras{provider: "alpha", lat: lat, hasLat: true})
	if got := read(a.limiter.fallback); got != 0 {
		t.Errorf("fleet latency sum in the in-memory fallback = %d, want 0 without a store", got)
	}
	shareLimiterStore(a, store)
	a.limiter.accountWith(nil, usage{}, 0, accountExtras{provider: "alpha", lat: lat, hasLat: true})
	if got := read(store); got != 300 {
		t.Errorf("fleet latency sum in the store = %d, want 300", got)
	}
}

func TestProviderHealthyHelpNamesSharedState(t *testing.T) {
	for _, want := range []string{"redis.sharedState", "max()", "per replica", "min()"} {
		if !strings.Contains(aggregationNoteProviderHealthy, want) {
			t.Errorf("provider_healthy HELP note lacks %q: %s", want, aggregationNoteProviderHealthy)
		}
	}
	if strings.Contains(aggregationNoteProviderHealthy, "never shared via Redis") {
		t.Error("provider_healthy HELP note still says the breaker is never shared via Redis")
	}
}

// gatedClear holds the first clear until released, and records what the primitive holds.
type gatedClear struct {
	entered chan struct{}
	release chan struct{}
	filled  chan struct{}
	mu      sync.Mutex
	held    bool
	gated   bool
}

func (g *gatedClear) keys(time.Time) []string { return []string{"llmgw:test:gated"} }

func (g *gatedClear) apply(vals []int64) {
	g.mu.Lock()
	first := vals == nil && !g.gated
	if first {
		g.gated = true
	}
	g.mu.Unlock()
	if first {
		close(g.entered)
		<-g.release
	}
	g.mu.Lock()
	g.held = vals != nil
	g.mu.Unlock()
	if vals != nil {
		select {
		case g.filled <- struct{}{}:
		default:
		}
	}
}

func TestSharedStateIdleClearDoesNotWipeNewRun(t *testing.T) {
	l := newSharedStateLoop(newMemoryStore(), func(f func()) { f() }, nil)
	var skew atomic.Int64
	l.nowFn = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	l.every = time.Millisecond
	g := &gatedClear{entered: make(chan struct{}), release: make(chan struct{}), filled: make(chan struct{}, 1)}
	l.register(g)
	defer l.close()

	l.touch()
	<-g.filled
	skew.Store(int64(2 * sharedStateIdleStop))
	<-g.entered
	// Only the new run's first refresh may refill the values, so a later tick cannot hide a wipe.
	l.every = time.Hour
	select {
	case <-g.filled:
	default:
	}
	l.touch()

	// The new run must not publish while the old clear is still in progress.
	select {
	case <-g.filled:
		close(g.release)
		t.Fatal("the new run published before the old run finished clearing")
	case <-time.After(100 * time.Millisecond):
	}
	close(g.release)
	select {
	case <-g.filled:
	case <-time.After(5 * time.Second):
		t.Fatal("the new run never published")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.held {
		t.Fatal("the new run's values were wiped")
	}
}

// A replica reads the fleet trip of a model after its own first failure of it, and only that model's.
func TestSharedRequestBreakerPerModel(t *testing.T) {
	a, b, _, _, _ := sharedGatewayPair(t, nil)
	for i := 0; i < requestBreakerFailureThreshold; i++ {
		a.failoverHealth.recordOutcome("alpha", "a1", &providerHTTPError{status: http.StatusBadGateway})
	}
	a.sharedState.refresh()
	b.failoverHealth.recordOutcome("alpha", "a1", &providerHTTPError{status: http.StatusBadGateway})
	b.sharedState.refresh()
	if b.failoverHealth.candidateHealthy("alpha", "a1") {
		t.Fatal("B healthy after the fleet trip of alpha/a1")
	}
	if !b.failoverHealth.candidateHealthy("alpha", "a2") || !b.failoverHealth.healthy("alpha") {
		t.Fatal("a model trip must not reach another model or the provider")
	}
	assert.Equal(t, []string{"alpha/a1"}, b.failoverHealth.openModelBreakers())
	b.failoverHealth.recordOutcome("alpha", "a1", nil)
	b.sharedState.refresh()
	if !b.failoverHealth.candidateHealthy("alpha", "a1") {
		t.Fatal("B still unhealthy after its own success")
	}
}

// New ids join the refreshed keys up to the limit, also while another goroutine refreshes.
func TestSharedBreakerNewIDsBounded(t *testing.T) {
	_, _, l, _ := fussyEnv()
	b := newSharedBreaker(l, sharedKindRequest, []string{"p"}, 3, testBrkOpenBase, testBrkOpenMax, testBrkWindow)
	b.allowNewIDs(2)
	var wg sync.WaitGroup
	for _, id := range []string{"p/a", "p/b", "p/c"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				b.recordFailure(id)
				b.sharedOpen(id)
				l.refresh()
			}
		}(id)
	}
	wg.Wait()
	assert.Len(t, b.keys(time.Unix(0, 0)), 3*sharedBreakerKeysPerID)
}

// Only a failure takes a slot, and an idle id gives it back.
func TestSharedBreakerSlots(t *testing.T) {
	_, clk, l, _ := fussyEnv()
	b := newSharedBreaker(l, sharedKindRequest, []string{"p"}, 3, testBrkOpenBase, testBrkOpenMax, testBrkWindow)
	b.allowNewIDs(1)
	base := len(b.keys(time.Time{}))
	b.sharedOpen("p/a")
	b.halfOpen("p/a")
	b.recordSuccess("p/a")
	assert.Len(t, b.keys(time.Time{}), base, "reads and successes must take no slot")

	b.recordFailure("p/a")
	l.refresh()
	b.recordFailure("p/b")
	assert.Len(t, b.keys(time.Time{}), base+sharedBreakerKeysPerID, "a recent failure keeps its slot")

	clk.advance(testBrkWindow + time.Second)
	l.refresh()
	assert.Len(t, b.keys(time.Time{}), base)
	b.recordFailure("p/b")
	assert.Len(t, b.keys(time.Time{}), base+sharedBreakerKeysPerID)
}
