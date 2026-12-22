package traefikllmgateway

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// evalHoldout4Glob is a seen set: it is never training or tuning data.
const evalHoldout4Glob = "testdata/router_fixtures_holdout4/*.json"

func TestSmartV3ScoreBoundaries(t *testing.T) {
	t.Parallel()
	require.Less(t, smartV3FirstAt, smartV3TopAt)
	require.Less(t, smartV3TopAt, 2*smartPerMille)
	for _, l := range evalLayouts {
		a, b := l.mins[1], l.mins[2]
		prev := 0
		for e := 0; e <= 2*smartPerMille; e++ {
			s := smartV3Score(smartV3FirstAt, smartV3TopAt, a, b, e)
			require.GreaterOrEqual(t, s, prev)
			require.LessOrEqual(t, s, smartPerMille)
			require.Equal(t, e >= smartV3FirstAt, s >= a, "first boundary at e=%d", e)
			require.Equal(t, e >= smartV3TopAt, s >= b, "top boundary at e=%d", e)
			prev = s
		}
	}
}

func TestSmartV3ModelLoadsAndRanksHardAboveTrivial(t *testing.T) {
	t.Parallel()
	m, err := loadSmartV3Model()
	require.NoError(t, err)
	score := func(text string) int {
		f := extractSmartV2(chatMsgs(msg("user", text)), cacheEndpointChat)
		return m.expected(f.v3Features())
	}
	hard := score("Design a distributed consensus protocol for our ledger and prove that it stays safe during a network partition.")
	assert.Greater(t, hard, score("thanks, have a good day"))
}

// TestRouterV3Holdout4Report logs v2 and v3 on holdout4 at the tier counts of v2.
func TestRouterV3Holdout4Report(t *testing.T) {
	t.Parallel()
	m, err := loadSmartV3Model()
	require.NoError(t, err)
	fixtures := loadRouterFixturesGlob(t, evalHoldout4Glob)
	rt := evalRouter(t, evalLayouts[0].mins, smartClassifierV2)
	var counts [3]int
	var v2, v3, own longAskTally
	expected := make([]int, len(fixtures))
	order := make([]int, len(fixtures))
	for i, fx := range fixtures {
		rank := classifySmart(rt, fx.Request, fx.endpoint()).rank
		counts[rank]++
		v2.add(rank, fx.MinTier, fx.MaxTier)
		f := rt.extractV2(fx.Request, fx.endpoint())
		expected[i], order[i] = m.expected(f.v3Features()), i
		ownRank := 0
		if expected[i] >= smartV3FirstAt {
			ownRank = 1
		}
		if expected[i] >= smartV3TopAt {
			ownRank = 2
		}
		own.add(ownRank, fx.MinTier, fx.MaxTier)
	}
	sort.SliceStable(order, func(a, b int) bool { return expected[order[a]] < expected[order[b]] })
	for pos, i := range order {
		rank := 1
		switch {
		case pos < counts[0]:
			rank = 0
		case pos >= len(order)-counts[2]:
			rank = 2
		}
		v3.add(rank, fixtures[i].MinTier, fixtures[i].MaxTier)
	}
	t.Logf("holdout4 (seen)\n  v2                 %s\n  v3 at v2 shares    %s\n  v3 own thresholds  %s", v2.row(), v3.row(), own.row())
}

func v3ShadowRouter(t *testing.T, classifier, shadow string) *smartRouter {
	t.Helper()
	rt, err := compileSmartRouter("smart/auto", &SmartRouterConfig{Classifier: classifier, ShadowClassifier: shadow,
		Session: &SmartRouterSessionConfig{Enabled: true}, Tiers: smartTestTiers()}, nil)
	require.NoError(t, err)
	return rt
}

func TestCompileSmartRouterShadowClassifierDefault(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		classifier, shadow string
		v3                 bool
	}{
		{smartClassifierV2, "", true},
		{smartClassifierV2, smartShadowOff, false},
		{smartClassifierV2, smartClassifierV3, true},
		{smartClassifierV1, "", false},
		{smartClassifierV1, smartClassifierV3, true},
		{smartClassifierV3, "", false},
	} {
		rt := v3ShadowRouter(t, c.classifier, c.shadow)
		assert.Equal(t, c.v3, rt.shadowV3, "classifier %q shadow %q", c.classifier, c.shadow)
		assert.Equal(t, c.v3, rt.shadowEnabled(), "classifier %q shadow %q", c.classifier, c.shadow)
	}
	weighted, err := compileSmartRouter("smart/auto", &SmartRouterConfig{Classifier: smartClassifierV2, ShadowWeights: zeroCodeShadow(), Tiers: smartTestTiers()}, nil)
	require.NoError(t, err)
	assert.False(t, weighted.shadowV3, "shadowWeights keeps its own shadow")
	_, err = compileSmartRouter("smart/auto", &SmartRouterConfig{ShadowClassifier: smartClassifierV3, ShadowWeights: zeroCodeShadow(), Tiers: smartTestTiers()}, nil)
	require.ErrorContains(t, err, "cannot both be set")
	_, err = compileSmartRouter("smart/auto", &SmartRouterConfig{ShadowClassifier: "v9", Tiers: smartTestTiers()}, nil)
	require.ErrorContains(t, err, "shadowClassifier")
}

// The shadow must leave the live rank, score and stored session exactly as they are without it.
func TestSmartV3ShadowNeverChangesLive(t *testing.T) {
	t.Parallel()
	on := v3ShadowRouter(t, smartClassifierV2, "")
	off := v3ShadowRouter(t, smartClassifierV2, smartShadowOff)
	sampled, total := 0, 0
	for c, conv := range pinConversations(t, 20) {
		liveOn, stateOn := pinReplay(on, conv)
		liveOff, stateOff := pinReplay(off, conv)
		require.Equal(t, stateOff, stateOn, "conversation %d", c)
		for i := range liveOn {
			require.Equal(t, -1, liveOff[i].shadowRank)
			if liveOn[i].shadowRank >= 0 {
				sampled++
			}
			total++
			liveOn[i].shadowRank = -1
			require.Equal(t, liveOff[i], liveOn[i])
		}
	}
	assert.Equal(t, (total+smartV3ShadowEvery-1)/smartV3ShadowEvery, sampled, "one request in %d is scored", smartV3ShadowEvery)
}

func TestSmartClassifierV3RoutesLive(t *testing.T) {
	t.Parallel()
	rt := v3ShadowRouter(t, smartClassifierV3, smartClassifierV2)
	assert.True(t, rt.session.live)
	req := chatMsgs(msg("user", "thanks, have a good day"))
	f := rt.extractV2(req, cacheEndpointChat)
	got := classifySmart(rt, req, cacheEndpointChat)
	assert.Equal(t, scoreSmartV3(rt, &f, true).score, got.score)
	assert.NotEqual(t, -1, got.shadowRank)
}
