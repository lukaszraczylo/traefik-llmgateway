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
