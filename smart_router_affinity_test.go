package traefikllmgateway

import (
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	affinityAlpha = "alpha/a1"
	affinityBeta  = "beta/b1"
)

// affinityConfig is one tier with two candidates, then gamma, with sessions and no random explore pick.
func affinityConfig(a, b, c *routerBackend, on *bool) *Config {
	cfg := routerTestConfig(a, b, c, []SmartRouterTier{
		{Name: "t0", MinScore: 0, Models: []string{"a1", "b1"}},
		{Name: "t1", MinScore: 900, Models: []string{"c1"}},
	})
	rc := cfg.SmartRouters[routerName]
	rc.KeywordRules = nil
	rc.Classifier = smartClassifierV2
	rc.Selection = smartSelectionAdaptive
	rc.Adaptive = &SmartRouterAdaptiveConfig{ExplorePct: zeroPct(), LoopAffinity: on}
	rc.Session = &SmartRouterSessionConfig{Enabled: true}
	return cfg
}

func affinityGateway(t *testing.T, statuses [2]int, mut func(*Config)) (http.Handler, *Gateway) {
	t.Helper()
	a := newRouterBackend(statuses[0], successRespBody)
	b := newRouterBackend(statuses[1], successRespBody)
	c := newRouterBackend(200, successRespBody)
	t.Cleanup(func() { closeBackends(a, b, c) })
	cfg := affinityConfig(a, b, c, nil)
	if mut != nil {
		mut(cfg)
	}
	return buildRouterGateway(t, cfg)
}

// loopStep sends step n of a tool loop of conversation conv and returns the model that answered.
func loopStep(t *testing.T, h http.Handler, conv string, n int) string {
	t.Helper()
	msgs := []any{map[string]any{"role": "user", "content": "list the files"}}
	for i := 0; i < n; i++ {
		msgs = append(msgs,
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "c" + strconv.Itoa(i), "type": "function", "function": map[string]any{"name": "ls", "arguments": "{}"}}}},
			map[string]any{"role": "tool", "tool_call_id": "c" + strconv.Itoa(i), "content": "a.go"})
	}
	rec := routerChat(t, h, routerName, "", map[string]any{"messages": msgs, "metadata": map[string]any{"user_id": conv}})
	require.Equal(t, 200, rec.Code, rec.Body.String())
	return rec.Header().Get(headerRoutedModel)
}

func storedAffinity(t *testing.T, gw *Gateway) int {
	t.Helper()
	return onlySession(t, gw).cand
}

func affinityHashOf(tier, provider, model string) int {
	return smartAffinityHash(tier, resolveCandidate{providerName: provider, upstreamModel: model})
}

// loopSwitches counts the steps that another model answered than the step before.
func loopSwitches(t *testing.T, h http.Handler, loops, steps int) int {
	t.Helper()
	switches := 0
	for l := 0; l < loops; l++ {
		prev := ""
		for s := 0; s < steps; s++ {
			got := loopStep(t, h, "conv"+strconv.Itoa(l), s)
			if s > 0 && got != prev {
				switches++
			}
			prev = got
		}
	}
	return switches
}

func TestAffinityKeepsAToolLoopOnOneCandidate(t *testing.T) {
	on, _ := affinityGateway(t, [2]int{200, 200}, nil)
	assert.Zero(t, loopSwitches(t, on, 10, 8), "a tool loop must not hop")

	off, _ := affinityGateway(t, [2]int{200, 200}, func(c *Config) { c.SmartRouters[routerName].Adaptive.LoopAffinity = new(bool) })
	assert.Positive(t, loopSwitches(t, off, 10, 8), "with the key off the bandit draws every step")
}

func TestAffinityCoversANewAskInTheSameTier(t *testing.T) {
	h, _ := affinityGateway(t, [2]int{200, 200}, nil)
	first := loopStep(t, h, "u", 0)
	for i := 0; i < 20; i++ {
		rec := routerChat(t, h, routerName, "and now ask "+strconv.Itoa(i), map[string]any{"metadata": map[string]any{"user_id": "u"}})
		require.Equal(t, first, rec.Header().Get(headerRoutedModel), "ask %d", i)
	}
}

func TestAffinityFirstRequestStillExplores(t *testing.T) {
	h, _ := affinityGateway(t, [2]int{200, 200}, nil)
	seen := map[string]int{}
	for i := 0; i < 40; i++ {
		seen[loopStep(t, h, "new"+strconv.Itoa(i), 0)]++
	}
	assert.Len(t, seen, 2, "each new conversation is a free draw: %v", seen)
}

func TestAffinityMovesToTheCandidateThatAnswered(t *testing.T) {
	h, gw := affinityGateway(t, [2]int{503, 200}, nil)
	rt := gw.registry.routers[routerName]
	for i := 0; i < 30; i++ {
		conv := "c" + strconv.Itoa(i)
		require.Equal(t, affinityBeta, loopStep(t, h, conv, 0))
	}
	for _, st := range gw.routerSessions.lru.snapshot() {
		assert.Equal(t, affinityHashOf(rt.tiers[0].name, "beta", "b1"), st.cand)
	}
}

func TestAffinityDroppedWhenEveryCandidateFails(t *testing.T) {
	h, gw := affinityGateway(t, [2]int{503, 503}, func(c *Config) {
		c.SmartRouters[routerName].Tiers = c.SmartRouters[routerName].Tiers[:1]
	})
	rt := gw.registry.routers[routerName]
	req := map[string]any{"metadata": map[string]any{"user_id": "u"}}
	rec := routerChat(t, h, routerName, "hi", req)
	require.NotEqual(t, 200, rec.Code)
	st := onlySession(t, gw)
	assert.Zero(t, st.cand, "a conversation with no answer keeps no candidate")

	// A stored candidate that now fails is cleared.
	for key, s := range gw.routerSessions.lru.snapshot() {
		s.cand = affinityHashOf(rt.tiers[0].name, "alpha", "a1")
		gw.routerSessions.lru.put(key, s)
	}
	rec = routerChat(t, h, routerName, "hi", req)
	require.NotEqual(t, 200, rec.Code)
	assert.Equal(t, smartAffinityNone, storedAffinity(t, gw))
}

// affinityPlanGateway plans without upstream traffic, so a test can set the stored candidate and the load.
func affinityPlanGateway(t *testing.T, mut func(*SmartRouterConfig)) (*Gateway, *smartRouter, *stubStateStore) {
	t.Helper()
	gw, rt, store := sessionGateway(t, func(rc *SmartRouterConfig) {
		rc.KeywordRules = nil
		rc.Selection = smartSelectionAdaptive
		rc.Adaptive = &SmartRouterAdaptiveConfig{ExplorePct: zeroPct()}
		rc.Tiers = []SmartRouterTier{{Name: "t0", MinScore: 0, Models: []string{"a1", "b1"}}, {Name: "t1", MinScore: 900, Models: []string{"c1"}}}
		if mut != nil {
			mut(rc)
		}
	})
	return gw, rt, store
}

// firstShare is the share of 60 continuations of one session that try alpha/a1 first.
func firstShare(t *testing.T, gw *Gateway, rt *smartRouter) int {
	t.Helper()
	req := sessionReq("u", "hi")
	plan := planOf(t, gw, rt, req)
	for key, s := range gw.routerSessions.lru.snapshot() {
		s.cand = affinityHashOf("t0", "alpha", "a1")
		gw.routerSessions.lru.put(key, s)
		gw.routerSessions.store.(*stubStateStore).data[key] = smartSessionEncode(s)
	}
	require.NotNil(t, plan)
	n := 0
	for i := 0; i < 60; i++ {
		if planOf(t, gw, rt, req).entries[0].cand.canonical == affinityAlpha {
			n++
		}
	}
	return n
}

func TestAffinityEligibility(t *testing.T) {
	t.Run("healthy candidate leads", func(t *testing.T) {
		gw, rt, _ := affinityPlanGateway(t, nil)
		assert.Equal(t, 60, firstShare(t, gw, rt))
	})
	t.Run("failover candidates keep their place behind it", func(t *testing.T) {
		gw, rt, _ := affinityPlanGateway(t, nil)
		firstShare(t, gw, rt)
		plan := planOf(t, gw, rt, sessionReq("u", "hi"))
		require.Len(t, plan.entries, 3)
		assert.Equal(t, affinityBeta, plan.entries[1].cand.canonical)
	})
	t.Run("saturated candidate is not kept", func(t *testing.T) {
		gw, rt, _ := affinityPlanGateway(t, nil)
		gw.concurrency = newConcurrencyLearner(1)
		t.Cleanup(gw.concurrency.begin("alpha"))
		assert.Zero(t, firstShare(t, gw, rt))
	})
	openBreaker := func(t *testing.T, id string) {
		on := true
		a, b, c := newRouterBackend(200, successRespBody), newRouterBackend(200, successRespBody), newRouterBackend(200, successRespBody)
		t.Cleanup(func() { closeBackends(a, b, c) })
		cfg := affinityConfig(a, b, c, nil)
		cfg.Failover.Enabled = &on
		_, gw := buildRouterGateway(t, cfg)
		rt := gw.registry.routers[routerName]
		gw.routerSessions = newRouterSessions(newStubStore(), syncSpawn, time.Now, nil)
		for i := 0; i < requestBreakerFailureThreshold; i++ {
			gw.failoverHealth.record(id, false)
		}
		assert.Less(t, firstShare(t, gw, rt), 60)
	}
	t.Run("open provider breaker is not kept", func(t *testing.T) { openBreaker(t, "alpha") })
	t.Run("open model breaker is not kept", func(t *testing.T) { openBreaker(t, modelBreakerID("alpha", "a1")) })
	t.Run("shadow sessions never steer live routing", func(t *testing.T) {
		gw, rt, _ := affinityPlanGateway(t, func(rc *SmartRouterConfig) {
			rc.Classifier, rc.ShadowClassifier = "", smartClassifierV2
		})
		require.True(t, rt.session.shadow)
		assert.Less(t, firstShare(t, gw, rt), 60)
	})
	t.Run("key off", func(t *testing.T) {
		gw, rt, _ := affinityPlanGateway(t, func(rc *SmartRouterConfig) { rc.Adaptive.LoopAffinity = new(bool) })
		assert.Less(t, firstShare(t, gw, rt), 60)
	})
}

func TestAffinityOtherSelectionsStoreNothing(t *testing.T) {
	gw, rt, _ := affinityPlanGateway(t, func(rc *SmartRouterConfig) { rc.Selection, rc.Adaptive = smartSelectionOrdered, nil })
	plan := planOf(t, gw, rt, sessionReq("u", "hi"))
	gw.onRouterOutcome(plan, 0, true, false)
	assert.Zero(t, storedAffinity(t, gw))
}

func TestAffinityAfter(t *testing.T) {
	t.Parallel()
	const x, y = 10, 20
	assert.Equal(t, y, smartAffinityAfter(x, y, []int{x}), "the answering candidate takes over")
	assert.Equal(t, smartAffinityNone, smartAffinityAfter(x, 0, []int{x}), "a failed candidate is dropped")
	assert.Equal(t, x, smartAffinityAfter(x, 0, []int{y}), "an unrelated failure keeps it")
	assert.Equal(t, x, smartAffinityAfter(x, 0, nil), "a client cancel keeps it")
}

func TestAffinityHashReservesMarkers(t *testing.T) {
	t.Parallel()
	a := affinityHashOf("t0", "alpha", "a1")
	assert.Greater(t, a, smartAffinityNone)
	assert.LessOrEqual(t, a, 0x7fffffff)
	assert.NotEqual(t, a, affinityHashOf("t1", "alpha", "a1"), "the tier is part of the identity")
}

func TestAffinitySessionValue(t *testing.T) {
	t.Parallel()
	in := smartSession{pin: 2, loop: 1, streak: 3, calm: 2, lastScore: 1000000, msgCount: 10000000, askHash: 0x7fffffff, answered: true, cand: 0x7fffffff, askAt: 9999999999, seenAt: 9999999999}
	b := smartSessionEncode(in)
	assert.Less(t, len(b), sessionValueMax)
	out, ok := smartSessionDecode(b)
	require.True(t, ok)
	in.found = true
	assert.Equal(t, in, out)

	// The third-last field is what release 1.0.331 decodes: the ask hash and the answered bit.
	field, err := strconv.ParseInt(strings.Split(string(b), "|")[7], 10, 64)
	require.NoError(t, err)
	assert.Equal(t, int64(in.askHash), field&(sessionAnsweredBit-1))
	assert.NotZero(t, field&sessionAnsweredBit)
}

func TestAffinityMergeNeverLosesOrMixes(t *testing.T) {
	t.Parallel()
	mk := func(seen int64, pin, cand int) smartSession {
		return smartSession{found: true, seenAt: seen, pin: pin, cand: cand}
	}
	tests := []struct {
		name string
		a, b smartSession
		want int
	}{
		{"newer wins", mk(1, 0, 10), mk(2, 0, 20), 20},
		{"newer first wins", mk(2, 0, 20), mk(1, 0, 10), 20},
		{"newer without one keeps the older", mk(1, 0, 10), mk(2, 0, 0), 10},
		{"newer clear stays", mk(1, 0, 10), mk(2, 0, smartAffinityNone), smartAffinityNone},
		{"same second keeps the first view", mk(1, 0, 10), mk(1, 0, 20), 10},
		{"same second fills a gap", mk(1, 0, 0), mk(1, 0, 20), 20},
		{"same second higher pin wins", mk(1, 0, 10), mk(1, 1, 20), 20},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, smartSessionMerge(tt.a, tt.b).cand, tt.name)
	}
}

func TestAffinityFollowsTheSessionAcrossReplicas(t *testing.T) {
	store := newStubStore()
	gws := make([]*Gateway, 3)
	rts := make([]*smartRouter, 3)
	for i := range gws {
		gws[i], rts[i], _ = affinityPlanGateway(t, nil)
		gws[i].routerSessions = newRouterSessions(store, syncSpawn, time.Now, nil)
	}
	var asks []string
	first := ""
	for step := 0; step < 30; step++ {
		i := step % 3
		// A repeat of an answered ask is a regenerate, which raises the tier.
		asks = append(asks, "hi "+strconv.Itoa(step))
		req := sessionReq("u", asks...)
		plan := planOf(t, gws[i], rts[i], req)
		if step == 0 {
			first = plan.entries[0].cand.canonical
		}
		require.Equal(t, first, plan.entries[0].cand.canonical, "step %d on replica %d", step, i)
		gws[i].onRouterOutcome(plan, 0, true, false)
	}
}

// affinitySim runs tool loops over two candidates through the real bandit, order and outcome rules.
// beta answers well more often than alpha. It returns the switches and beta's share of first requests
// in the second half.
func affinitySim(t *testing.T, on bool) (switches int, betaShare float64) {
	t.Helper()
	const loops, steps = 400, 10
	bandit := newSmartBandit(smartAdaptiveCfg{explorePct: defaultAdaptiveExplorePct, windowHours: defaultAdaptiveWindow})
	bandit.rnd = newSmartRandom(1)
	outcomes := rand.New(rand.NewSource(2)) // #nosec G404 -- deterministic simulation
	cands := []resolveCandidate{{providerName: "alpha", upstreamModel: "a1"}, {providerName: "beta", upstreamModel: "b1"}}
	good := map[string]float64{"alpha": 0.80, "beta": 0.97}
	noLoad := func(string) (int, int) { return 0, 0 }
	betaFirst := 0
	for l := 0; l < loops; l++ {
		stored, prev := 0, ""
		for s := 0; s < steps; s++ {
			order := bandit.order("t0", cands, noLoad)
			if on {
				order = smartAffinityOrder(stored, "t0", order, func(resolveCandidate) bool { return true })
			}
			served := order[0]
			if s == 0 && l >= loops/2 && served.providerName == "beta" {
				betaFirst++
			}
			if s > 0 && served.providerName != prev {
				switches++
			}
			prev = served.providerName
			arm := bandit.armLocked("t0", served)
			arm.nMilli += banditMilli
			if outcomes.Float64() < good[served.providerName] {
				arm.aMilli += banditMilli
				stored = smartAffinityAfter(stored, smartAffinityHash("t0", served), nil)
			} else {
				stored = smartAffinityAfter(stored, 0, []int{smartAffinityHash("t0", served)})
			}
		}
	}
	return switches, float64(betaFirst) / float64(loops/2)
}

func TestAffinitySimulation(t *testing.T) {
	t.Parallel()
	onSwitches, onShare := affinitySim(t, true)
	offSwitches, offShare := affinitySim(t, false)
	t.Logf("400 loops of 10 steps: switches on=%d off=%d; beta first share on=%.3f off=%.3f", onSwitches, offSwitches, onShare, offShare)
	assert.Less(t, onSwitches*2, offSwitches, "affinity at least halves the switches")
	assert.Greater(t, onShare, 0.8, "the bandit still learns the better candidate")
}
