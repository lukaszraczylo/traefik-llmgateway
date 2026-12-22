package traefikllmgateway

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func failOpenScopes(rpm int64) []limitScope {
	return []limitScope{{kind: "user", id: "alice", limits: &LimitsConfig{RequestsPerMinute: rpm}}}
}

func assertStoreCounters(t *testing.T, l *limiter, failOpen, get, incr, incrGet int64) {
	t.Helper()
	got := l.storeFailureCounts()
	want := storeFailureCounts{failOpen: failOpen, get: get, incr: incr, incrGet: incrGet}
	if got != want {
		t.Errorf("counts = %+v, want %+v", got, want)
	}
}

func TestLimiter_FailOpenCountsAdmissionsNotBatches(t *testing.T) {
	t.Parallel()
	l := newLimiter(alwaysErrStore{}, true)
	for i := 0; i < 2; i++ {
		if v := l.checkAndCount(failOpenScopes(10)); v != nil {
			t.Fatalf("refused: %v", v.message)
		}
	}
	l.storeIncrMulti([]counterIncr{{key: "k", delta: 1, ttl: minWindowTTL}})
	// The first failure latches the store, so only it is a store error.
	assertStoreCounters(t, l, 2, 0, 0, 1)
}

func TestLimiter_FailOpenSkipsRefusedRequests(t *testing.T) {
	t.Parallel()
	l := newLimiter(alwaysErrStore{}, true)
	l.checkAndCount(failOpenScopes(1))
	if v := l.checkAndCount(failOpenScopes(1)); v == nil {
		t.Fatal("second request was admitted")
	}
	assertStoreCounters(t, l, 1, 0, 0, 1)
}

func TestLimiter_FailClosedCountsNoFailOpen(t *testing.T) {
	t.Parallel()
	l := newLimiter(alwaysErrStore{}, false)
	l.checkAndCount(failOpenScopes(10))
	assertStoreCounters(t, l, 0, 0, 0, 1)
}

func TestLimiter_HealthyAndAbsentStoreCountNothing(t *testing.T) {
	t.Parallel()
	for _, store := range []counterStore{nil, newMemoryStore()} {
		l := newLimiter(store, true)
		l.checkAndCount(failOpenScopes(10))
		assertStoreCounters(t, l, 0, 0, 0, 0)
	}
}

func TestLimiter_StoreErrorsByOperation(t *testing.T) {
	t.Parallel()
	get := newLimiter(alwaysErrStore{}, true)
	get.storeGetMulti([]string{"k"})
	assertStoreCounters(t, get, 0, 1, 0, 0)

	incr := newLimiter(alwaysErrStore{}, true)
	incr.storeIncrMulti([]counterIncr{{key: "k", delta: 1, ttl: minWindowTTL}})
	assertStoreCounters(t, incr, 0, 0, 1, 0)
}

func TestMetrics_LimitStoreFailureCounters(t *testing.T) {
	t.Parallel()
	h, gw := newMetricsGatewayHandle(t, newMetricsTestConfig())
	gw.limiter.store = alwaysErrStore{}
	gw.limiter.checkAndCount(failOpenScopes(10))

	samples := scrapeSamples(t, h)
	assertSample(t, samples, "llmgateway_limit_fail_open_total", nil, "1")
	assertSample(t, samples, "llmgateway_limit_store_errors_total", map[string]string{"op": "incr_get"}, "1")
}

func TestMetrics_LimitStoreFailureCountersAbsentWithoutStore(t *testing.T) {
	t.Parallel()
	h, _ := newMetricsGatewayHandle(t, newMetricsTestConfig())
	for _, s := range scrapeSamples(t, h) {
		if s.name == "llmgateway_limit_fail_open_total" || s.name == "llmgateway_limit_store_errors_total" {
			t.Errorf("%s present with no store", s.name)
		}
	}
}

// gatedStore answers at once, or holds every write until release is closed.
type gatedStore struct {
	release chan struct{}
	err     error
	*memoryStore
	calls atomic.Int64
	held  atomic.Bool
}

func newGatedStore() *gatedStore {
	return &gatedStore{memoryStore: newMemoryStore(), release: make(chan struct{})}
}

func (s *gatedStore) wait() error {
	s.calls.Add(1)
	if s.held.Load() {
		<-s.release
	}
	return s.err
}

func (s *gatedStore) incrMulti(entries []counterIncr) ([]int64, error) {
	if err := s.wait(); err != nil {
		return nil, err
	}
	return s.memoryStore.incrMulti(entries)
}

func (s *gatedStore) incrAndGetMulti(entries []counterIncr, reads []string) ([]int64, []int64, error) {
	if err := s.wait(); err != nil {
		return nil, nil, err
	}
	return s.memoryStore.incrAndGetMulti(entries, reads)
}

// slowStore sleeps on every write: the sleep is a lower bound, so load cannot make an answer fast.
type slowStore struct {
	*memoryStore
	delay atomic.Int64
}

func (s *slowStore) incrMulti(entries []counterIncr) ([]int64, error) {
	time.Sleep(time.Duration(s.delay.Load()))
	return s.memoryStore.incrMulti(entries)
}

func (s *slowStore) incrAndGetMulti(entries []counterIncr, reads []string) ([]int64, []int64, error) {
	time.Sleep(time.Duration(s.delay.Load()))
	return s.memoryStore.incrAndGetMulti(entries, reads)
}

var slowTestEntry = []counterIncr{{key: "k", delta: 1, ttl: time.Hour}}

func newSlowLimiter(store counterStore, failOpen bool, after time.Duration) *limiter {
	l := newLimiter(store, failOpen)
	l.slowAfter = after
	return l
}

func TestLimiter_SlowStore(t *testing.T) {
	t.Parallel()

	t.Run("fail open stops waiting and the store keeps the count", func(t *testing.T) {
		t.Parallel()
		s := newGatedStore()
		s.held.Store(true)
		l := newSlowLimiter(s, true, 20*time.Millisecond)

		if v, ok := l.storeIncrMulti(slowTestEntry); !ok || v[0] != 1 {
			t.Fatalf("got %v %v, want the fallback answer", v, ok)
		}
		if l.storeLatched() {
			t.Fatal("one slow answer opened the latch")
		}
		close(s.release)
		waitFor(t, func() bool { v, _ := s.get("k"); return v == 1 })
	})

	t.Run("repeated slow answers open the latch", func(t *testing.T) {
		t.Parallel()
		s := newGatedStore()
		s.held.Store(true)
		defer close(s.release)
		l := newSlowLimiter(s, true, 20*time.Millisecond)

		for i := 0; i < storeSlowStreak; i++ {
			l.storeIncrMulti(slowTestEntry)
		}
		if !l.storeLatched() {
			t.Fatal("latch is closed")
		}
		l.storeIncrMulti(slowTestEntry)
		if got := s.calls.Load(); got != storeSlowStreak {
			t.Fatalf("%d store calls, want %d", got, storeSlowStreak)
		}
	})

	t.Run("one probe at a time after the latch", func(t *testing.T) {
		t.Parallel()
		s := newGatedStore()
		s.held.Store(true)
		l := newSlowLimiter(s, true, 20*time.Millisecond)
		now := time.Unix(1_800_000_000, 0)
		l.nowFn = func() time.Time { return now }
		for i := 0; i < storeSlowStreak; i++ {
			l.storeIncrMulti(slowTestEntry)
		}
		now = now.Add(storeDownLatchFor)
		l.storeIncrMulti(slowTestEntry)
		// The probe is still held. A second latch expiry must not add a call.
		now = now.Add(storeDownLatchFor)
		l.storeIncrMulti(slowTestEntry)
		waitFor(t, func() bool { return s.calls.Load() == storeSlowStreak+1 })
		close(s.release)
	})

	t.Run("one stall under load counts once", func(t *testing.T) {
		t.Parallel()
		l := newSlowLimiter(newGatedStore(), true, time.Second)
		started := time.Now()
		for i := 0; i < 10; i++ {
			l.judgeStoreAnswer(started, true)
		}
		if l.storeLatched() {
			t.Fatal("one stall opened the latch")
		}
	})

	t.Run("a fast answer ends the streak", func(t *testing.T) {
		t.Parallel()
		l := newSlowLimiter(newGatedStore(), true, time.Second)
		for i := 0; i < 2*storeSlowStreak; i++ {
			l.judgeStoreAnswer(time.Now().Add(time.Millisecond), i%2 == 0)
		}
		if l.slowStreak != 0 || l.storeLatched() {
			t.Fatalf("streak %d, latched %v", l.slowStreak, l.storeLatched())
		}
	})

	t.Run("fail closed admits every slow answer and keeps the latch shut", func(t *testing.T) {
		t.Parallel()
		s := &slowStore{memoryStore: newMemoryStore()}
		s.delay.Store(int64(5 * time.Millisecond))
		l := newSlowLimiter(s, false, time.Millisecond)
		scopes := []limitScope{{kind: "user", id: "u", limits: &LimitsConfig{RequestsPerDay: 100}}}

		admitted := 0
		for i := 0; i < 8; i++ {
			if l.checkAndCount(scopes) == nil {
				admitted++
			}
			time.Sleep(time.Millisecond)
		}
		if admitted != 8 || l.storeLatched() {
			t.Fatalf("admitted %d of 8, latched %v", admitted, l.storeLatched())
		}
	})

	t.Run("fail closed still latches on an error", func(t *testing.T) {
		t.Parallel()
		s := newGatedStore()
		s.err = errors.New("boom")
		l := newSlowLimiter(s, false, time.Minute)
		if _, ok := l.storeIncrMulti(slowTestEntry); ok || !l.storeLatched() {
			t.Fatalf("ok %v, latched %v", ok, l.storeLatched())
		}
	})

	t.Run("zero restores the old wait", func(t *testing.T) {
		t.Parallel()
		s := &slowStore{memoryStore: newMemoryStore()}
		s.delay.Store(int64(5 * time.Millisecond))
		l := newSlowLimiter(s, true, 0)
		for i := 0; i < 2*storeSlowStreak; i++ {
			if v, ok := l.storeIncrMulti(slowTestEntry); !ok || v[0] != int64(i+1) {
				t.Fatalf("call %d: got %v %v", i, v, ok)
			}
		}
		if l.storeLatched() {
			t.Fatal("latch opened with the bound off")
		}
	})

	t.Run("an error still opens the latch at once", func(t *testing.T) {
		t.Parallel()
		s := newGatedStore()
		s.err = errors.New("boom")
		l := newSlowLimiter(s, true, time.Minute)
		if _, ok := l.storeIncrMulti(slowTestEntry); !ok {
			t.Fatal("fail open refused")
		}
		if !l.storeLatched() || l.storeFailureCounts().incr != 1 {
			t.Fatal("error not recorded")
		}
	})

	t.Run("admission uses the same bound", func(t *testing.T) {
		t.Parallel()
		s := newGatedStore()
		s.held.Store(true)
		defer close(s.release)
		l := newSlowLimiter(s, true, 20*time.Millisecond)
		_, _, ok, degraded, _ := l.storeIncrAndGetMulti(slowTestEntry, []string{"k"})
		if !ok || !degraded {
			t.Fatalf("ok %v degraded %v", ok, degraded)
		}
	})
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
	}
}
