package traefikllmgateway

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	poolRouter        = "pool-router"
	embeddingRespBody = `{"object":"list","data":[{"embedding":[0.1]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`
)

// TestSmartBalancedPermConformance mirrors the vectors of formal/Gateway/SmartRouterBalanced.lean.
func TestSmartBalancedPermConformance(t *testing.T) {
	t.Parallel()
	free := []bool{false, false, false}
	tests := []struct {
		name      string
		saturated []bool
		inFlight  []int
		want      []int
		offset    uint64
	}{
		{name: "tie, offset 0 keeps the listed order", saturated: free, inFlight: []int{0, 0, 0}, offset: 0, want: []int{0, 1, 2}},
		{name: "tie, offset 1 rotates by one", saturated: free, inFlight: []int{0, 0, 0}, offset: 1, want: []int{1, 2, 0}},
		{name: "tie, offset wraps at the length", saturated: free, inFlight: []int{0, 0, 0}, offset: 5, want: []int{2, 0, 1}},
		{name: "fewest in flight leads", saturated: free, inFlight: []int{3, 1, 2}, offset: 0, want: []int{1, 2, 0}},
		{name: "equal loads keep the listed order", saturated: free, inFlight: []int{2, 1, 1}, offset: 0, want: []int{1, 2, 0}},
		{name: "equal loads follow the rotation", saturated: free, inFlight: []int{2, 1, 1}, offset: 2, want: []int{2, 1, 0}},
		{name: "a saturated candidate goes last", saturated: []bool{true, false, false}, inFlight: []int{1, 9, 4}, offset: 0, want: []int{2, 1, 0}},
		{name: "all saturated sort by load", saturated: []bool{true, true, true}, inFlight: []int{5, 2, 2}, offset: 1, want: []int{1, 2, 0}},
		{name: "one candidate", saturated: []bool{false}, inFlight: []int{7}, offset: 4, want: []int{0}},
		{name: "no candidate", saturated: nil, inFlight: nil, offset: 3, want: []int{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, smartBalancedPerm(tt.saturated, tt.inFlight, tt.offset))
		})
	}
}

func TestSmartBalancer_OffsetAdvancesOnlyOnUse(t *testing.T) {
	t.Parallel()
	b := newSmartBalancer(2)
	var uses []uint64
	for _, advance := range []bool{false, true, false, true, false, true} {
		off := b.offset(1, advance)
		if advance {
			uses = append(uses, off)
		}
	}
	assert.Equal(t, []uint64{0, 1, 2}, uses, "a read by a plan that starts lower must not skip an offset")
	assert.Equal(t, uint64(0), b.offset(0, false), "each tier has its own counter")
}

func TestInflightTracker(t *testing.T) {
	t.Parallel()
	t.Run("counts per provider and model", func(t *testing.T) {
		t.Parallel()
		tr := newInflightTracker()
		endA1 := tr.begin("alpha", "m")
		endA2 := tr.begin("alpha", "m")
		endB := tr.begin("beta", "m")
		assert.Equal(t, 2, tr.count("alpha", "m"))
		assert.Equal(t, 1, tr.count("beta", "m"))
		assert.Equal(t, 0, tr.count("alpha", "other"))
		endA1()
		endA2()
		endB()
		assert.Equal(t, 0, tr.count("alpha", "m"))
	})
	t.Run("a key is dropped at zero", func(t *testing.T) {
		t.Parallel()
		tr := newInflightTracker()
		end := tr.begin("alpha", "m")
		end()
		assert.Empty(t, tr.counts)
	})
	t.Run("ending twice counts once", func(t *testing.T) {
		t.Parallel()
		tr := newInflightTracker()
		keep := tr.begin("alpha", "m")
		end := tr.begin("alpha", "m")
		end()
		end()
		assert.Equal(t, 1, tr.count("alpha", "m"))
		keep()
	})
	t.Run("a nil tracker counts nothing", func(t *testing.T) {
		t.Parallel()
		var tr *inflightTracker
		assert.Equal(t, 0, tr.count("alpha", "m"))
	})
	t.Run("concurrent requests balance to zero", func(t *testing.T) {
		t.Parallel()
		tr := newInflightTracker()
		var wg sync.WaitGroup
		for i := 0; i < 64; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				tr.begin("alpha", "m")()
			}()
		}
		wg.Wait()
		assert.Equal(t, 0, tr.count("alpha", "m"))
		assert.Empty(t, tr.counts)
	})
}

func TestNewModelRegistry_SmartRouters_BalancedAndModels(t *testing.T) {
	t.Parallel()
	pool := []string{"openai/gpt-mini", "openai/gpt-mid"}
	ten := 10
	tests := []struct {
		mut           func(*SmartRouterConfig)
		name          string
		wantErr       string
		wantSelection string
		wantTierless  bool
	}{
		{name: "balanced on a tiered router", mut: func(rc *SmartRouterConfig) { rc.Selection = "balanced" }, wantSelection: "balanced"},
		{name: "tiered router keeps the ordered default", mut: func(*SmartRouterConfig) {}, wantSelection: "ordered"},
		{name: "models router defaults to balanced", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models = nil, pool }, wantSelection: "balanced", wantTierless: true},
		{name: "models router honours an explicit selection", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.Selection = nil, pool, "ordered" }, wantSelection: "ordered", wantTierless: true},
		{name: "models router accepts adaptive", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.Selection = nil, pool, "adaptive" }, wantSelection: "adaptive", wantTierless: true},
		{name: "tiers and models together", mut: func(rc *SmartRouterConfig) { rc.Models = pool }, wantErr: "set tiers or models, not both"},
		{name: "neither tiers nor models", mut: func(rc *SmartRouterConfig) { rc.Tiers = nil }, wantErr: "needs at least one tier, or models"},
		{name: "models router with hash", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.Selection = nil, pool, "hash" }, wantErr: `selection "hash" needs tiers`},
		{name: "models router with keywordRules", mut: func(rc *SmartRouterConfig) {
			rc.Tiers, rc.Models = nil, pool
			rc.KeywordRules = []SmartRouterKeywordRule{{Tier: "pool", Keywords: []string{"x"}}}
		}, wantErr: "keywordRules needs tiers"},
		{name: "models router with defaultTier", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.DefaultTier = nil, pool, "pool" }, wantErr: "defaultTier needs tiers"},
		{name: "models router with toolsMinTier", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.ToolsMinTier = nil, pool, "pool" }, wantErr: "toolsMinTier needs tiers"},
		{name: "models router with reasoningHints", mut: func(rc *SmartRouterConfig) {
			off := false
			rc.Tiers, rc.Models, rc.ReasoningHints = nil, pool, &off
		}, wantErr: "reasoningHints needs tiers"},
		{name: "models router with askStripTags", mut: func(rc *SmartRouterConfig) {
			rc.Tiers, rc.Models, rc.AskStripTags = nil, pool, []string{"system-reminder"}
		}, wantErr: "askStripTags needs tiers"},
		{name: "models router with maxTokensHints", mut: func(rc *SmartRouterConfig) {
			off := false
			rc.Tiers, rc.Models, rc.MaxTokensHints = nil, pool, &off
		}, wantErr: "maxTokensHints needs tiers"},
		{name: "models router with mathStrict", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.MathStrict = nil, pool, true }, wantErr: "mathStrict needs tiers"},
		{name: "models router with askTextCap", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.AskTextCap = nil, pool, 1024 }, wantErr: "askTextCap needs tiers"},
		{name: "models router with relaxMarkerFloor", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.RelaxMarkerFloor = nil, pool, true }, wantErr: "relaxMarkerFloor needs tiers"},
		{name: "models router with classifier", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.Classifier = nil, pool, "v2" }, wantErr: "classifier needs tiers"},
		{name: "models router with shadowClassifier", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.ShadowClassifier = nil, pool, "v2" }, wantErr: "shadowClassifier needs tiers"},
		{name: "models router with weights", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.Weights = nil, pool, &SmartRouterWeights{} }, wantErr: "weights needs tiers"},
		{name: "models router with shadowWeights", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.ShadowWeights = nil, pool, &SmartRouterWeights{} }, wantErr: "shadowWeights needs tiers"},
		{name: "models router with riskZ", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.RiskZ = nil, pool, &ten }, wantErr: "riskZ needs tiers"},
		{name: "models router with intentTiers", mut: func(rc *SmartRouterConfig) {
			rc.Tiers, rc.Models, rc.IntentTiers = nil, pool, map[string]string{"debug": "pool"}
		}, wantErr: "intentTiers needs tiers"},
		{name: "models router with session", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.Session = nil, pool, &SmartRouterSessionConfig{} }, wantErr: "session needs tiers"},
		{name: "models router with decision", mut: func(rc *SmartRouterConfig) {
			rc.Tiers, rc.Models, rc.Decision = nil, pool, &SmartRouterDecisionConfig{}
		}, wantErr: "decision needs tiers"},
		{name: "models router with calibration", mut: func(rc *SmartRouterConfig) {
			rc.Tiers, rc.Models, rc.Calibration = nil, pool, &SmartRouterCalibrationConfig{}
		}, wantErr: "calibration needs tiers"},
		{name: "models router with downgradeBand", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.DowngradeBand = nil, pool, &ten }, wantErr: "downgradeBand needs tiers"},
		{name: "models router with saturationDowngrade", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.SaturationDowngrade = nil, pool, true }, wantErr: "saturationDowngrade needs tiers"},
		{name: "models router with timeoutFallback", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models, rc.TimeoutFallback = nil, pool, true }, wantErr: "timeoutFallback needs tiers"},
		{name: "models router with a duplicate model", mut: func(rc *SmartRouterConfig) { rc.Tiers, rc.Models = nil, []string{"openai/gpt-mini", "openai/gpt-mini"} }, wantErr: "is listed twice"},
		{name: "unknown selection names balanced", mut: func(rc *SmartRouterConfig) { rc.Selection = "random" }, wantErr: `"balanced"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := smartTestConfig(func(c *Config) { tt.mut(c.SmartRouters["smart/auto"]) })
			reg, err := newSmartTestRegistry(cfg)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			rt := reg.routers["smart/auto"]
			require.NotNil(t, rt)
			assert.Equal(t, tt.wantSelection, rt.selection)
			assert.Equal(t, tt.wantTierless, rt.tierless)
			assert.Equal(t, tt.wantSelection == smartSelectionBalanced, rt.balancer != nil)
			if tt.wantTierless {
				require.Len(t, rt.tiers, 1)
				assert.Equal(t, smartTierlessName, rt.tiers[0].name)
				assert.Equal(t, pool, rt.tiers[0].models)
			}
		})
	}
}

func balancedTwoTiers(c *Config) {
	twoTiers(c, "a1", "b1")
	c.SmartRouters[routerName].Selection = smartSelectionBalanced
}

func planLeader(t *testing.T, gw *Gateway, rt *smartRouter, req map[string]any) string {
	t.Helper()
	return planOf(t, gw, rt, req).entries[0].cand.canonical
}

func TestPlanSmartRouter_BalancedRotatesOnTies(t *testing.T) {
	gw, rt := planTestGateway(t, balancedTwoTiers)
	var leaders []string
	for i := 0; i < 4; i++ {
		leaders = append(leaders, planLeader(t, gw, rt, userReq("hi")))
	}
	assert.Equal(t, []string{"alpha/a1", "beta/b1", "alpha/a1", "beta/b1"}, leaders)
}

func TestPlanSmartRouter_BalancedKeepsTheWholeTier(t *testing.T) {
	gw, rt := planTestGateway(t, balancedTwoTiers)
	for i := 0; i < 2; i++ {
		plan := planOf(t, gw, rt, userReq("hi"))
		require.Len(t, plan.entries, 3)
		assert.ElementsMatch(t, []string{"alpha/a1", "beta/b1"}, []string{plan.entries[0].cand.canonical, plan.entries[1].cand.canonical})
		assert.Equal(t, "gamma/c1", plan.entries[2].cand.canonical, "balancing never moves a candidate to another tier")
	}
}

func TestPlanSmartRouter_BalancedLowerStartDoesNotAdvanceHigherTier(t *testing.T) {
	gw, rt := planTestGateway(t, func(c *Config) {
		rc := c.SmartRouters[routerName]
		rc.Selection = smartSelectionBalanced
		rc.Tiers = []SmartRouterTier{
			{Name: "t0", MinScore: 0, Models: []string{"c1"}},
			{Name: "t1", MinScore: 300, Models: []string{"a1", "b1"}},
		}
		rc.KeywordRules = []SmartRouterKeywordRule{{Tier: "t1", Keywords: []string{routerKeyword}}}
	})
	var leaders []string
	for i := 0; i < 4; i++ {
		low := planOf(t, gw, rt, userReq("hi"))
		require.Equal(t, "gamma/c1", low.entries[0].cand.canonical)
		leaders = append(leaders, planLeader(t, gw, rt, userReq(routerKeyword)))
	}
	assert.Equal(t, []string{"alpha/a1", "beta/b1", "alpha/a1", "beta/b1"}, leaders,
		"a plan that starts at t0 reads t1's counter and must leave it")
}

func TestPlanSmartRouter_BalancedPrefersFewestInFlight(t *testing.T) {
	gw, rt := planTestGateway(t, balancedTwoTiers)
	require.NotNil(t, gw.inflight, "a balanced router turns the in-flight tracker on")
	end := gw.inflight.begin("alpha", "a1")
	for i := 0; i < 3; i++ {
		assert.Equal(t, "beta/b1", planLeader(t, gw, rt, userReq("hi")), "request %d", i)
	}
	end()
	endB1 := gw.inflight.begin("beta", "b1")
	endB2 := gw.inflight.begin("beta", "b1")
	endA := gw.inflight.begin("alpha", "a1")
	assert.Equal(t, "alpha/a1", planLeader(t, gw, rt, userReq("hi")))
	endB1()
	endB2()
	endA()
}

func TestGateway_InflightTrackerOnlyWithBalancedRouter(t *testing.T) {
	gw, _ := planTestGateway(t, nil)
	assert.Nil(t, gw.inflight, "no balanced router: no tracker, nothing counted")
}

// poolConfig declares a router with models over alpha/a1 and beta/b1.
func poolConfig(alpha, beta, gamma *routerBackend) *Config {
	cfg := routerTestConfig(alpha, beta, gamma, threeTiers())
	cfg.SmartRouters[poolRouter] = &SmartRouterConfig{Models: []string{"a1", "b1"}}
	return cfg
}

func TestRouter_ModelsRouterBalancesEmbeddings(t *testing.T) {
	a := newRouterBackend(200, embeddingRespBody)
	b := newRouterBackend(200, embeddingRespBody)
	c := newRouterBackend(200, embeddingRespBody)
	t.Cleanup(func() { closeBackends(a, b, c) })
	h, _ := buildRouterGateway(t, poolConfig(a, b, c))

	for i := 0; i < 4; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, "/v1/embeddings", "sk-alice", map[string]any{"model": poolRouter, "input": "hi"}))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, smartTierlessName, rec.Header().Get(headerRouterTier))
	}
	assert.Equal(t, [3]int64{2, 2, 0}, [3]int64{a.count(), b.count(), c.count()}, "idle backends take turns")
}

func TestRouter_ModelsRouterBalancesChat(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := newRouterBackend(200, successRespBody)
	c := newRouterBackend(200, successRespBody)
	t.Cleanup(func() { closeBackends(a, b, c) })
	h, _ := buildRouterGateway(t, poolConfig(a, b, c))

	for i := 0; i < 4; i++ {
		rec := routerChat(t, h, poolRouter, routerKeyword+" prove this theorem step by step", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	assert.Equal(t, [3]int64{2, 2, 0}, [3]int64{a.count(), b.count(), c.count()})
}

func TestRouter_ModelsRouterFailsOverInsidePool(t *testing.T) {
	a := newRouterBackend(503, routerFail)
	b := newRouterBackend(200, embeddingRespBody)
	c := newRouterBackend(200, embeddingRespBody)
	t.Cleanup(func() { closeBackends(a, b, c) })
	h, _ := buildRouterGateway(t, poolConfig(a, b, c))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, "/v1/embeddings", "sk-alice", map[string]any{"model": poolRouter, "input": "hi"}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "beta/b1", rec.Header().Get(headerRoutedModel))
	assert.Equal(t, [3]int64{1, 1, 0}, [3]int64{a.count(), b.count(), c.count()})
}

// holdBackend answers only after release closes; entered receives one value per request that arrived.
func holdBackend(t *testing.T, body string) (srv *httptest.Server, entered chan struct{}, release chan struct{}) {
	t.Helper()
	entered = make(chan struct{}, 8)
	release = make(chan struct{})
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	return srv, entered, release
}

func TestRouter_BalancedAvoidsTheBusyBackend(t *testing.T) {
	slow, entered, release := holdBackend(t, successRespBody)
	b := newRouterBackend(200, successRespBody)
	c := newRouterBackend(200, successRespBody)
	a := &routerBackend{srv: slow}
	h, gw := buildRouterGateway(t, poolConfig(a, b, c))

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice",
			map[string]any{"model": poolRouter, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}))
		assert.Equal(t, http.StatusOK, rec.Code)
	}()
	t.Cleanup(func() {
		close(release)
		wg.Wait()
		closeBackends(a, b, c)
	})
	<-entered
	require.Equal(t, 1, gw.inflight.count("alpha", "a1"))

	for i := 0; i < 4; i++ {
		rec := routerChat(t, h, poolRouter, "hi", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, "beta/b1", rec.Header().Get(headerRoutedModel), "request %d must skip the backend that holds a request", i)
	}
	assert.Equal(t, int64(4), b.count())
}

func TestRouter_ModelsRouterBalancesMessages(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := newRouterBackend(200, successRespBody)
	c := newRouterBackend(200, successRespBody)
	t.Cleanup(func() { closeBackends(a, b, c) })
	h, _ := buildRouterGateway(t, poolConfig(a, b, c))

	for i := 0; i < 2; i++ {
		body := map[string]any{"model": poolRouter, "max_tokens": 50, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, newMessagesRequest(t, body, "x-api-key", "sk-alice"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, smartTierlessName, rec.Header().Get(headerRouterTier))
	}
	assert.Equal(t, [3]int64{1, 1, 0}, [3]int64{a.count(), b.count(), c.count()})
}

func TestRouter_BalancedSaturatedProviderGoesLast(t *testing.T) {
	gw, rt := planTestGateway(t, func(c *Config) {
		balancedTwoTiers(c)
		c.ConcurrencyAutodetect = true
		c.MaxConcurrency = 1
	})
	end := gw.concurrency.begin("alpha")
	t.Cleanup(end)
	for i := 0; i < 3; i++ {
		assert.Equal(t, "beta/b1", planLeader(t, gw, rt, userReq("hi")), "request %d", i)
	}
}
