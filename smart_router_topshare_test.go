package traefikllmgateway

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func topShareRouter(t *testing.T, mins [3]int, percent int) *smartRouter {
	t.Helper()
	rt, err := compileSmartRouter("smart/auto", &SmartRouterConfig{Classifier: smartClassifierV2, TargetTopShare: percent, Tiers: []SmartRouterTier{
		{Name: "cheap", MinScore: mins[0], Models: []string{"a/x"}},
		{Name: "mid", MinScore: mins[1], Models: []string{"a/y"}},
		{Name: "top", MinScore: mins[2], Models: []string{"a/z"}},
	}}, nil)
	require.NoError(t, err)
	return rt
}

func TestSmartTopShareThreshold(t *testing.T) {
	t.Parallel()
	s := newSmartTopShare(10)
	for i := 0; i < smartTopShareMinSample-1; i++ {
		s.observe(900)
	}
	assert.Equal(t, 350, s.threshold(150, 350), "the configured value applies to a small sample")
	s.observe(900)
	assert.Equal(t, 905, s.threshold(150, 350), "one large group above the budget is left out whole")

	low := newSmartTopShare(50)
	for i := 0; i < smartTopShareMinSample; i++ {
		low.observe(10)
	}
	assert.Equal(t, 151, low.threshold(150, 350), "the top stays above the tier below")
}

// The share at or above the threshold never passes the target, on skewed and grouped values.
func TestSmartTopShareBound(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(3)) // #nosec G404 -- seeded test values
	for _, percent := range []int{1, 10, 33, 80, 99} {
		s := newSmartTopShare(percent)
		values := make([]int, smartTopShareMinSample+smartTopShareEvery*10)
		for i := range values {
			values[i] = []int{100, 250, 350, 350, rng.Intn(1200)}[rng.Intn(5)]
			s.observe(values[i])
		}
		s.pending = smartTopShareEvery
		s.observe(0)
		values = append(values, 0)
		top, above := s.threshold(-1, 0), 0
		for _, v := range values {
			if v >= top {
				above++
			}
		}
		assert.LessOrEqual(t, above*100, percent*len(values), "percent %d threshold %d", percent, top)
	}
}

func TestSmartTopShareWindowHalves(t *testing.T) {
	t.Parallel()
	s := newSmartTopShare(10)
	for i := 0; i < 3*smartTopShareWindow; i++ {
		s.observe(100)
	}
	assert.Less(t, s.total, smartTopShareWindow+smartTopShareEvery)
}

func TestCompileSmartTopShare(t *testing.T) {
	t.Parallel()
	assert.Nil(t, topShareRouter(t, evalLayouts[0].mins, 0).topShare, "0 keeps the configured threshold")
	assert.NotNil(t, topShareRouter(t, evalLayouts[0].mins, 30).topShare)
	for _, cfg := range []*SmartRouterConfig{
		{Classifier: smartClassifierV2, TargetTopShare: 100, Tiers: smartTestTiers()},
		{Classifier: smartClassifierV2, TargetTopShare: -1, Tiers: smartTestTiers()},
		{TargetTopShare: 30, Tiers: smartTestTiers()},
	} {
		_, err := compileSmartRouter("smart/auto", cfg, nil)
		require.ErrorContains(t, err, "targetTopShare")
	}
}

func TestSmartTopShareRaisesTheTopThreshold(t *testing.T) {
	t.Parallel()
	off := topShareRouter(t, evalLayouts[0].mins, 0)
	on := topShareRouter(t, evalLayouts[0].mins, 10)
	for i := 0; i < smartTopShareMinSample; i++ {
		on.topShare.observe(600)
	}
	req := chatMsgs(msg("user", "Design a multi region architecture for our payment system and compare the trade-offs."))
	require.Equal(t, 2, classifySmart(off, req, cacheEndpointChat).rank)
	assert.Equal(t, 1, classifySmart(on, req, cacheEndpointChat).rank)
}

// topShareAsks loads the labelled asks of the older sets and of the training tool. All of them are seen.
func topShareAsks(t *testing.T) []routerFixture {
	t.Helper()
	var out []routerFixture
	for _, glob := range []string{evalFixtureGlob, evalDevGlob, evalHoldout2Glob, evalHoldout3Glob} {
		for _, fx := range loadRouterFixturesGlob(t, glob) {
			if !strings.Contains(fx.Notes, evalSessionNote) {
				out = append(out, fx)
			}
		}
	}
	paths, err := filepath.Glob("tools/router-train/data/*.jsonl")
	require.NoError(t, err)
	for _, path := range paths {
		src, err := os.Open(path) // #nosec G304 -- a data file of the repository
		require.NoError(t, err)
		sc := bufio.NewScanner(src)
		for sc.Scan() {
			var row struct {
				Text string `json:"text"`
				Min  int    `json:"min"`
				Max  int    `json:"max"`
			}
			require.NoError(t, json.Unmarshal(sc.Bytes(), &row))
			out = append(out, routerFixture{Wire: "openai", MinTier: row.Min, MaxTier: row.Max, Request: chatMsgs(msg("user", row.Text))})
		}
		require.NoError(t, sc.Err())
		require.NoError(t, src.Close())
	}
	return out
}

// TestRouterTopShareTargetReport measures targetTopShare, and what a rule that keeps design asks in the
// top tier would cost. The design intent base sits on the top minScore, so a raised threshold passes it.
func TestRouterTopShareTargetReport(t *testing.T) {
	if os.Getenv("ROUTER_REPORT") == "" {
		t.Skip("set ROUTER_REPORT=1 for the report")
	}
	t.Parallel()
	asks := topShareAsks(t)
	for _, l := range evalLayouts {
		var b strings.Builder
		for _, percent := range []int{0, 10, 20, 30, 40} {
			rt := topShareRouter(t, l.mins, percent)
			// Fill the sample first, so every ask is ranked against a settled threshold.
			for i := 0; percent > 0 && i < 2; i++ {
				for _, fx := range asks {
					classifySmart(rt, fx.Request, fx.endpoint())
				}
			}
			var plain, kept longAskTally
			design, designTop := 0, 0
			for _, fx := range asks {
				rank := classifySmart(rt, fx.Request, fx.endpoint()).rank
				plain.add(rank, fx.MinTier, fx.MaxTier)
				if f := rt.extractV2(fx.Request, fx.endpoint()); f.intent == smartIntentDesign {
					design++
					if rank == 2 {
						designTop++
					}
					rank = 2
				}
				kept.add(rank, fx.MinTier, fx.MaxTier)
			}
			threshold := l.mins[2]
			if rt.topShare != nil {
				threshold = rt.topShare.threshold(l.mins[1], l.mins[2])
			}
			fmt.Fprintf(&b, "  target=%-2d threshold=%-4d plain       %s designInTop=%d/%d\n", percent, threshold, plain.row(), designTop, design)
			fmt.Fprintf(&b, "  target=%-2d threshold=%-4d design kept %s\n", percent, threshold, kept.row())
		}
		t.Logf("layout %s:\n%s", l.name, b.String())
	}
}
