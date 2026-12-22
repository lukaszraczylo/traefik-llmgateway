package traefikllmgateway

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

const (
	resvAmount = int64(60)
	resvActual = int64(10)
)

var resvNow = time.Unix(1_800_000_000, 0)

func resvScopes() []limitScope {
	return []limitScope{{kind: "user", id: "u", limits: &LimitsConfig{TokensPerMinute: 100}}}
}

func resvKey() string {
	return windowKeyForBucket("user", "u", metricTokIn, windowMin, bucketFor(resvNow, windowMin))
}

func newResvLimiter(store counterStore, after time.Duration) *limiter {
	l := newSlowLimiter(store, true, after)
	l.nowFn = func() time.Time { return resvNow }
	return l
}

func latchStore(l *limiter, latched bool) {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	l.lastStoreFailure = time.Time{}
	if latched {
		l.lastStoreFailure = l.now()
	}
}

func counterOf(m *memoryStore) int64 {
	v, _ := m.getMulti([]string{resvKey()})
	return v[0]
}

func admit(t *testing.T, l *limiter) []limitScope {
	t.Helper()
	scopes := resvScopes()
	if v, _ := l.checkAndCountInfo(scopes, resvAmount); v != nil {
		t.Fatalf("refused: %s", v.message)
	}
	return scopes
}

func serve(l *limiter, scopes []limitScope) {
	l.accountWith(scopes, usage{prompt: resvActual}, 0, accountExtras{})
}

// failingStore holds a write until release is closed, then rejects it.
type failingStore struct {
	release chan struct{}
	*memoryStore
	writes atomic.Int64
}

func (s *failingStore) incrAndGetMulti([]counterIncr, []string) ([]int64, []int64, error) {
	<-s.release
	return nil, nil, errors.New("rejected")
}

func (s *failingStore) incrMulti(entries []counterIncr) ([]int64, error) {
	s.writes.Add(1)
	return s.memoryStore.incrMulti(entries)
}

func TestReservationRefund(t *testing.T) {
	t.Parallel()

	t.Run("a slow admission leaves nothing in the fallback", func(t *testing.T) {
		t.Parallel()
		s := newGatedStore()
		l := newResvLimiter(s, 20*time.Millisecond)
		for round := int64(1); round <= 2; round++ {
			s.held.Store(true)
			s.release = make(chan struct{})
			scopes := admit(t, l)
			s.held.Store(false)
			close(s.release)
			waitFor(t, func() bool { return counterOf(s.memoryStore) == (round-1)*resvActual+resvAmount })
			serve(l, scopes)
			waitFor(t, func() bool { return counterOf(s.memoryStore) == round*resvActual })
			if got := counterOf(l.fallback); got != 0 {
				t.Fatalf("round %d: fallback holds %d", round, got)
			}
		}
	})

	t.Run("a latched settle still refunds the store", func(t *testing.T) {
		t.Parallel()
		s := newMemoryStore()
		l := newResvLimiter(s, time.Minute)
		scopes := admit(t, l)
		latchStore(l, true)
		serve(l, scopes)
		waitFor(t, func() bool { return counterOf(s) == 0 })
		if got := counterOf(l.fallback); got != resvActual {
			t.Fatalf("fallback holds %d, want the usage %d", got, resvActual)
		}
	})

	t.Run("a latched release refunds the store", func(t *testing.T) {
		t.Parallel()
		s := newMemoryStore()
		l := newResvLimiter(s, time.Minute)
		scopes := admit(t, l)
		latchStore(l, true)
		l.releaseReservations(scopes)
		waitFor(t, func() bool { return counterOf(s) == 0 })
		if got := counterOf(l.fallback); got != 0 {
			t.Fatalf("fallback holds %d", got)
		}
	})

	t.Run("a latched admission never takes from the store", func(t *testing.T) {
		t.Parallel()
		s := newGatedStore()
		l := newResvLimiter(s, time.Minute)
		latchStore(l, true)
		scopes := admit(t, l)
		latchStore(l, false)
		serve(l, scopes)
		if got := counterOf(s.memoryStore); got != resvActual {
			t.Fatalf("store holds %d, want %d", got, resvActual)
		}
		if got := counterOf(l.fallback); got != 0 {
			t.Fatalf("fallback holds %d", got)
		}
	})

	t.Run("a refund waits for the abandoned reservation", func(t *testing.T) {
		t.Parallel()
		s := newGatedStore()
		s.held.Store(true)
		l := newResvLimiter(s, 20*time.Millisecond)
		scopes := admit(t, l)
		l.releaseReservations(scopes)
		if got := s.calls.Load(); got != 1 {
			t.Fatalf("%d store calls before the reservation returned", got)
		}
		if got := counterOf(l.fallback); got != 0 {
			t.Fatalf("fallback holds %d", got)
		}
		close(s.release)
		waitFor(t, func() bool { return s.calls.Load() == 2 && counterOf(s.memoryStore) == 0 })
	})

	t.Run("an abandoned reservation that fails gets no refund", func(t *testing.T) {
		t.Parallel()
		s := &failingStore{memoryStore: newMemoryStore(), release: make(chan struct{})}
		l := newResvLimiter(s, 20*time.Millisecond)
		scopes := admit(t, l)
		l.releaseReservations(scopes)
		close(s.release)
		waitFor(t, func() bool { return l.storeFailureCounts().incrGet == 1 })
		time.Sleep(20 * time.Millisecond)
		if s.writes.Load() != 0 || counterOf(l.fallback) != 0 {
			t.Fatalf("store writes %d, fallback %d", s.writes.Load(), counterOf(l.fallback))
		}
	})

	t.Run("a fast request adds no store traffic", func(t *testing.T) {
		t.Parallel()
		s := newGatedStore()
		l := newResvLimiter(s, time.Minute)
		serve(l, admit(t, l))
		if got := s.calls.Load(); got != 2 {
			t.Fatalf("%d store calls, want 2", got)
		}
		if counterOf(s.memoryStore) != resvActual || counterOf(l.fallback) != 0 {
			t.Fatalf("store %d fallback %d", counterOf(s.memoryStore), counterOf(l.fallback))
		}
	})
}

// faultStore records each write and can hold, reject or follow up an admission.
type faultStore struct {
	release chan struct{} // nil: admission answers at once
	after   func()        // runs after an applied admission
	*memoryStore
	batches [][]counterIncr
	mu      sync.Mutex
	reject  bool
}

func (s *faultStore) incrAndGetMulti(entries []counterIncr, reads []string) ([]int64, []int64, error) {
	if s.release != nil {
		<-s.release
	}
	if s.reject {
		return nil, nil, errors.New("rejected")
	}
	incr, read, err := s.memoryStore.incrAndGetMulti(entries, reads)
	if s.after != nil {
		s.after()
	}
	return incr, read, err
}

func (s *faultStore) incrMulti(entries []counterIncr) ([]int64, error) {
	s.mu.Lock()
	s.batches = append(s.batches, append([]counterIncr(nil), entries...))
	s.mu.Unlock()
	return s.memoryStore.incrMulti(entries)
}

func (s *faultStore) writes() [][]counterIncr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.batches
}

// The user scope is over its limit, so the group and total counts are rolled back.
func refusalScopes() []limitScope {
	return []limitScope{
		{kind: "user", id: "u", limits: &LimitsConfig{RequestsPerMinute: 1}},
		{kind: "group", id: "g", limits: &LimitsConfig{RequestsPerMinute: 100}},
		{kind: totalScopeKind, id: totalScopeID},
	}
}

func reqKey(kind, id, window string) string {
	return windowKeyForBucket(kind, id, metricReq, window, bucketFor(resvNow, window))
}

func refuse(t *testing.T, l *limiter, stores ...*memoryStore) {
	t.Helper()
	for _, m := range stores {
		_, _ = m.incrMulti([]counterIncr{{key: reqKey("user", "u", windowMin), delta: 1, ttl: time.Hour}})
	}
	if v, _ := l.checkAndCountInfo(refusalScopes(), 0); v == nil {
		t.Fatal("admitted")
	}
}

// rolledBack reports whether m holds no count for the group and total scopes and no negative counter at all.
func rolledBack(m *memoryStore) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.data {
		if e.value < 0 {
			return false
		}
	}
	for _, sc := range refusalScopes()[1:] {
		for _, w := range []string{windowMin, windowDay, windowHour} {
			if e := m.data[reqKey(sc.kind, sc.id, w)]; e != nil && e.value != 0 {
				return false
			}
		}
	}
	return true
}

func requireRolledBack(t *testing.T, store, fallback *memoryStore) {
	t.Helper()
	waitFor(t, func() bool { return rolledBack(store) && rolledBack(fallback) })
}

func TestRejectionRollback(t *testing.T) {
	t.Parallel()

	t.Run("a late store gets the rollback after the count", func(t *testing.T) {
		t.Parallel()
		s := &faultStore{memoryStore: newMemoryStore(), release: make(chan struct{})}
		l := newResvLimiter(s, 20*time.Millisecond)
		refuse(t, l, l.fallback)
		if !rolledBack(l.fallback) || !rolledBack(s.memoryStore) {
			t.Fatal("the fallback keeps the count, or the store went below zero")
		}
		close(s.release)
		waitFor(t, func() bool {
			v, _ := s.get(reqKey("user", "u", windowMin))
			return v == 1 && len(s.writes()) == 2
		})
		requireRolledBack(t, s.memoryStore, l.fallback)
	})

	t.Run("a late store that fails gets no rollback", func(t *testing.T) {
		t.Parallel()
		s := &faultStore{memoryStore: newMemoryStore(), release: make(chan struct{}), reject: true}
		l := newResvLimiter(s, 20*time.Millisecond)
		refuse(t, l, l.fallback)
		close(s.release)
		waitFor(t, func() bool { return l.storeFailureCounts().incrGet == 1 })
		time.Sleep(20 * time.Millisecond)
		requireRolledBack(t, s.memoryStore, l.fallback)
	})

	t.Run("a store that fails at once gets no rollback", func(t *testing.T) {
		t.Parallel()
		s := &faultStore{memoryStore: newMemoryStore(), reject: true}
		l := newResvLimiter(s, time.Minute)
		refuse(t, l, l.fallback)
		requireRolledBack(t, s.memoryStore, l.fallback)
	})

	t.Run("an open latch leaves the store alone", func(t *testing.T) {
		t.Parallel()
		s := &faultStore{memoryStore: newMemoryStore()}
		l := newResvLimiter(s, time.Minute)
		latchStore(l, true)
		refuse(t, l, l.fallback)
		requireRolledBack(t, s.memoryStore, l.fallback)
		if len(s.writes()) != 0 {
			t.Fatalf("%d store writes", len(s.writes()))
		}
	})

	t.Run("a latch that opens after the count still rolls the store back", func(t *testing.T) {
		t.Parallel()
		s := &faultStore{memoryStore: newMemoryStore()}
		l := newResvLimiter(s, time.Minute)
		s.after = func() { latchStore(l, true) }
		refuse(t, l, s.memoryStore)
		requireRolledBack(t, s.memoryStore, l.fallback)
	})

	t.Run("a fast store gets one batch", func(t *testing.T) {
		t.Parallel()
		s := &faultStore{memoryStore: newMemoryStore()}
		l := newResvLimiter(s, time.Minute)
		refuse(t, l, s.memoryStore)
		wb, et := bucketsFor(resvNow), enforceTTLsFor()
		var want []counterIncr
		for _, e := range requestCountEntries(refusalScopes()[1:], wb, et) {
			e.delta = -1
			want = append(want, e)
		}
		want = append(want,
			rejectionCounterIncr("user", "u", windowDay, wb.day, et.day),
			rejectionCounterIncr(totalScopeKind, totalScopeID, windowDay, wb.day, et.day),
			rejectionCounterIncr("user", "u", windowMonth, wb.month, et.month))
		got := s.writes()
		if len(got) != 1 {
			t.Fatalf("%d batches", len(got))
		}
		assert.ElementsMatch(t, want, got[0])
		requireRolledBack(t, s.memoryStore, l.fallback)
	})
}
