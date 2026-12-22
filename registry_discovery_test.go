package traefikllmgateway

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newBoundsRegistry(t *testing.T, logf func(string, ...any)) (*modelRegistry, *providerState) {
	t.Helper()
	adapters := map[string]providerAdapter{"openai": newFakeAdapter("openai")}
	cfg := &Config{Providers: map[string]*ProviderConfig{"openai": {Models: []string{"gpt-test"}}}}
	reg, err := newModelRegistry(adapters, cfg, logf)
	if err != nil {
		t.Fatalf("newModelRegistry: %v", err)
	}
	return reg, reg.states["openai"]
}

func manyIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("m-%d", i)
	}
	return ids
}

func discoveredCount(reg *modelRegistry, st *providerState) int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.discovered)
}

func TestDiscovery_DropsOverLengthAndInvalidIDs(t *testing.T) {
	reg, st := newBoundsRegistry(t, func(string, ...any) {})
	reg.finishRefresh(st, reg.now(), []string{strings.Repeat("a", 300), "", "bad\nid", "good-1", "good-2"}, nil)
	if got := discoveredCount(reg, st); got != 2 {
		t.Fatalf("discovered = %d, want 2", got)
	}
	if !st.discovered["good-1"] || !st.discovered["good-2"] {
		t.Errorf("discovered = %v, want good-1 and good-2", st.discovered)
	}
}

func TestDiscovery_AtCapAccepted(t *testing.T) {
	reg, st := newBoundsRegistry(t, func(string, ...any) {})
	reg.finishRefresh(st, reg.now(), manyIDs(maxDiscoveredModels), nil)
	if got := discoveredCount(reg, st); got != maxDiscoveredModels {
		t.Errorf("discovered = %d, want %d", got, maxDiscoveredModels)
	}
}

func TestBoundDiscoveredIDs_RepeatedIDsCountOnce(t *testing.T) {
	cases := map[string]struct {
		explicit    map[string]bool
		ids         []string
		wantKept    int
		wantDropped int
	}{
		"copies of an explicit id cannot pass the cap": {
			ids: append(repeatID("m-x", maxDiscoveredModels*2), "other"), explicit: map[string]bool{"m-x": true}, wantKept: 2,
		},
		"copies do not evict distinct ids": {
			ids: append(repeatID("a", maxDiscoveredModels), manyIDs(10)...), wantKept: 11,
		},
		"copies are not reported as dropped": {
			ids: append(repeatID("a", 3), "", "bad\nid"), wantKept: 1, wantDropped: 2,
		},
		"distinct ids past the cap are still dropped": {
			ids: append(manyIDs(maxDiscoveredModels+5), manyIDs(7)...), wantKept: maxDiscoveredModels, wantDropped: 5,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			kept, dropped := boundDiscoveredIDs(c.ids, c.explicit)
			if len(kept) != c.wantKept || dropped != c.wantDropped {
				t.Errorf("kept %d dropped %d, want %d and %d", len(kept), dropped, c.wantKept, c.wantDropped)
			}
		})
	}
}

func repeatID(id string, n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = id
	}
	return ids
}

func TestDiscovery_OverCountKeepsCapAndLogsDebounced(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	reg, st := newBoundsRegistry(t, func(f string, a ...any) {
		mu.Lock()
		lines = append(lines, fmt.Sprintf(f, a...))
		mu.Unlock()
	})
	now := time.Now()
	reg.finishRefresh(st, now, manyIDs(maxDiscoveredModels+5), nil)
	reg.finishRefresh(st, now.Add(time.Second), manyIDs(maxDiscoveredModels+5), nil)
	if got := discoveredCount(reg, st); got != maxDiscoveredModels {
		t.Errorf("discovered = %d, want %d", got, maxDiscoveredModels)
	}
	st.mu.Lock()
	over := st.discovered["m-9999"] // lexicographically last, so the first surplus id dropped
	st.mu.Unlock()
	if over {
		t.Error("an id past the cap was kept")
	}
	var n int
	for _, l := range lines {
		if strings.Contains(l, "dropped 5 model ids") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("drop log lines = %d, want 1 (debounced): %v", n, lines)
	}
	reg.finishRefresh(st, now.Add(upstreamErrLogEvery+time.Second), manyIDs(maxDiscoveredModels+5), nil)
	n = 0
	for _, l := range lines {
		if strings.Contains(l, "dropped 5 model ids") {
			n++
		}
	}
	if n != 2 {
		t.Errorf("drop log lines after the window = %d, want 2", n)
	}
}

func TestDiscovery_OverCountKeepsExplicitIDsAndIsDeterministic(t *testing.T) {
	adapters := map[string]providerAdapter{"openai": newFakeAdapter("openai")}
	cfg := &Config{Providers: map[string]*ProviderConfig{"openai": {
		Models:        []string{"zz-model"},
		ModelBaseURLs: map[string]string{"zz-routed": "http://other.invalid"},
	}}}
	run := func(ids []string) map[string]bool {
		reg, err := newModelRegistry(adapters, cfg, func(string, ...any) {})
		if err != nil {
			t.Fatalf("newModelRegistry: %v", err)
		}
		st := reg.states["openai"]
		reg.finishRefresh(st, reg.now(), ids, nil)
		st.mu.Lock()
		defer st.mu.Unlock()
		got := make(map[string]bool, len(st.discovered))
		for id := range st.discovered {
			got[id] = true
		}
		return got
	}
	ids := append(manyIDs(maxDiscoveredModels+50), "zz-model", "zz-routed")
	rev := make([]string, len(ids))
	for i, id := range ids {
		rev[len(ids)-1-i] = id
	}
	a, b := run(ids), run(rev)
	for _, id := range []string{"zz-model", "zz-routed"} {
		if !a[id] || !b[id] {
			t.Errorf("explicit id %q dropped by the cap", id)
		}
	}
	if len(a) != maxDiscoveredModels {
		t.Errorf("kept %d ids, want %d", len(a), maxDiscoveredModels)
	}
	for id := range a {
		if !b[id] {
			t.Fatalf("kept set depends on listing order: %q only in the forward run", id)
		}
	}
}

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

func newRequirePrefixRegistry(t *testing.T, require bool) (*modelRegistry, map[string]providerAdapter) {
	t.Helper()
	adapters := map[string]providerAdapter{
		"alpha": newFakeAdapter("alpha"),
		"beta":  newFakeAdapter("beta"),
	}
	cfg := &Config{
		RequireModelPrefix: require,
		ModelAliases:       map[string]string{"fast": "alpha/solo", "shared-alias": "shared"},
		Providers: map[string]*ProviderConfig{
			"alpha": {Models: []string{"shared", "solo"}},
			"beta":  {Models: []string{"shared", "other"}},
		},
	}
	reg, err := newModelRegistry(adapters, cfg, func(string, ...any) {})
	if err != nil {
		t.Fatalf("newModelRegistry: %v", err)
	}
	return reg, adapters
}

func TestModelRegistry_RequireModelPrefix_Resolve(t *testing.T) {
	t.Parallel()
	reg, adapters := newRequirePrefixRegistry(t, true)
	grp := allowAllGroup()

	for _, id := range []string{"solo", "shared", "other"} {
		if _, _, _, err := reg.resolve(id, grp); !errors.Is(err, errModelUnknown) {
			t.Errorf("resolve(%q) err = %v, want errModelUnknown", id, err)
		}
	}

	cases := []struct {
		id       string
		provider string
		canon    string
	}{
		{"alpha/solo", "alpha", "alpha/solo"},
		{"beta/shared", "beta", "beta/shared"},
		{"fast", "alpha", "alpha/solo"},
		{"shared-alias", "alpha", "alpha/shared"},
	}
	for _, tc := range cases {
		adapter, _, canon, err := reg.resolve(tc.id, grp)
		if err != nil {
			t.Errorf("resolve(%q): %v", tc.id, err)
			continue
		}
		if adapter != adapters[tc.provider] || canon != tc.canon {
			t.Errorf("resolve(%q) = %v %q, want %s %q", tc.id, adapter, canon, tc.provider, tc.canon)
		}
	}
}

func TestModelRegistry_RequireModelPrefix_ListFor_NoBareIDs(t *testing.T) {
	t.Parallel()
	reg, _ := newRequirePrefixRegistry(t, true)

	var got []string
	for _, entry := range reg.listFor(allowAllGroup()) {
		got = append(got, entry["id"].(string)) //nolint:forcetypeassert // modelObject always sets id to a string
	}
	sort.Strings(got)
	want := []string{"alpha/shared", "alpha/solo", "beta/other", "beta/shared", "fast", "shared-alias"}
	if len(got) != len(want) {
		t.Fatalf("listFor ids = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("listFor ids = %v, want %v", got, want)
		}
	}
}

func TestModelRegistry_RequireModelPrefix_ListFor_RespectsProviderAllowList(t *testing.T) {
	t.Parallel()
	reg, _ := newRequirePrefixRegistry(t, true)
	grp := &group{name: "g", providers: []string{"beta"}}

	for _, entry := range reg.listFor(grp) {
		id := entry["id"].(string) //nolint:forcetypeassert // modelObject always sets id to a string
		if entry["owned_by"] != "beta" {
			t.Errorf("entry %q owned_by %v, want only beta-owned entries", id, entry["owned_by"])
		}
	}
	if _, _, _, err := reg.resolve("alpha/solo", grp); !errors.Is(err, errModelDenied) {
		t.Errorf("resolve(alpha/solo) err = %v, want errModelDenied", err)
	}
}

func TestModelRegistry_RequireModelPrefix_Off_KeepsBareIDs(t *testing.T) {
	t.Parallel()
	reg, _ := newRequirePrefixRegistry(t, false)

	if _, _, canon, err := reg.resolve("solo", allowAllGroup()); err != nil || canon != "alpha/solo" {
		t.Errorf("resolve(solo) = %q, %v, want alpha/solo, nil", canon, err)
	}
	var sawBare bool
	for _, entry := range reg.listFor(allowAllGroup()) {
		if entry["id"] == "solo" {
			sawBare = true
		}
	}
	if !sawBare {
		t.Error("listFor lost bare id \"solo\" with requireModelPrefix off")
	}
}

type capturedLog struct {
	lines []string
	mu    sync.Mutex
}

func (c *capturedLog) logf(f string, a ...any) {
	c.mu.Lock()
	c.lines = append(c.lines, fmt.Sprintf(f, a...))
	c.mu.Unlock()
}

func (c *capturedLog) count(sub string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, l := range c.lines {
		if strings.Contains(l, sub) {
			n++
		}
	}
	return n
}

func newTwoProviderRegistry(t *testing.T, logf func(string, ...any)) *modelRegistry {
	t.Helper()
	adapters := map[string]providerAdapter{"alpha": newFakeAdapter("alpha"), "beta": newFakeAdapter("beta")}
	cfg := &Config{Providers: map[string]*ProviderConfig{"alpha": {Models: []string{"a"}}, "beta": {Models: []string{"b"}}}}
	reg, err := newModelRegistry(adapters, cfg, logf)
	if err != nil {
		t.Fatalf("newModelRegistry: %v", err)
	}
	return reg
}

func TestRegistry_DiscoveryDropLogNamesProvider(t *testing.T) {
	var cl capturedLog
	reg := newTwoProviderRegistry(t, cl.logf)
	reg.finishRefresh(reg.states["alpha"], time.Now(), []string{""}, nil)
	if cl.count(`provider "alpha" discovery dropped 1`) != 1 {
		t.Fatalf("log does not name the provider: %v", cl.lines)
	}
}

func TestRegistry_DiscoveryDropLogDebouncedPerProvider(t *testing.T) {
	var cl capturedLog
	reg := newTwoProviderRegistry(t, cl.logf)
	now := time.Now()
	reg.finishRefresh(reg.states["alpha"], now, []string{""}, nil)
	reg.finishRefresh(reg.states["beta"], now.Add(time.Second), []string{""}, nil)
	if cl.count(`provider "beta" discovery dropped`) != 1 || cl.count(`provider "alpha" discovery dropped`) != 1 {
		t.Fatalf("each provider must log its own drop once: %v", cl.lines)
	}
}

func TestRegistry_UpstreamErrorsLoggedWithoutSharedState(t *testing.T) {
	var cl capturedLog
	ad := newOpenAIAdapter("d1", "http://127.0.0.1:1", "")
	ad.setUpstreamErrors([]upstreamFailure{{Upstream: "http://127.0.0.1:2", Err: "boom"}})
	cfg := &Config{Providers: map[string]*ProviderConfig{"d1": {Models: []string{"m"}}}}
	reg, err := newModelRegistry(map[string]providerAdapter{"d1": ad}, cfg, cl.logf)
	if err != nil {
		t.Fatalf("newModelRegistry: %v", err)
	}
	reg.finishRefresh(reg.states["d1"], time.Now(), []string{"m"}, nil)
	if cl.count(`provider "d1" upstream`) != 1 {
		t.Fatalf("tolerated upstream failure not logged: %v", cl.lines)
	}
}
