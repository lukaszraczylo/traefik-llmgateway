package traefikllmgateway

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func smartTestTiers() []SmartRouterTier {
	return []SmartRouterTier{
		{Name: "cheap", MinScore: 0, Models: []string{"openai/gpt-mini"}},
		{Name: "mid", MinScore: 300, Models: []string{"openai/gpt-mid"}},
		{Name: "top", MinScore: 600, Models: []string{"openai/gpt-top", "openai/gpt-top2"}},
	}
}

func smartTestConfig(mut func(*Config)) *Config {
	cfg := &Config{
		Providers: map[string]*ProviderConfig{
			"openai": {Models: []string{"gpt-mini", "gpt-mid", "gpt-top", "gpt-top2"}},
		},
		SmartRouters: map[string]*SmartRouterConfig{
			"smart/auto": {Tiers: smartTestTiers()},
		},
	}
	if mut != nil {
		mut(cfg)
	}
	return cfg
}

func newSmartTestRegistry(cfg *Config) (*modelRegistry, error) {
	adapters := map[string]providerAdapter{"openai": newFakeAdapter("openai")}
	return newModelRegistry(adapters, cfg, func(string, ...any) {})
}

func TestNewModelRegistry_SmartRouters_Validation(t *testing.T) {
	t.Parallel()
	one := 1
	tests := []struct {
		name    string
		mut     func(*Config)
		wantErr string
	}{
		{name: "valid router", mut: nil},
		{name: "no routers", mut: func(c *Config) { c.SmartRouters = nil }},
		{
			name:    "nil router entry",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"] = nil },
			wantErr: "must not be nil",
		},
		{
			name: "name collides with provider prefix",
			mut: func(c *Config) {
				c.SmartRouters["openai/auto"] = &SmartRouterConfig{Tiers: []SmartRouterTier{{Name: "a", Models: []string{"x"}}}}
			},
			wantErr: "names a configured provider",
		},
		{
			name: "name collides with explicit model",
			mut: func(c *Config) {
				c.SmartRouters["gpt-mini"] = &SmartRouterConfig{Tiers: []SmartRouterTier{{Name: "a", Models: []string{"x"}}}}
			},
			wantErr: "explicitly configured model",
		},
		{
			name: "name collides with alias key",
			mut: func(c *Config) {
				c.ModelAliases = map[string]string{"smart/auto": "openai/gpt-mini"}
			},
			wantErr: "modelAliases key",
		},
		{
			name: "alias targeting a router",
			mut: func(c *Config) {
				c.ModelAliases = map[string]string{"my-alias": "smart/auto"}
			},
			wantErr: "smart router",
		},
		{
			name: "router targeting a router",
			mut: func(c *Config) {
				c.SmartRouters["other"] = &SmartRouterConfig{Tiers: []SmartRouterTier{{Name: "a", Models: []string{"smart/auto"}}}}
			},
			wantErr: "itself a router",
		},
		{
			name: "router targeting an alias is allowed",
			mut: func(c *Config) {
				c.ModelAliases = map[string]string{"my-alias": "openai/gpt-mini"}
				c.SmartRouters["smart/auto"].Tiers[0].Models = []string{"my-alias"}
			},
		},
		{
			name:    "invalid router name",
			mut:     func(c *Config) { c.SmartRouters["bad\x01name"] = &SmartRouterConfig{} },
			wantErr: "invalid",
		},
		{
			name:    "no tiers",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].Tiers = nil },
			wantErr: "at least one tier",
		},
		{
			name:    "empty tier models",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].Tiers[1].Models = nil },
			wantErr: "has no models",
		},
		{
			name:    "empty tier name",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].Tiers[1].Name = "" },
			wantErr: "invalid name",
		},
		{
			name:    "duplicate tier name",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].Tiers[1].Name = "cheap" },
			wantErr: "duplicate tier name",
		},
		{
			name:    "first tier minScore not zero",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].Tiers[0].MinScore = 10 },
			wantErr: "must have minScore 0",
		},
		{
			name:    "equal minScore",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].Tiers[1].MinScore = 0 },
			wantErr: "greater than the previous",
		},
		{
			name:    "descending minScore",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].Tiers[2].MinScore = 200 },
			wantErr: "greater than the previous",
		},
		{
			name:    "minScore above 1000",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].Tiers[2].MinScore = 1001 },
			wantErr: "between 0 and 1000",
		},
		{
			name:    "negative minScore",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].Tiers[2].MinScore = -1 },
			wantErr: "between 0 and 1000",
		},
		{
			name:    "minScore exactly 1000",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].Tiers[2].MinScore = 1000 },
			wantErr: "",
		},
		{
			name:    "duplicate target across tiers",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].Tiers[2].Models = []string{"openai/gpt-mini"} },
			wantErr: "tiers must be disjoint",
		},
		{
			name: "duplicate target within a tier",
			mut: func(c *Config) {
				c.SmartRouters["smart/auto"].Tiers[2].Models = []string{"openai/gpt-top", "openai/gpt-top"}
			},
			wantErr: "tiers must be disjoint",
		},
		{
			name:    "unknown defaultTier",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].DefaultTier = "nope" },
			wantErr: "defaultTier",
		},
		{
			name:    "known defaultTier",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].DefaultTier = "mid" },
			wantErr: "",
		},
		{
			name:    "unknown toolsMinTier",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].ToolsMinTier = "nope" },
			wantErr: "toolsMinTier",
		},
		{
			name:    "known toolsMinTier",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].ToolsMinTier = "mid" },
			wantErr: "",
		},
		{
			name: "unknown rule tier",
			mut: func(c *Config) {
				c.SmartRouters["smart/auto"].KeywordRules = []SmartRouterKeywordRule{{Tier: "nope", Keywords: []string{"x"}}}
			},
			wantErr: "keywordRules[0] tier",
		},
		{
			name: "rule without keywords",
			mut: func(c *Config) {
				c.SmartRouters["smart/auto"].KeywordRules = []SmartRouterKeywordRule{{Tier: "top"}}
			},
			wantErr: "no keywords",
		},
		{
			name: "blank keyword",
			mut: func(c *Config) {
				c.SmartRouters["smart/auto"].KeywordRules = []SmartRouterKeywordRule{{Tier: "top", Keywords: []string{"  "}}}
			},
			wantErr: "empty keyword",
		},
		{
			name: "too many keywords",
			mut: func(c *Config) {
				kws := make([]string, maxSmartKeywords+1)
				for i := range kws {
					kws[i] = "kw" + strings.Repeat("x", i)
				}
				c.SmartRouters["smart/auto"].KeywordRules = []SmartRouterKeywordRule{{Tier: "top", Keywords: kws}}
			},
			wantErr: "more than 64 keywords",
		},
		{
			name:    "unknown selection",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].Selection = "random" },
			wantErr: "selection",
		},
		{
			name:    "negative maxAttempts",
			mut:     func(c *Config) { c.SmartRouters["smart/auto"].MaxAttempts = -1 },
			wantErr: "maxAttempts",
		},
		{
			name: "weight out of range",
			mut: func(c *Config) {
				bad := 1001
				c.SmartRouters["smart/auto"].Weights = &SmartRouterWeights{Code: &bad}
			},
			wantErr: "weight \"code\"",
		},
		{
			name: "valid weight",
			mut: func(c *Config) {
				c.SmartRouters["smart/auto"].Weights = &SmartRouterWeights{Code: &one}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := newSmartTestRegistry(smartTestConfig(tt.mut))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("want error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want it to contain %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestValidateSmartRouters_AppliesDefaultsAndLowercasesKeywords(t *testing.T) {
	t.Parallel()
	cfg := smartTestConfig(func(c *Config) {
		c.SmartRouters["smart/auto"].KeywordRules = []SmartRouterKeywordRule{{Tier: "top", Keywords: []string{" Kubernetes ", "SQL"}}}
	})
	reg, err := newSmartTestRegistry(cfg)
	if err != nil {
		t.Fatalf("newModelRegistry: %v", err)
	}
	rt := reg.routers["smart/auto"]
	if rt == nil {
		t.Fatal("router smart/auto not compiled")
	}
	if rt.selection != smartSelectionOrdered || rt.maxAttempts != defaultSmartMaxAttempts || !rt.contextEscalation || rt.defaultRank != 0 {
		t.Errorf("defaults not applied: %+v", rt)
	}
	if rt.weights.code != defaultSmartWeightCode || rt.weights.simple != defaultSmartWeightSimple {
		t.Errorf("default weights not applied: %+v", rt.weights)
	}
	if len(rt.rules) != 1 || rt.rules[0].rank != 2 || rt.rules[0].keywords[0] != "kubernetes" || rt.rules[0].keywords[1] != "sql" {
		t.Errorf("rules = %+v, want one rule at rank 2 with lowercased trimmed keywords", rt.rules)
	}
	if len(rt.tiers) != 3 || rt.tiers[2].minScore != 600 || len(rt.tiers[2].models) != 2 {
		t.Errorf("tiers = %+v", rt.tiers)
	}
}

func TestValidateSmartRouters_ExplicitOverridesWin(t *testing.T) {
	t.Parallel()
	off := false
	zero := 0
	cfg := smartTestConfig(func(c *Config) {
		rc := c.SmartRouters["smart/auto"]
		rc.ContextEscalation = &off
		rc.MaxAttempts = 2
		rc.Selection = smartSelectionHash
		rc.DefaultTier = "mid"
		rc.Weights = &SmartRouterWeights{Code: &zero}
	})
	reg, err := newSmartTestRegistry(cfg)
	if err != nil {
		t.Fatalf("newModelRegistry: %v", err)
	}
	rt := reg.routers["smart/auto"]
	if rt.contextEscalation || rt.maxAttempts != 2 || rt.selection != smartSelectionHash || rt.defaultRank != 1 || rt.weights.code != 0 {
		t.Errorf("overrides not honoured: %+v", rt)
	}
}

// downgradeAsk scores 151 under the default weights: it sits 51 points above a tier that starts at 100.
const downgradeAsk = "write a function in python that reverses a linked list and explain the complexity"

// downgradeGateway builds three tiers (t0 a1/alpha, t1 b1/beta, t2 c1/gamma) at minScore 0/100/400
// with the downgrade on and every provider limited to one request.
func downgradeGateway(t *testing.T, mut func(*Config)) (*Gateway, *smartRouter) {
	t.Helper()
	gw, rt := planTestGateway(t, func(c *Config) {
		rc := c.SmartRouters[routerName]
		rc.KeywordRules = nil
		rc.SaturationDowngrade = true
		rc.Tiers = []SmartRouterTier{
			{Name: "t0", MinScore: 0, Models: []string{"a1"}},
			{Name: "t1", MinScore: 100, Models: []string{"b1"}},
			{Name: "t2", MinScore: 400, Models: []string{"c1"}},
		}
		if mut != nil {
			mut(c)
		}
	})
	gw.concurrency = newConcurrencyLearner(1)
	return gw, rt
}

func saturate(t *testing.T, gw *Gateway, providers ...string) {
	t.Helper()
	for _, p := range providers {
		end := gw.concurrency.begin(p)
		t.Cleanup(end)
	}
}

func planTiers(p *routerPlan) []string {
	out := make([]string, 0, len(p.entries))
	for _, e := range p.entries {
		out = append(out, e.tier)
	}
	return out
}

func TestDowngradeOneTier(t *testing.T) {
	gw, rt := downgradeGateway(t, nil)
	cls := classifySmart(rt, userReq(downgradeAsk), cacheEndpointChat)
	require.Equal(t, 1, cls.rank, "the ask classifies to t1")
	require.Equal(t, 151, cls.score)

	free := planOf(t, gw, rt, userReq(downgradeAsk))
	assert.Equal(t, "t1", free.startTier, "no saturation, no downgrade")
	assert.Equal(t, smartReasonScore, free.reason)
	assert.Empty(t, free.downgradedFrom)

	saturate(t, gw, "beta")
	plan := planOf(t, gw, rt, userReq(downgradeAsk))
	assert.Equal(t, "t0", plan.startTier)
	assert.Equal(t, smartReasonSaturated, plan.reason)
	assert.Equal(t, "t1", plan.downgradedFrom)

	saturate(t, gw, "alpha")
	plan = planOf(t, gw, rt, userReq(downgradeAsk))
	assert.Equal(t, "t0", plan.startTier, "a saturated lower tier does not stop the downgrade, and it never goes two tiers down")
	assert.Equal(t, "t1", plan.downgradedFrom)

	gw3, rt3 := downgradeGateway(t, func(c *Config) {
		c.SmartRouters[routerName].Tiers[2].MinScore = 150
	})
	saturate(t, gw3, "gamma")
	top := planOf(t, gw3, rt3, userReq(downgradeAsk))
	assert.Equal(t, "t1", top.startTier, "from the top tier the request lands one tier down, not at the bottom")
	assert.Equal(t, "t2", top.downgradedFrom)
}

func TestDowngradeNeedsEverythingSaturated(t *testing.T) {
	gw, rt := downgradeGateway(t, func(c *Config) {
		c.SmartRouters[routerName].Tiers[1].Models = []string{"b1", "a2"}
	})
	saturate(t, gw, "beta")
	plan := planOf(t, gw, rt, userReq(downgradeAsk))
	assert.Equal(t, "t1", plan.startTier, "a2 on alpha still has room")
	saturate(t, gw, "alpha")
	plan = planOf(t, gw, rt, userReq(downgradeAsk))
	assert.Equal(t, "t0", plan.startTier)

	assert.False(t, smartAllSaturated(nil, nil))
	assert.False(t, smartAllSaturated([]int{2, 1}, []int{2, 2}))
	assert.False(t, smartAllSaturated([]int{5}, []int{0}), "an unknown limit is never saturated")
	assert.True(t, smartAllSaturated([]int{2, 3}, []int{2, 2}))
	assert.False(t, smartAllSaturated([]int{2}, []int{2, 2}))
}

func TestDowngradeNeedsFittingLowerTier(t *testing.T) {
	gw, rt := downgradeGateway(t, func(c *Config) {
		c.ModelMeta = map[string]*ModelMetaConfig{"a1": {ContextTokens: 5}}
	})
	saturate(t, gw, "beta")
	plan := planOf(t, gw, rt, userReq(downgradeAsk))
	assert.Equal(t, "t1", plan.startTier, "the lower tier cannot hold the prompt, so the request stays")
	assert.Equal(t, smartReasonScore, plan.reason)
	assert.Empty(t, plan.downgradedFrom)
}

func TestDowngradeOnlyScoreReason(t *testing.T) {
	gw, rt := downgradeGateway(t, func(c *Config) {
		c.SmartRouters[routerName].KeywordRules = []SmartRouterKeywordRule{{Tier: "t1", Keywords: []string{"linked list"}}}
	})
	saturate(t, gw, "beta", "gamma")
	plan := planOf(t, gw, rt, userReq(downgradeAsk))
	assert.Equal(t, "t1", plan.startTier, "a keyword that names the tier is a floor")
	assert.Equal(t, smartReasonScore, plan.reason, "the score already reached the keyword's tier")
	assert.Empty(t, plan.downgradedFrom)

	rt.rules[0].rank = 2
	plan = planOf(t, gw, rt, userReq(downgradeAsk))
	assert.Equal(t, "t2", plan.startTier)
	assert.Equal(t, smartReasonKeyword, plan.reason)
	assert.Empty(t, plan.downgradedFrom)

	rt.rules = nil
	floor := map[string]any{"reasoning_effort": "high", "messages": []any{map[string]any{"role": "user", "content": downgradeAsk}}}
	plan = planOf(t, gw, rt, floor)
	assert.Equal(t, "t2", plan.startTier)
	assert.Equal(t, smartReasonFloor, plan.reason)
	assert.Empty(t, plan.downgradedFrom)

	empty := map[string]any{"messages": []any{map[string]any{"role": "system", "content": "be brief"}}}
	rt.defaultRank = 1
	plan = planOf(t, gw, rt, empty)
	assert.Equal(t, smartReasonDefault, plan.reason)
	assert.Equal(t, "t1", plan.startTier)
	assert.Empty(t, plan.downgradedFrom, "the default tier is not a score decision")
}

func TestDowngradeNotWithSessionReasons(t *testing.T) {
	gw, rt, _ := sessionGateway(t, func(c *SmartRouterConfig) { c.SaturationDowngrade = true })
	gw.concurrency = newConcurrencyLearner(1)
	first := planOf(t, gw, rt, sessionReq("u1", routerKeyword))
	require.Equal(t, "t2", first.startTier)
	saturate(t, gw, "gamma", "beta", "alpha")
	second := planOf(t, gw, rt, sessionReq("u1", routerKeyword, "thanks"))
	assert.Equal(t, smartReasonSession, second.reason)
	assert.Equal(t, "t2", second.startTier, "a session pin is never lowered")
	assert.Empty(t, second.downgradedFrom)
}

func TestDowngradeRespectsFloors(t *testing.T) {
	gw, rt := downgradeGateway(t, func(c *Config) { c.SmartRouters[routerName].ToolsMinTier = "t1" })
	saturate(t, gw, "beta")
	withTools := map[string]any{
		"tools":    []any{map[string]any{"type": "function", "function": map[string]any{"name": "f"}}},
		"messages": []any{map[string]any{"role": "user", "content": downgradeAsk}},
	}
	plan := planOf(t, gw, rt, withTools)
	assert.Equal(t, "t1", plan.startTier, "toolsMinTier is a floor the downgrade cannot cross")
	assert.Empty(t, plan.downgradedFrom)
	plain := planOf(t, gw, rt, userReq(downgradeAsk))
	assert.Equal(t, "t0", plain.startTier, "the same ask without tools has no floor")

	gwK, rtK := downgradeGateway(t, func(c *Config) {
		c.SmartRouters[routerName].KeywordRules = []SmartRouterKeywordRule{{Tier: "t1", Keywords: []string{"reverses"}}}
	})
	saturate(t, gwK, "beta")
	assert.Equal(t, "t1", planOf(t, gwK, rtK, userReq(downgradeAsk)).startTier, "a keyword floor at the tier holds even when the score gives the same tier")

	gwB, rtB := downgradeGateway(t, func(c *Config) { v := 50; c.SmartRouters[routerName].DowngradeBand = &v })
	saturate(t, gwB, "beta")
	assert.Equal(t, "t1", planOf(t, gwB, rtB, userReq(downgradeAsk)).startTier, "151 is not below 100 + 50")
	rtB.downgradeBand = 51
	assert.Equal(t, "t1", planOf(t, gwB, rtB, userReq(downgradeAsk)).startTier, "the band is exclusive: 151 is not below 100 + 51")
	rtB.downgradeBand = 52
	assert.Equal(t, "t0", planOf(t, gwB, rtB, userReq(downgradeAsk)).startTier, "151 is below 100 + 52")
}

func TestDowngradeKeepsEscalation(t *testing.T) {
	gw, rt := downgradeGateway(t, nil)
	saturate(t, gw, "beta")
	plan := planOf(t, gw, rt, userReq(downgradeAsk))
	assert.Equal(t, []string{"t0", "t1", "t2"}, planTiers(plan), "the classified and higher tiers stay in the plan")
	assert.Equal(t, "beta/b1", plan.entries[1].cand.canonical)
}

func TestDowngradeOffIsIdentical(t *testing.T) {
	gw, rt := downgradeGateway(t, func(c *Config) { c.SmartRouters[routerName].SaturationDowngrade = false })
	saturate(t, gw, "beta", "alpha", "gamma")
	plan := planOf(t, gw, rt, userReq(downgradeAsk))
	assert.Equal(t, "t1", plan.startTier)
	assert.Equal(t, smartReasonScore, plan.reason)
	assert.Empty(t, plan.downgradedFrom)
	h := http.Header{}
	setRouterHeaders(h, plan, 0)
	assert.Empty(t, h.Values(headerRouterDowngraded))

	gwNoConc, rtNoConc := downgradeGateway(t, nil)
	gwNoConc.concurrency = nil
	assert.Equal(t, "t1", planOf(t, gwNoConc, rtNoConc, userReq(downgradeAsk)).startTier, "without concurrency tracking nothing is saturated")
}

func TestDowngradeHeaderAndCounter(t *testing.T) {
	a := newRouterBackend(200, successRespBody)
	b := newRouterBackend(200, successRespBody)
	c := newRouterBackend(200, successRespBody)
	t.Cleanup(func() { closeBackends(a, b, c) })
	cfg := routerMetricsConfig(a, b, c)
	rc := cfg.SmartRouters[routerName]
	rc.KeywordRules = nil
	rc.SaturationDowngrade = true
	rc.Tiers = []SmartRouterTier{
		{Name: "t0", MinScore: 0, Models: []string{"a1"}},
		{Name: "t1", MinScore: 100, Models: []string{"b1"}},
		{Name: "t2", MinScore: 400, Models: []string{"c1"}},
	}
	h, gw := buildRouterGateway(t, cfg)
	gw.concurrency = newConcurrencyLearner(1)
	saturate(t, gw, "beta")

	rec := routerChat(t, h, routerName, downgradeAsk, nil)
	require.Equal(t, 200, rec.Code)
	assert.Equal(t, "t0", rec.Header().Get(headerRouterTier))
	assert.Equal(t, "t1", rec.Header().Get(headerRouterDowngraded))
	assert.EqualValues(t, 1, a.count())
	assert.EqualValues(t, 0, b.count())
	reqs, _ := gw.routerStats.snapshot()
	assert.EqualValues(t, 1, reqs[routerRequestKey{router: routerName, tier: "t0", reason: smartReasonSaturated}])
	assert.EqualValues(t, 0, reqs[routerRequestKey{router: routerName, tier: "t0", reason: smartReasonScore}])

	views := gw.buildAdminRouterViews()
	require.Len(t, views, 1)
	assert.True(t, views[0].SaturationDowngrade)
	assert.Equal(t, defaultSmartDowngradeBand, views[0].DowngradeBand)
	assert.EqualValues(t, 1, views[0].Downgraded)

	// An escalation back to the classified tier drops the header: the request is no longer downgraded.
	a2 := newRouterBackend(500, routerFail)
	b2 := newRouterBackend(200, successRespBody)
	c2 := newRouterBackend(200, successRespBody)
	t.Cleanup(func() { closeBackends(a2, b2, c2) })
	cfg2 := routerMetricsConfig(a2, b2, c2)
	rc2 := cfg2.SmartRouters[routerName]
	rc2.KeywordRules = nil
	rc2.SaturationDowngrade = true
	rc2.Tiers = rc.Tiers
	h2, gw2 := buildRouterGateway(t, cfg2)
	gw2.concurrency = newConcurrencyLearner(1)
	saturate(t, gw2, "beta")
	rec2 := routerChat(t, h2, routerName, downgradeAsk, nil)
	require.Equal(t, 200, rec2.Code)
	assert.Equal(t, "t1", rec2.Header().Get(headerRouterTier), "the failed t0 attempt escalated to the classified tier")
	assert.Empty(t, rec2.Header().Values(headerRouterDowngraded))
	assert.EqualValues(t, 1, a2.count())
	assert.EqualValues(t, 1, b2.count())
}

func TestDowngradeConfigValidation(t *testing.T) {
	t.Parallel()
	one := []SmartRouterTier{{Name: "a", Models: []string{"p/a"}}}
	_, err := compileSmartRouter("r", &SmartRouterConfig{SaturationDowngrade: true, Tiers: one}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "two tiers")
	_, err = compileSmartRouter("r", &SmartRouterConfig{Tiers: one}, nil)
	require.NoError(t, err, "a single tier without the downgrade is fine")
	for _, band := range []int{-1, 301} {
		v := band
		_, err = compileSmartRouter("r", &SmartRouterConfig{DowngradeBand: &v, Tiers: one}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "downgradeBand")
	}
	zero := 0
	rt, err := compileSmartRouter("r", &SmartRouterConfig{DowngradeBand: &zero, Tiers: one}, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, rt.downgradeBand)
	rt, err = compileSmartRouter("r", &SmartRouterConfig{Tiers: one}, nil)
	require.NoError(t, err)
	assert.Equal(t, 100, rt.downgradeBand)
	assert.False(t, rt.satDowngrade)
}

func TestRouterReasonNamesIncludeSaturated(t *testing.T) {
	t.Parallel()
	assert.Equal(t, smartReasonSaturated, routerReasonNames[routerReasonsMax-2])
	assert.Equal(t, smartReasonScore, routerReasonNames[0])
}

func TestDowngradeNeverStartsBelowSessionPin(t *testing.T) {
	gw, rt, _ := sessionGateway(t, func(c *SmartRouterConfig) {
		c.KeywordRules = nil
		c.SaturationDowngrade = true
		band := 150
		c.DowngradeBand = &band
		c.Tiers = []SmartRouterTier{
			{Name: "t0", MinScore: 0, Models: []string{"a1"}},
			{Name: "t1", MinScore: 200, Models: []string{"b1"}},
			{Name: "t2", MinScore: 400, Models: []string{"c1"}},
		}
	})
	gw.concurrency = newConcurrencyLearner(1)
	first := planOf(t, gw, rt, sessionReq("u1", downgradeAsk))
	require.Equal(t, "t1", first.startTier)
	require.Equal(t, 1, onlySession(t, gw).pin)

	saturate(t, gw, "beta")
	second := planOf(t, gw, rt, sessionReq("u1", "an earlier question", downgradeAsk))
	assert.Equal(t, "t1", second.startTier, "the session pin is a floor the downgrade cannot cross")
	assert.Empty(t, second.downgradedFrom)
}

func routerListEntry(t *testing.T, cfg *Config, name string) map[string]any {
	t.Helper()
	adapters := map[string]providerAdapter{"openai": newFakeAdapter("openai")}
	reg, err := newModelRegistry(adapters, cfg, func(string, ...any) {})
	require.NoError(t, err)
	for _, entry := range reg.listFor(allowAllGroup()) {
		if entry["id"] == name {
			return entry
		}
	}
	t.Fatalf("listFor has no %q entry", name)
	return nil
}

func TestModelRegistry_ListFor_RouterAdvertisesTargetContext(t *testing.T) {
	t.Parallel()
	tiers := []SmartRouterTier{
		{Name: "low", Models: []string{"openai/big"}},
		{Name: "high", MinScore: 500, Models: []string{"openai/small", "openai/nometa", "openai/missing"}},
	}
	cases := []struct {
		name    string
		meta    map[string]*ModelMetaConfig
		aliases map[string]string
		tiers   []SmartRouterTier
		want    int
		known   bool
		escOff  bool
	}{
		{
			name:  "escalation on advertises the maximum, unknown and unresolved targets ignored",
			meta:  map[string]*ModelMetaConfig{"big": {ContextTokens: 200000}, "small": {ContextTokens: 32000}},
			tiers: tiers,
			want:  200000, known: true,
		},
		{
			name:  "escalation off advertises the minimum",
			meta:  map[string]*ModelMetaConfig{"big": {ContextTokens: 200000}, "small": {ContextTokens: 32000}},
			tiers: tiers, escOff: true,
			want: 32000, known: true,
		},
		{
			name:  "router-level modelMeta override wins with escalation on",
			meta:  map[string]*ModelMetaConfig{"big": {ContextTokens: 200000}, "small": {ContextTokens: 32000}, "smart": {ContextTokens: 16000}},
			tiers: tiers,
			want:  16000, known: true,
		},
		{
			name:  "router-level modelMeta override wins with escalation off",
			meta:  map[string]*ModelMetaConfig{"big": {ContextTokens: 200000}, "small": {ContextTokens: 32000}, "smart": {ContextTokens: 16000}},
			tiers: tiers, escOff: true,
			want: 16000, known: true,
		},
		{
			name:    "alias target uses its own alias-level metadata",
			meta:    map[string]*ModelMetaConfig{"big": {ContextTokens: 200000}, "tiny": {ContextTokens: 8000}},
			aliases: map[string]string{"tiny": "openai/big"},
			tiers:   []SmartRouterTier{{Name: "low", Models: []string{"openai/big", "tiny"}}},
			escOff:  true,
			want:    8000, known: true,
		},
		{
			name:  "no target with a known context omits the field",
			tiers: []SmartRouterTier{{Name: "low", Models: []string{"openai/nometa"}}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := &Config{
				Providers:    map[string]*ProviderConfig{"openai": {Models: []string{"big", "small", "nometa"}}},
				ModelMeta:    tc.meta,
				ModelAliases: tc.aliases,
				SmartRouters: map[string]*SmartRouterConfig{"smart": {Tiers: tc.tiers}},
			}
			if tc.escOff {
				off := false
				cfg.SmartRouters["smart"].ContextEscalation = &off
			}
			entry := routerListEntry(t, cfg, "smart")
			if !tc.known {
				for _, k := range []string{"context_window", "context_length", "max_model_len", "max_context_length"} {
					_, present := entry[k]
					assert.False(t, present, "%s must be omitted", k)
				}
				return
			}
			for _, k := range []string{"context_window", "context_length", "max_model_len", "max_context_length"} {
				assert.Equal(t, tc.want, entry[k], k)
			}
		})
	}
}

func TestModelRegistry_RouterOverrideAboveLargestTargetWarnsOnce(t *testing.T) {
	cfg := &Config{
		Providers:    map[string]*ProviderConfig{"openai": {Models: []string{"big", "small"}}},
		ModelMeta:    map[string]*ModelMetaConfig{"big": {ContextTokens: 200000}, "small": {ContextTokens: 32000}, "smart": {ContextTokens: 500000}},
		SmartRouters: map[string]*SmartRouterConfig{"smart": {Tiers: []SmartRouterTier{{Name: "low", Models: []string{"openai/big", "openai/small"}}}}},
	}
	var logs []string
	adapters := map[string]providerAdapter{"openai": newFakeAdapter("openai")}
	reg, err := newModelRegistry(adapters, cfg, func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) })
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		reg.listFor(allowAllGroup())
	}
	var warns int
	for _, l := range logs {
		if strings.Contains(l, "exceeds the largest known target window") {
			warns++
		}
	}
	assert.Equal(t, 1, warns, "%v", logs)
}

func TestModelRegistry_RouterOverrideWithinLargestTargetDoesNotWarn(t *testing.T) {
	cfg := &Config{
		Providers:    map[string]*ProviderConfig{"openai": {Models: []string{"big"}}},
		ModelMeta:    map[string]*ModelMetaConfig{"big": {ContextTokens: 200000}, "smart": {ContextTokens: 200000}},
		SmartRouters: map[string]*SmartRouterConfig{"smart": {Tiers: []SmartRouterTier{{Name: "low", Models: []string{"openai/big"}}}}},
	}
	var logs []string
	adapters := map[string]providerAdapter{"openai": newFakeAdapter("openai")}
	reg, err := newModelRegistry(adapters, cfg, func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) })
	require.NoError(t, err)
	reg.listFor(allowAllGroup())
	for _, l := range logs {
		assert.NotContains(t, l, "exceeds the largest known target window")
	}
}

func TestNewModelRegistry_RouterModelMetaOverrideMustBePositive(t *testing.T) {
	t.Parallel()
	for _, v := range []int{0, -1} {
		cfg := &Config{
			Providers:    map[string]*ProviderConfig{"openai": {Models: []string{"big"}}},
			ModelMeta:    map[string]*ModelMetaConfig{"smart": {ContextTokens: v}},
			SmartRouters: map[string]*SmartRouterConfig{"smart": {Tiers: []SmartRouterTier{{Name: "low", Models: []string{"openai/big"}}}}},
		}
		adapters := map[string]providerAdapter{"openai": newFakeAdapter("openai")}
		_, err := newModelRegistry(adapters, cfg, func(string, ...any) {})
		require.Error(t, err, "contextTokens %d", v)
	}
}
