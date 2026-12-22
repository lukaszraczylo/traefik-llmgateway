package traefikllmgateway

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func newRetryRegistry(t *testing.T, fa *fakeAdapter, threshold int) *modelRegistry {
	t.Helper()
	cfg := &Config{
		Providers: map[string]*ProviderConfig{"openai": {Discovery: true}},
		Breaker:   BreakerConfig{FailureThreshold: threshold, OpenDuration: "1m", MaxOpenDuration: "10m"},
	}
	reg, err := newModelRegistry(map[string]providerAdapter{"openai": fa}, cfg, func(string, ...any) {})
	if err != nil {
		t.Fatalf("newModelRegistry: %v", err)
	}
	reg.warmFillRetryDelay = 5 * time.Millisecond
	reg.warmFillRetryMaxDelay = 20 * time.Millisecond
	return reg
}

// failingThen lists nothing with an error for the first n calls.
func failingThen(calls *int32, n int32) func(context.Context) ([]string, error) {
	return func(context.Context) ([]string, error) {
		if atomic.AddInt32(calls, 1) <= n {
			return nil, errors.New("down")
		}
		return []string{"m1"}, nil
	}
}

func TestDiscoveryRetry_ContinuesUntilFirstModelList(t *testing.T) {
	t.Parallel()
	var calls int32
	fa := newFakeAdapter("openai")
	fa.listModelsFn = failingThen(&calls, 5)
	reg := newRetryRegistry(t, fa, 3)

	reg.warmFill(context.Background())

	waitUntil(t, 2*time.Second, func() bool { return reg.states["openai"].hasModel("m1") })
	time.Sleep(5 * reg.warmFillRetryMaxDelay)
	if got := atomic.LoadInt32(&calls); got != 6 {
		t.Errorf("calls = %d, want 6 (the chain stops after the first list)", got)
	}
}

func TestDiscoveryRetry_EmptyListDoesNotStopTheChain(t *testing.T) {
	t.Parallel()
	var calls int32
	fa := newFakeAdapter("openai")
	fa.listModelsFn = func(context.Context) ([]string, error) {
		if atomic.AddInt32(&calls, 1) <= 3 {
			return nil, nil
		}
		return []string{"m1"}, nil
	}
	reg := newRetryRegistry(t, fa, 3)

	reg.warmFill(context.Background())

	waitUntil(t, 2*time.Second, func() bool { return reg.states["openai"].hasModel("m1") })
}

func TestDiscoveryRetry_RearmsAfterARefusedAttempt(t *testing.T) {
	t.Parallel()
	var calls int32
	fa := newFakeAdapter("openai")
	fa.listModelsFn = failingThen(&calls, 1)
	reg := newRetryRegistry(t, fa, 3)
	st := reg.states["openai"]

	reg.warmFill(context.Background())
	st.mu.Lock()
	st.inFlight = true
	st.mu.Unlock()
	time.Sleep(5 * reg.warmFillRetryMaxDelay)
	st.mu.Lock()
	st.inFlight = false
	st.mu.Unlock()

	waitUntil(t, 2*time.Second, func() bool { return st.hasModel("m1") })
}

// Later retries must not change the breaker or the request-driven refresh cadence.
func TestDiscoveryRetry_LaterFailuresLeaveBreakerAndCadenceAlone(t *testing.T) {
	t.Parallel()
	var calls int32
	fa := newFakeAdapter("openai")
	fa.listModelsFn = failingThen(&calls, 1000)
	reg := newRetryRegistry(t, fa, 3)
	st := reg.states["openai"]

	reg.warmFill(context.Background())
	// The third call starts only after the first retry recorded its result.
	waitUntil(t, 2*time.Second, func() bool { return atomic.LoadInt32(&calls) >= 3 })
	_, afterFirst, _, _, _ := st.snapshot()
	waitUntil(t, 2*time.Second, func() bool { return atomic.LoadInt32(&calls) >= 6 })

	if !reg.discoveryHealthy("openai") {
		t.Error("breaker opened from background retries")
	}
	if _, last, _, _, _ := st.snapshot(); !last.Equal(afterFirst) {
		t.Errorf("lastRefresh moved from %v to %v", afterFirst, last)
	}
}

func TestDiscoveryRetry_ParksWhenIdleAndResumesOnARequest(t *testing.T) {
	t.Parallel()
	var calls int32
	fa := newFakeAdapter("openai")
	fa.listModelsFn = failingThen(&calls, 2)
	reg := newRetryRegistry(t, fa, 3)
	reg.warmFillRetryDelay = 50 * time.Millisecond
	reg.warmFillRetryMaxDelay = 50 * time.Millisecond

	reg.warmFill(context.Background())
	atomic.StoreInt64(&reg.lastUse, 0) // no request for longer than warmFillRetryIdleStop
	time.Sleep(5 * reg.warmFillRetryMaxDelay)
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("calls = %d on an idle gateway, want only the warm fill", got)
	}

	reg.maybeRefresh(context.Background())

	waitUntil(t, 2*time.Second, func() bool { return reg.states["openai"].hasModel("m1") })
}

func TestDiscoveryRetry_DelayBacksOffToTheCap(t *testing.T) {
	t.Parallel()
	reg := newRetryRegistry(t, newFakeAdapter("openai"), 3)
	reg.warmFillRetryDelay = 10 * time.Second
	reg.warmFillRetryMaxDelay = 5 * time.Minute
	for attempt, want := range map[int]time.Duration{0: 10 * time.Second, 1: 20 * time.Second, 4: 160 * time.Second, 5: 5 * time.Minute, 1000: 5 * time.Minute} {
		if got := reg.retryDelay(attempt); got != want {
			t.Errorf("retryDelay(%d) = %v, want %v", attempt, got, want)
		}
	}
}
