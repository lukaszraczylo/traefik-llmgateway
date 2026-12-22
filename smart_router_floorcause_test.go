package traefikllmgateway

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var smartFloorCauseSet = map[string]bool{
	smartCauseNone:      true,
	smartCauseExplicit:  true,
	smartCauseTools:     true,
	smartCauseMarker:    true,
	smartCauseKeyword:   true,
	smartCauseMargin:    true,
	smartCauseSessionPn: true,
}

func floorCauseRequest(content string, extra map[string]any) map[string]any {
	req := map[string]any{
		"model":    "smart/auto",
		"messages": []any{map[string]any{"role": "user", "content": content}},
	}
	for k, v := range extra {
		req[k] = v
	}
	return req
}

func TestSmartFloorCause(t *testing.T) {
	t.Parallel()
	tools := []any{map[string]any{"type": "function", "function": map[string]any{"name": "f"}}}
	tests := []struct {
		req  map[string]any
		name string
		want string
	}{
		{name: "plain chitchat raises nothing", req: floorCauseRequest("Hi there, how are you today?", nil), want: smartCauseNone},
		{name: "explicit effort", req: floorCauseRequest("Hi there", map[string]any{"reasoning_effort": "high"}), want: smartCauseExplicit},
		{name: "explicit thinking", req: floorCauseRequest("Hi there", map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": 1024}}), want: smartCauseExplicit},
		{name: "low effort raises nothing", req: floorCauseRequest("Hi there", map[string]any{"reasoning_effort": "low"}), want: smartCauseNone},
		{name: "two reasoning markers", req: floorCauseRequest("Please analyze and optimize my grocery list: milk, eggs, bread.", nil), want: smartCauseMarker},
		{name: "explicit wins over marker", req: floorCauseRequest("Please analyze and optimize my grocery list.", map[string]any{"reasoning_effort": "high"}), want: smartCauseExplicit},
		{name: "tools", req: floorCauseRequest("Hi there", map[string]any{"tools": tools}), want: smartCauseTools},
	}
	for _, l := range evalLayouts {
		rt := evalRouter(t, l.mins, smartClassifierV2)
		rt.toolsMinRank = 2
		for _, tc := range tests {
			t.Run(l.name+"/"+tc.name, func(t *testing.T) {
				c := classifySmart(rt, tc.req, cacheEndpointChat)
				assert.Equal(t, tc.want, c.floorCause)
				assert.True(t, smartFloorCauseSet[c.floorCause], "cause %q outside the closed set", c.floorCause)
			})
		}
	}
}

func TestSmartFloorCauseV1(t *testing.T) {
	t.Parallel()
	rt := evalRouter(t, evalLayouts[0].mins, smartClassifierV1)
	c := classifySmart(rt, floorCauseRequest("Hi there", map[string]any{"reasoning_effort": "medium"}), cacheEndpointChat)
	assert.Equal(t, smartCauseExplicit, c.floorCause)
	c = classifySmart(rt, floorCauseRequest("Hi there, how are you today?", nil), cacheEndpointChat)
	assert.Equal(t, smartCauseNone, c.floorCause)
}

// TestSmartFloorCauseSetOverFixtures proves no fixture classification yields a cause outside the closed set,
// and that no cause value holds request text.
func TestSmartFloorCauseSetOverFixtures(t *testing.T) {
	t.Parallel()
	rt := evalRouter(t, evalLayouts[0].mins, smartClassifierV2)
	for _, glob := range []string{evalFixtureGlob, evalDevGlob, evalTopGlob} {
		for _, fx := range loadRouterFixturesGlob(t, glob) {
			if strings.Contains(fx.Notes, evalSessionNote) {
				continue
			}
			c := classifySmart(rt, fx.Request, fx.endpoint())
			require.True(t, smartFloorCauseSet[c.floorCause], "%s cause %q", fx.ID, c.floorCause)
		}
	}
}

func TestRouterFloorCauseMetric(t *testing.T) {
	t.Parallel()
	s := newRouterStats()
	s.addFloorCause(routerFloorCauseKey{router: "auto", tier: "top", cause: smartCauseMarker})
	s.addFloorCause(routerFloorCauseKey{router: "auto", tier: "top", cause: smartCauseMarker})
	snap := s.floorCauseSnapshot()
	assert.Equal(t, int64(2), snap[routerFloorCauseKey{router: "auto", tier: "top", cause: smartCauseMarker}])
	var nilStats *routerStats
	nilStats.addFloorCause(routerFloorCauseKey{})
	assert.Empty(t, nilStats.floorCauseSnapshot())
}

func TestSmartReasoningHintsOff(t *testing.T) {
	t.Parallel()
	hints := []map[string]any{
		{"reasoning_effort": "high"},
		{"reasoning_effort": "medium"},
		{"thinking": map[string]any{"type": "enabled", "budget_tokens": 32000}},
	}
	for _, l := range evalLayouts {
		legacy := evalRouter(t, l.mins, smartClassifierV2)
		off := evalRouter(t, l.mins, smartClassifierV2)
		off.ignoreHints = true
		plain := classifySmart(legacy, floorCauseRequest("Hi there, how are you today?", nil), cacheEndpointChat)
		for _, extra := range hints {
			req := floorCauseRequest("Hi there, how are you today?", extra)
			on := classifySmart(legacy, req, cacheEndpointChat)
			assert.Equal(t, 2, on.rank, "%s: hint floors to top by default", l.name)
			got := classifySmart(off, req, cacheEndpointChat)
			assert.Equal(t, plain.rank, got.rank, "%s: complexity alone decides once hints are off", l.name)
			assert.Equal(t, plain.reason, got.reason)
			assert.Equal(t, smartCauseNone, got.floorCause)
		}
	}
}

func TestSmartRelaxMarkerFloor(t *testing.T) {
	t.Parallel()
	req := floorCauseRequest("Please analyze and optimize my grocery list: milk, eggs, bread.", nil)
	for _, classifier := range []string{smartClassifierV1, smartClassifierV2} {
		legacy := evalRouter(t, evalLayouts[0].mins, classifier)
		relaxed := evalRouter(t, evalLayouts[0].mins, classifier)
		relaxed.relaxMarkerFloor = true
		assert.Equal(t, 2, classifySmart(legacy, req, cacheEndpointChat).rank, classifier)
		got := classifySmart(relaxed, req, cacheEndpointChat)
		assert.Equal(t, 1, got.rank, classifier)
		assert.Equal(t, smartCauseNone, got.floorCause, "%s: the score already reaches mid, so the relaxed floor raises nothing", classifier)
		withHint := classifySmart(relaxed, floorCauseRequest("Please analyze and optimize my list.", map[string]any{"reasoning_effort": "high"}), cacheEndpointChat)
		assert.Equal(t, 2, withHint.rank, "explicit hint still floors to top while hints are on")
	}
}

func TestSmartRouterNewKeysDefaultLegacy(t *testing.T) {
	t.Parallel()
	rt := evalRouter(t, evalLayouts[0].mins, smartClassifierV2)
	assert.False(t, rt.ignoreHints)
	assert.False(t, rt.relaxMarkerFloor)
	off := false
	cfg := &SmartRouterConfig{
		ReasoningHints:   &off,
		RelaxMarkerFloor: true,
		Classifier:       smartClassifierV2,
		Tiers:            []SmartRouterTier{{Name: "a", Models: []string{"a/x"}}, {Name: "b", MinScore: 300, Models: []string{"a/y"}}},
	}
	got, err := compileSmartRouter("smart/auto", cfg, nil)
	require.NoError(t, err)
	assert.True(t, got.ignoreHints)
	assert.True(t, got.relaxMarkerFloor)
}

// TestRouterV2DefaultsUnchanged pins v2 output against a golden taken from the code before the new keys existed.
// toolFailAnchored is on by default and changes decisions, so the golden runs with it off and the changes are listed.
func TestRouterV2DefaultsUnchanged(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/router_v2_golden.json")
	require.NoError(t, err)
	golden := map[string]map[string][]any{}
	require.NoError(t, json.Unmarshal(raw, &golden))
	seen := 0
	var changed []string
	for _, glob := range []string{evalFixtureGlob, evalDevGlob, evalHoldout2Glob, evalHoldout3Glob, evalTopGlob} {
		for _, fx := range loadRouterFixturesGlob(t, glob) {
			if strings.Contains(fx.Notes, evalSessionNote) {
				continue
			}
			for _, l := range evalLayouts {
				want := golden[fx.ID][l.name]
				require.NotNil(t, want, "%s %s missing from golden", fx.ID, l.name)
				// shadowClassifier "off" is the old value; the default adds a shadow and changes nothing else.
				off := evalRouter(t, l.mins, smartClassifierV2)
				off.shadowV3 = false
				c := classifySmart(off, fx.Request, fx.endpoint())
				on := classifySmart(evalRouter(t, l.mins, smartClassifierV2), fx.Request, fx.endpoint())
				on.shadowRank = c.shadowRank
				assert.Equal(t, c, on, "%s %s: the default shadow changed the live result", fx.ID, l.name)
				legacy := evalRouter(t, l.mins, smartClassifierV2)
				legacy.shadowV3, legacy.toolFailAnchored = false, false
				old := classifySmart(legacy, fx.Request, fx.endpoint())
				got := []any{float64(old.rank), old.reason, float64(old.score), float64(old.hardRank), float64(old.shadowRank)}
				assert.Equal(t, want, got, "%s %s", fx.ID, l.name)
				if c.rank != old.rank || c.reason != old.reason || c.score != old.score || c.hardRank != old.hardRank {
					changed = append(changed, fmt.Sprintf("%s %s: t%d score %d to t%d score %d", fx.ID, l.name, old.rank, old.score, c.rank, c.score))
				}
				seen++
			}
		}
	}
	assert.Positive(t, seen)
	// A go vet message two results back, which the old words missed, is now a failure.
	assert.Equal(t, []string{"h2-tl12 deployed: t0 score 0 to t1 score 250", "h2-tl12 wide: t0 score 0 to t1 score 300"}, changed)
}

func TestSmartScoreBand(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		want  string
		score int
	}{
		{"zero", "0000", 0},
		{"negative", "0000", -40},
		{"below step", "0000", 49},
		{"on step", "0050", 50},
		{"mid tier edge", "0100", 149},
		{"top tier edge", "0350", 350},
		{"at cap", "1000", 1000},
		{"above cap", "1000", 5000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, smartScoreBand(tc.score))
		})
	}
}

func TestRouterScoreMetric(t *testing.T) {
	t.Parallel()
	s := newRouterStats()
	k := routerScoreKey{router: "auto", reason: smartReasonScore, band: "0350"}
	s.addScore(k)
	s.addScore(k)
	assert.Equal(t, int64(2), s.scoreSnapshot()[k])
	var nilStats *routerStats
	nilStats.addScore(routerScoreKey{})
	assert.Empty(t, nilStats.scoreSnapshot())
}
