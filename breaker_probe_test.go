package traefikllmgateway

import (
	"net/http"
	"net/http/httptest"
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
	for _, c := range t.gateProbes(g.orderedFailoverCandidates(list[0], list[1:])) {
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
		if tr.claimProbe("a").IsZero() {
			t.Fatal("ordering took the lease")
		}
	})

	t.Run("an attempt claims and the others fail over", func(t *testing.T) {
		t.Parallel()
		tr, _ := trippedTracker()
		if tr.claimProbe("a").IsZero() || !tr.claimProbe("a").IsZero() {
			t.Fatal("want exactly one claim")
		}
		requireOrder(t, probeOrder(tr, "a", "b"), "b", "a")
		requireOrder(t, probeOrder(tr, "b", "a"), "b", "a")
		requireOrder(t, probeOrder(tr, "a"), "a")
	})

	t.Run("release frees the lease", func(t *testing.T) {
		t.Parallel()
		tr, _ := trippedTracker()
		tr.releaseProbe("a", tr.claimProbe("a"))
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
		if tr.claimProbe("a").IsZero() {
			t.Fatal("lease still held")
		}
	})

	t.Run("a closed breaker gives no lease", func(t *testing.T) {
		t.Parallel()
		tr, _ := trippedTracker()
		if !tr.claimProbe("b").IsZero() {
			t.Fatal("claimed a closed provider")
		}
		tr.claimProbe("a")
		tr.record("a", true)
		if !tr.claimProbe("a").IsZero() {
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
		if tr.claimProbe("a").IsZero() {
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
		if tr.claimProbe("a").IsZero() {
			t.Fatal("expired lease not reusable")
		}
		requireOrder(t, probeOrder(tr, "a", "b"), "b", "a")
	})

	t.Run("zero lease restores the old behaviour", func(t *testing.T) {
		t.Parallel()
		tr, _ := trippedTracker()
		tr.probeLease = 0
		if !tr.claimProbe("a").IsZero() {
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
		if tr.claimProbe("a").IsZero() || !tr.claimProbe("a").IsZero() {
			t.Fatal("want exactly one claim")
		}
		requireOrder(t, probeOrder(tr, "a", "b"), "b", "a")
		tr.record("a", true)
		requireOrder(t, probeOrder(tr, "a", "b"), "a", "b")
		if !tr.claimProbe("a").IsZero() {
			t.Fatal("claimed after success")
		}
	})
	t.Run("an older request cannot end a newer lease", func(t *testing.T) {
		t.Parallel()
		tr := newRequestHealthTracker()
		now := time.Unix(1_800_000_000, 0)
		tr.nowFn = func() time.Time { return now }
		l := newSharedStateLoop(newMemoryStore(), func(f func()) { f() }, func(string, ...any) {})
		l.close()
		b := newSharedBreaker(l, "req", []string{"a"}, 3, time.Second, time.Minute, time.Minute)
		tr.share(b)
		b.apply([]int64{time.Now().Add(-time.Second).UnixMilli(), 0, 1})
		older := tr.claimProbe("a")
		now = now.Add(requestBreakerProbeLease)
		newer := tr.claimProbe("a")
		if older.IsZero() || newer.IsZero() {
			t.Fatal("want two claims")
		}
		tr.releaseProbe("a", older)
		tr.record("a", false)
		if !tr.claimProbe("a").IsZero() {
			t.Fatal("the newer lease ended")
		}
		tr.releaseProbe("a", newer)
		if tr.claimProbe("a").IsZero() {
			t.Fatal("the holder could not end its lease")
		}
	})
}

func scrapeSamples(t *testing.T, h http.Handler) []promSample {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, metricsRequest(http.MethodGet, metricsPathDefault, "sk-admin1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	_, samples := parsePrometheusText(t, rec.Body.Bytes())
	return samples
}

func assertBreakerOpen(t *testing.T, samples []promSample, source, want string) {
	t.Helper()
	assertSample(t, samples, "llmgateway_provider_breaker_open", map[string]string{"provider": "openai", "source": source}, want)
}

func openSharedBreaker(kind string) *sharedBreaker {
	b := newSharedBreaker(nil, kind, []string{"openai"}, 1, time.Minute, time.Minute, time.Minute)
	b.apply([]int64{time.Now().Add(time.Hour).UnixMilli(), 0, 0})
	return b
}

func discoveryMetricsConfig() *Config {
	cfg := newMetricsTestConfig()
	cfg.Providers["openai"].Discovery = true
	return cfg
}

func TestMetrics_ProviderBreakerOpen_AbsentWithoutABreaker(t *testing.T) {
	t.Parallel()
	h, _ := newMetricsGatewayHandle(t, newMetricsTestConfig())
	for _, s := range scrapeSamples(t, h) {
		if s.name == "llmgateway_provider_breaker_open" {
			t.Errorf("sample %v without discovery or request traffic", s.labels)
		}
	}
}

func TestMetrics_ModelBreakerOpen(t *testing.T) {
	t.Parallel()
	h, gw := newMetricsGatewayHandle(t, newMetricsTestConfig())
	for i := 0; i < requestBreakerFailureThreshold; i++ {
		gw.failoverHealth.recordOutcome("openai", "org/m1", &providerHTTPError{status: http.StatusInternalServerError})
	}
	samples := scrapeSamples(t, h)
	assertSample(t, samples, "llmgateway_model_breaker_open", map[string]string{"provider": "openai", "model": "org/m1"}, "1")
	for _, s := range samples {
		if s.name == "llmgateway_provider_breaker_open" && s.labels["source"] == "request" && s.value != "0" {
			t.Errorf("a model breaker must not show as provider-wide open: %v", s)
		}
	}
}

func TestMetrics_ProviderBreakerOpen_Closed(t *testing.T) {
	t.Parallel()
	h, gw := newMetricsGatewayHandle(t, discoveryMetricsConfig())
	gw.failoverHealth.record("openai", true)
	samples := scrapeSamples(t, h)
	assertBreakerOpen(t, samples, "request", "0")
	assertBreakerOpen(t, samples, "discovery", "0")
}

// healthy() reads true once the cooldown passed; the breaker has not closed yet.
func TestMetrics_ProviderBreakerOpen_RequestStaysOpenAfterCooldown(t *testing.T) {
	t.Parallel()
	h, gw := newMetricsGatewayHandle(t, discoveryMetricsConfig())
	past := time.Now().Add(-time.Hour)
	gw.failoverHealth.nowFn = func() time.Time { return past }
	for i := 0; i < requestBreakerFailureThreshold; i++ {
		gw.failoverHealth.record("openai", false)
	}
	gw.failoverHealth.nowFn = time.Now

	samples := scrapeSamples(t, h)
	assertBreakerOpen(t, samples, "request", "1")
	assertBreakerOpen(t, samples, "discovery", "0")
	assertSample(t, samples, "llmgateway_provider_healthy", map[string]string{"provider": "openai"}, "1")
}

func TestMetrics_ProviderBreakerOpen_ReadsSharedBreakers(t *testing.T) {
	t.Parallel()
	h, gw := newMetricsGatewayHandle(t, discoveryMetricsConfig())
	gw.failoverHealth.share(openSharedBreaker(sharedKindRequest))
	gw.registry.shareBreaker(openSharedBreaker(sharedKindDiscovery))

	samples := scrapeSamples(t, h)
	assertBreakerOpen(t, samples, "request", "1")
	assertBreakerOpen(t, samples, "discovery", "1")
}

func TestMetrics_RouterOutcomesExported(t *testing.T) {
	t.Parallel()
	h, gw := newMetricsGatewayHandle(t, newMetricsTestConfig())
	k := routerOutcomeKey{router: "auto", tier: "low", reason: "score", outcome: routerOutcomeBad}
	gw.routerStats.addOutcome(k)
	gw.routerStats.addOutcome(k)

	assertSample(t, scrapeSamples(t, h), "llmgateway_router_outcomes_total",
		map[string]string{"router": "auto", "tier": "low", "reason": "score", "outcome": "bad"}, "2")
}

// stateMetrics: false restores the previous output, an explicit true matches the default.
func TestMetrics_StateMetricsKey(t *testing.T) {
	t.Parallel()
	families := []string{
		"llmgateway_provider_breaker_open",
		"llmgateway_limit_fail_open_total",
		"llmgateway_limit_store_errors_total",
		"llmgateway_router_outcomes_total",
	}
	for _, on := range []bool{true, false} {
		cfg := discoveryMetricsConfig()
		cfg.Metrics.StateMetrics = &on
		h, gw := newMetricsGatewayHandle(t, cfg)
		gw.routerStats.addOutcome(routerOutcomeKey{router: "auto", tier: "low", reason: "score", outcome: routerOutcomeOK})
		gw.limiter.store = newMemoryStore()

		seen := map[string]bool{}
		for _, s := range scrapeSamples(t, h) {
			seen[s.name] = true
		}
		for _, name := range families {
			if name == "llmgateway_router_outcomes_total" {
				continue // shared counters are read once a store is configured
			}
			if seen[name] != on {
				t.Errorf("stateMetrics=%v: %s present = %v", on, name, seen[name])
			}
		}
		gw.limiter.store = nil
		seen = map[string]bool{}
		for _, s := range scrapeSamples(t, h) {
			seen[s.name] = true
		}
		if got := seen["llmgateway_router_outcomes_total"]; got != on {
			t.Errorf("stateMetrics=%v: router outcomes present = %v", on, got)
		}
	}
}
