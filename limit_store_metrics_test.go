package traefikllmgateway

import "testing"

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
