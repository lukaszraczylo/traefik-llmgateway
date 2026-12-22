package traefikllmgateway

import (
	"slices"
	"testing"
	"time"
)

func probeOrder(t *requestHealthTracker, providers ...string) []string {
	g := &Gateway{failover: failoverConfig{enabled: true}, failoverHealth: t, registry: &modelRegistry{}}
	list := make([]resolveCandidate, len(providers))
	for i, p := range providers {
		list[i] = resolveCandidate{providerName: p}
	}
	var out []string
	for _, c := range g.orderedFailoverCandidates(list[0], list[1:]) {
		out = append(out, c.providerName)
	}
	return out
}

// trippedTracker has "a" open with its cooldown over.
func trippedTracker() (*requestHealthTracker, *time.Time) {
	tr := newRequestHealthTracker()
	now := time.Unix(1_800_000_000, 0)
	tr.nowFn = func() time.Time { return now }
	for i := 0; i < requestBreakerFailureThreshold; i++ {
		tr.record("a", false)
	}
	now = now.Add(requestBreakerOpenDuration)
	return tr, &now
}

func requireOrder(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
}

func TestBreakerProbe(t *testing.T) {
	t.Parallel()

	t.Run("one request probes, the others fail over", func(t *testing.T) {
		t.Parallel()
		tr, _ := trippedTracker()
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
		requireOrder(t, probeOrder(tr, "a", "b"), "b", "a")
		requireOrder(t, probeOrder(tr, "a", "b"), "b", "a")
	})

	t.Run("success lets every request in", func(t *testing.T) {
		t.Parallel()
		tr, _ := trippedTracker()
		probeOrder(tr, "a", "b")
		tr.record("a", true)
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
	})

	t.Run("failure reopens and the next cooldown gives one probe", func(t *testing.T) {
		t.Parallel()
		tr, now := trippedTracker()
		probeOrder(tr, "a", "b")
		tr.record("a", false)
		requireOrder(t, probeOrder(tr, "a", "b"), "b")
		*now = now.Add(requestBreakerMaxOpenDuration)
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
		requireOrder(t, probeOrder(tr, "a", "b"), "b", "a")
	})

	t.Run("a probe that never reports does not hold the breaker shut", func(t *testing.T) {
		t.Parallel()
		tr, now := trippedTracker()
		probeOrder(tr, "a", "b")
		*now = now.Add(requestBreakerProbeLease)
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
	})

	t.Run("a candidate that is not first takes no lease", func(t *testing.T) {
		t.Parallel()
		tr, _ := trippedTracker()
		requireOrder(t, probeOrder(tr, "b", "a"), "b", "a")
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
	})

	t.Run("no other candidate keeps the old order", func(t *testing.T) {
		t.Parallel()
		tr, now := trippedTracker()
		for i := 0; i < requestBreakerFailureThreshold; i++ {
			tr.record("b", false)
		}
		*now = now.Add(requestBreakerOpenDuration)
		probeOrder(tr, "a")
		probeOrder(tr, "a", "b")
		probeOrder(tr, "b", "a")
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
		requireOrder(t, probeOrder(tr, "a"), "a")
	})

	t.Run("zero lease restores the old behaviour", func(t *testing.T) {
		t.Parallel()
		tr, _ := trippedTracker()
		tr.probeLease = 0
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
	})

	t.Run("an expired fleet breaker gives one probe per replica", func(t *testing.T) {
		t.Parallel()
		tr := newRequestHealthTracker()
		l := newSharedStateLoop(newMemoryStore(), func(f func()) { f() }, func(string, ...any) {})
		b := newSharedBreaker(l, "req", []string{"a", "b"}, 3, time.Second, time.Minute, time.Minute)
		tr.share(b)
		b.apply([]int64{time.Now().Add(-time.Second).UnixMilli(), 0, 1, 0, 0, 0})
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
		requireOrder(t, probeOrder(tr, "a", "b"), "b", "a")
		tr.record("a", true)
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
	})
}
