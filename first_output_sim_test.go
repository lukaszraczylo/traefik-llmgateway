package traefikllmgateway

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slowSiteShare runs tool loops over a site with an instant role event and slow tokens (alpha) and
// a fast one (beta), and returns the percentage of steps that the fast one served.
func slowSiteShare(t *testing.T, signal, affinity bool) int {
	t.Helper()
	slow := newTimedUpstream(t, 0, 150*time.Millisecond, roleEvent, textEvent+finishEvent)
	fast := newTimedUpstream(t, 15*time.Millisecond, 0, roleEvent, textEvent+finishEvent)
	h, gw := firstOutputGateway(t, slow, fast, func(rc *SmartRouterConfig) {
		v := signal
		a := affinity
		rc.FirstOutputSignal = &v
		rc.Selection = smartSelectionAdaptive
		rc.Adaptive = &SmartRouterAdaptiveConfig{LoopAffinity: &a}
		rc.Classifier = smartClassifierV2
		rc.Session = &SmartRouterSessionConfig{Enabled: true}
	})
	gw.routerSessions = newRouterSessions(nil, syncSpawn, time.Now, nil)
	gw.limiter.spawn = syncSpawn
	rt := gw.registry.routers[routerName]
	rt.bandit.rnd = newSmartRandom(7)
	// The test waits are milliseconds.
	rt.bandit.slowGap = 0.02

	const loops, steps = 12, 8
	onFast := 0
	for l := 0; l < loops; l++ {
		// The learner tick loads the reward counters.
		gw.refreshRouterLearning(gw.limiter.now())
		msgs := []any{map[string]any{"role": "user", "content": "list the files"}}
		for s := 0; s < steps; s++ {
			if s > 0 {
				id := "c" + strconv.Itoa(s)
				msgs = append(msgs,
					map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "ls", "arguments": "{}"}}}},
					map[string]any{"role": "tool", "tool_call_id": id, "content": "a.go"})
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", map[string]any{
				"model": routerName, "stream": true, "messages": msgs, "metadata": map[string]any{"user_id": "u" + strconv.Itoa(l)},
			}))
			require.Equal(t, 200, rec.Code)
			if rec.Header().Get(headerRoutedModel) == "beta/b1" {
				onFast++
			}
		}
	}
	return onFast * 100 / (loops * steps)
}

func TestFirstOutputAffinityLeavesASlowSite(t *testing.T) {
	for _, signal := range []bool{false, true} {
		for _, affinity := range []bool{true, false} {
			share := slowSiteShare(t, signal, affinity)
			t.Logf("first-output signal=%v affinity=%v: %d%% of steps on the fast site", signal, affinity, share)
			if signal {
				assert.Greater(t, share, 70, "affinity=%v", affinity)
			}
		}
	}
}

func TestAffinityKeepsASiteThatIsOnlyABitSlower(t *testing.T) {
	t.Parallel()
	b := newSmartBandit(smartAdaptiveCfg{latencyPct: 30})
	b.firstOutput = true
	a, c := resolveCandidate{providerName: "a", upstreamModel: "m"}, resolveCandidate{providerName: "c", upstreamModel: "m"}
	cands := []resolveCandidate{a, c}
	all := func(resolveCandidate) bool { return true }
	seed := func(x, y float64) {
		b.arms = map[string]*smartArm{}
		b.armLocked("t", a).ttfbEWMA, b.armLocked("t", c).ttfbEWMA = x, y
	}
	seed(5.9, 2)
	assert.False(t, b.tooSlow("t", a, cands, all), "under three times")
	seed(1.2, 0.2)
	assert.False(t, b.tooSlow("t", a, cands, all), "the gap is under two seconds")
	seed(36, 2)
	assert.True(t, b.tooSlow("t", a, cands, all))
	assert.False(t, b.tooSlow("t", c, cands, all), "the best one stays")
	assert.False(t, b.tooSlow("t", a, cands, func(cand resolveCandidate) bool { return cand == a }), "no better candidate is eligible")
	b.firstOutput = false
	assert.False(t, b.tooSlow("t", a, cands, all))
}

// Reward simulation: two sites, 400 answers of 200 tokens each, one bandit per case.
func TestFirstOutputRewardSimulation(t *testing.T) {
	t.Parallel()
	a, c := resolveCandidate{providerName: "a", upstreamModel: "m"}, resolveCandidate{providerName: "c", upstreamModel: "m"}
	share := func(firstA, firstC, tokA, tokC float64, speed bool) int {
		b := newSmartBandit(smartAdaptiveCfg{latencyPct: 30, explorePct: 5})
		onC := 0
		for seed := int64(1); seed <= 20; seed++ {
			b.arms = map[string]*smartArm{}
			b.rnd = newSmartRandom(seed)
			cands := []resolveCandidate{a, c}
			load := func(string) (int, int) { return 0, 0 }
			for i := 0; i < 400; i++ {
				got := b.order("t", cands, load)[0]
				first, tok := firstA, tokA
				if got == c {
					first, tok = firstC, tokC
					onC++
				}
				if !speed {
					tok = 0
				}
				reward := b.observeSpeed("t", got, false, first, tok)
				b.mu.Lock()
				arm := b.armLocked("t", got)
				arm.aMilli += int64(reward * banditMilli)
				arm.nMilli += banditMilli
				b.mu.Unlock()
			}
		}
		return onC / 80
	}
	for _, tc := range []struct {
		name                       string
		firstA, firstC, tokA, tokC float64
	}{
		{"slow start (30 s against 1 s)", 30, 1, 0.01, 0.01},
		{"slow generation (10 against 100 tokens/s)", 1, 1, 0.1, 0.01},
		{"slow generation (50 against 100 tokens/s)", 1, 1, 0.02, 0.01},
		{"equal sites", 1, 1, 0.01, 0.01},
	} {
		t.Logf("%s: fast site share first-output only %d%%, with time per token %d%%", tc.name,
			share(tc.firstA, tc.firstC, tc.tokA, tc.tokC, false), share(tc.firstA, tc.firstC, tc.tokA, tc.tokC, true))
	}
}
