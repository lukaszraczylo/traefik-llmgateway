package traefikllmgateway

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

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
