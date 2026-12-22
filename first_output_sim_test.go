package traefikllmgateway

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// slowSiteShare feeds tool loops the samples of a site with an instant role event and slow tokens
// and of a fast one, and returns the percentage of steps on the fast one.
func slowSiteShare(loops int, signal, affinity, rule bool) int {
	slow := resolveCandidate{providerName: "alpha", upstreamModel: "a1"}
	fast := resolveCandidate{providerName: "beta", upstreamModel: "b1"}
	cands := []resolveCandidate{slow, fast}
	load := func(string) (int, int) { return 0, 0 }
	const steps, seeds = 8, 50
	onFast := 0
	for seed := int64(1); seed <= seeds; seed++ {
		b := newSmartBandit(smartAdaptiveCfg{latencyPct: 30, explorePct: 5})
		b.firstOutput = signal
		if !rule {
			b.slowGap = 1e9
		}
		b.rnd = newSmartRandom(seed)
		eligible := func(c resolveCandidate) bool {
			return !b.tooSlow("t", c, cands, func(resolveCandidate) bool { return true })
		}
		for l := 0; l < loops; l++ {
			stored := 0
			for s := 0; s < steps; s++ {
				order := b.order("t", cands, load)
				if affinity {
					order = smartAffinityOrder(stored, "t", order, eligible)
				}
				got := order[0]
				// Seconds. The first byte of the slow site is its role event.
				first := 36.0
				if !signal {
					first = 0.015
				}
				if got == fast {
					first = 0.9
					onFast++
				}
				reward := b.observe("t", got, false, first)
				b.mu.Lock()
				arm := b.armLocked("t", got)
				arm.aMilli += int64(reward * banditMilli)
				arm.nMilli += banditMilli
				b.mu.Unlock()
				stored = smartAffinityHash("t", got)
			}
		}
	}
	return onFast * 100 / (loops * steps * seeds)
}

// Affinity draws once per loop, not once per step, so a cold bandit learns about eight times slower.
func TestFirstOutputAffinityLeavesASlowSite(t *testing.T) {
	t.Parallel()
	for _, loops := range []int{12, 200} {
		for _, signal := range []bool{false, true} {
			t.Logf("%d loops, first-output signal=%v: affinity on %d%%, off %d%%, on without the slow-site rule %d%%", loops, signal,
				slowSiteShare(loops, signal, true, true), slowSiteShare(loops, signal, false, true), slowSiteShare(loops, signal, true, false))
		}
	}
	assert.Greater(t, slowSiteShare(200, true, true, true), 80)
	assert.Less(t, slowSiteShare(200, false, false, true), 70)
	assert.Greater(t, slowSiteShare(12, true, true, true), slowSiteShare(12, true, true, false), "the rule moves loops off the slow site")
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

func TestAffinitySlowSiteCountsTheWholeAnswer(t *testing.T) {
	t.Parallel()
	a, c := resolveCandidate{providerName: "a", upstreamModel: "m"}, resolveCandidate{providerName: "c", upstreamModel: "m"}
	cands := []resolveCandidate{a, c}
	tests := []struct {
		name         string
		a, c         smartArm
		aSlow, cSlow bool
	}{
		{"early thinking that ends late loses", smartArm{ttfbEWMA: 0.1, tokenEWMA: 0.2}, smartArm{ttfbEWMA: 5, tokenEWMA: 0.01}, true, false},
		{"faster writing does not save a start 30 s late", smartArm{ttfbEWMA: 30, tokenEWMA: 0.005}, smartArm{ttfbEWMA: 1, tokenEWMA: 0.006}, true, false},
		{"one unknown token time compares the start only", smartArm{ttfbEWMA: 0.1, tokenEWMA: 0.2}, smartArm{ttfbEWMA: 5}, false, true},
		{"no sample for the other site", smartArm{ttfbEWMA: 30, tokenEWMA: 0.2}, smartArm{}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			b := newSmartBandit(smartAdaptiveCfg{latencyPct: 30})
			b.firstOutput = true
			for cand, want := range map[resolveCandidate]smartArm{a: tt.a, c: tt.c} {
				arm := b.armLocked("t", cand)
				arm.ttfbEWMA, arm.tokenEWMA = want.ttfbEWMA, want.tokenEWMA
			}
			all := func(resolveCandidate) bool { return true }
			assert.Equal(t, tt.aSlow, b.tooSlow("t", a, cands, all), "site a")
			assert.Equal(t, tt.cSlow, b.tooSlow("t", c, cands, all), "site c")
		})
	}
}
