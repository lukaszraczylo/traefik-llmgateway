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

	t.Run("ordering alone takes no lease", func(t *testing.T) {
		t.Parallel()
		tr, _ := trippedTracker()
		// A router plan orders candidates that its request can fail to reach.
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
		if !tr.claimProbe("a") {
			t.Fatal("ordering took the lease")
		}
	})

	t.Run("an attempt claims and the others fail over", func(t *testing.T) {
		t.Parallel()
		tr, _ := trippedTracker()
		if !tr.claimProbe("a") || tr.claimProbe("a") {
			t.Fatal("want exactly one claim")
		}
		requireOrder(t, probeOrder(tr, "a", "b"), "b", "a")
		requireOrder(t, probeOrder(tr, "b", "a"), "b", "a")
		requireOrder(t, probeOrder(tr, "a"), "a")
	})

	t.Run("release frees the lease", func(t *testing.T) {
		t.Parallel()
		tr, _ := trippedTracker()
		tr.claimProbe("a")
		tr.releaseProbe("a")
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
		if !tr.claimProbe("a") {
			t.Fatal("lease still held")
		}
	})

	t.Run("a closed breaker gives no lease", func(t *testing.T) {
		t.Parallel()
		tr, _ := trippedTracker()
		if tr.claimProbe("b") {
			t.Fatal("claimed a closed provider")
		}
		tr.claimProbe("a")
		tr.record("a", true)
		if tr.claimProbe("a") {
			t.Fatal("claimed after success")
		}
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
	})

	t.Run("failure reopens and the next cooldown gives one probe", func(t *testing.T) {
		t.Parallel()
		tr, now := trippedTracker()
		tr.claimProbe("a")
		tr.record("a", false)
		requireOrder(t, probeOrder(tr, "a", "b"), "b")
		*now = now.Add(requestBreakerMaxOpenDuration)
		if !tr.claimProbe("a") {
			t.Fatal("no probe after the new cooldown")
		}
		requireOrder(t, probeOrder(tr, "a", "b"), "b", "a")
	})

	t.Run("a probe that never reports gives way to the next one", func(t *testing.T) {
		t.Parallel()
		tr, now := trippedTracker()
		tr.claimProbe("a")
		*now = now.Add(requestBreakerProbeLease)
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
		if !tr.claimProbe("a") {
			t.Fatal("expired lease not reusable")
		}
		requireOrder(t, probeOrder(tr, "a", "b"), "b", "a")
	})

	t.Run("zero lease restores the old behaviour", func(t *testing.T) {
		t.Parallel()
		tr, _ := trippedTracker()
		tr.probeLease = 0
		if tr.claimProbe("a") {
			t.Fatal("claimed with the lease off")
		}
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
	})

	t.Run("an expired fleet breaker gives one probe per replica", func(t *testing.T) {
		t.Parallel()
		tr := newRequestHealthTracker()
		l := newSharedStateLoop(newMemoryStore(), func(f func()) { f() }, func(string, ...any) {})
		// A closed loop starts no refresh, which could wipe the applied trip at any moment.
		l.close()
		b := newSharedBreaker(l, "req", []string{"a", "b"}, 3, time.Second, time.Minute, time.Minute)
		tr.share(b)
		b.apply([]int64{time.Now().Add(-time.Second).UnixMilli(), 0, 1, 0, 0, 0})
		if !tr.claimProbe("a") || tr.claimProbe("a") {
			t.Fatal("want exactly one claim")
		}
		requireOrder(t, probeOrder(tr, "a", "b"), "b", "a")
		tr.record("a", true)
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
		if tr.claimProbe("a") {
			t.Fatal("claimed after success")
		}
	})
}
