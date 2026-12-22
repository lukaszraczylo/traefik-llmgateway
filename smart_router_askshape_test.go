package traefikllmgateway

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	askShapeTrivial = "what is the capital of France?"
	askShapeDesign  = "Design the distributed architecture for a multi-region consensus service and compare the tradeoffs."
	askShapeFiller  = "The weather was pleasant and we walked along the river for a while. "
)

func askShapeTools() []any {
	return []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}}
}

func askShapeRouter(t *testing.T, mut func(*SmartRouterConfig)) *smartRouter {
	t.Helper()
	cfg := &SmartRouterConfig{
		Classifier: smartClassifierV2,
		Tiers: []SmartRouterTier{
			{Name: "cheap", Models: []string{"a/x"}},
			{Name: "mid", MinScore: 150, Models: []string{"a/y"}},
			{Name: "top", MinScore: 350, Models: []string{"a/z"}},
		},
	}
	if mut != nil {
		mut(cfg)
	}
	rt, err := compileSmartRouter("smart/auto", cfg, nil)
	require.NoError(t, err)
	return rt
}

func askShapeLongAsk() string {
	return strings.Repeat(askShapeFiller, 8000/len(askShapeFiller)) + askShapeDesign
}

func TestSmartMaxTokensHintsOff(t *testing.T) {
	t.Parallel()
	off, on := false, true
	tests := []struct {
		extra      map[string]any
		hints      *bool
		name       string
		ask        string
		sameAsBare bool
	}{
		{name: "off ignores a large max_tokens", hints: &off, ask: askShapeTrivial, extra: map[string]any{"max_tokens": 32000, "tools": askShapeTools()}, sameAsBare: true},
		{name: "off ignores max_completion_tokens", hints: &off, ask: askShapeTrivial, extra: map[string]any{"max_completion_tokens": 32000}, sameAsBare: true},
		{name: "unset keeps the max_tokens points", ask: askShapeTrivial, extra: map[string]any{"max_tokens": 32000, "tools": askShapeTools()}},
		{name: "true keeps the max_tokens points", hints: &on, ask: askShapeTrivial, extra: map[string]any{"max_tokens": 32000}},
		{name: "off without max_tokens is unchanged", hints: &off, ask: askShapeTrivial, extra: nil, sameAsBare: true},
		{name: "off with a small max_tokens is unchanged", hints: &off, ask: askShapeTrivial, extra: map[string]any{"max_tokens": 64}, sameAsBare: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt := askShapeRouter(t, func(c *SmartRouterConfig) { c.MaxTokensHints = tc.hints })
			bare := askShapeRouter(t, nil)
			tools := map[string]any{}
			if v, ok := tc.extra["tools"]; ok {
				tools["tools"] = v
			}
			got := classifySmart(rt, floorCauseRequest(tc.ask, tc.extra), cacheEndpointChat)
			base := classifySmart(bare, floorCauseRequest(tc.ask, tools), cacheEndpointChat)
			if tc.sameAsBare {
				assert.Equal(t, base.score, got.score)
				assert.Equal(t, base.rank, got.rank)
				return
			}
			assert.Greater(t, got.score, base.score)
		})
	}
}

func TestSmartAskShapeKeysOffEqualUnset(t *testing.T) {
	t.Parallel()
	on := true
	for _, l := range evalLayouts {
		for _, s := range topSets(t) {
			t.Run(l.name+"/"+s.name, func(t *testing.T) {
				t.Parallel()
				for _, classifier := range []string{smartClassifierV1, smartClassifierV2} {
					mut := func(c *SmartRouterConfig) {
						c.Classifier = classifier
						c.MaxTokensHints = &on
						c.AskTextCap = 0
					}
					legacy := askShapeRouter(t, func(c *SmartRouterConfig) { c.Classifier = classifier })
					keyed := askShapeRouter(t, mut)
					for _, fx := range s.fixtures {
						want := classifySmart(legacy, fx.Request, fx.endpoint())
						got := classifySmart(keyed, fx.Request, fx.endpoint())
						assert.Equal(t, want.score, got.score, "%s %s score", classifier, fx.ID)
						assert.Equal(t, want.rank, got.rank, "%s %s rank", classifier, fx.ID)
					}
				}
			})
		}
	}
}

func TestSmartAskTextCap(t *testing.T) {
	t.Parallel()
	long := askShapeLongAsk()
	require.Greater(t, len(long), 8000)
	tests := []struct {
		name      string
		ask       string
		cap       int
		wantCut   bool
		wantRunes bool
	}{
		{name: "design word past the cap is not read", ask: long, cap: 1024, wantCut: true},
		{name: "design word under the cap is unchanged", ask: askShapeDesign, cap: 1024},
		{name: "cap at the minimum", ask: long, cap: minSmartAskTextCap, wantCut: true},
		{name: "cap larger than the ask is unchanged", ask: long, cap: smartTextCap},
		{name: "multibyte prose is cut on a rune boundary", ask: strings.Repeat("é", 2000), cap: 257, wantRunes: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			capped := askShapeRouter(t, func(c *SmartRouterConfig) { c.AskTextCap, c.AskTextTail = tc.cap, new(bool) })
			plain := askShapeRouter(t, nil)
			req := floorCauseRequest(tc.ask, nil)
			cf := capped.extractV2(req, cacheEndpointChat)
			pf := plain.extractV2(req, cacheEndpointChat)
			if tc.wantRunes {
				assert.LessOrEqual(t, len(cf.prose), tc.cap)
				assert.True(t, strings.ToValidUTF8(cf.prose, "") == cf.prose, "cut prose stays valid UTF-8")
				return
			}
			got := classifySmart(capped, req, cacheEndpointChat)
			want := classifySmart(plain, req, cacheEndpointChat)
			if !tc.wantCut {
				assert.Equal(t, pf.intent, cf.intent)
				assert.Equal(t, want.score, got.score)
				return
			}
			assert.LessOrEqual(t, len(cf.prose), tc.cap)
			assert.Equal(t, smartIntentDesign, pf.intent, "the uncapped ask reads as design")
			assert.NotEqual(t, smartIntentDesign, cf.intent, "the capped ask no longer reads the design wording")
			assert.Less(t, got.score, want.score)
			assert.Equal(t, len(tc.ask), cf.askBytes, "askBytes is the raw ask length, not the capped one")
		})
	}
}

func TestSmartAskTextCapValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		wantErr string
		cap     int
	}{
		{name: "unset", cap: 0},
		{name: "minimum", cap: minSmartAskTextCap},
		{name: "default", cap: smartTextCap},
		{name: "below the minimum", cap: minSmartAskTextCap - 1, wantErr: "askTextCap must be 0 or between"},
		{name: "above the default", cap: smartTextCap + 1, wantErr: "askTextCap must be 0 or between"},
		{name: "negative", cap: -1, wantErr: "askTextCap must be 0 or between"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := &SmartRouterConfig{AskTextCap: tc.cap, Tiers: []SmartRouterTier{{Name: "a", Models: []string{"a/x"}}}}
			rt, err := compileSmartRouter("smart/auto", cfg, nil)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.cap, rt.askTextCap)
		})
	}
}

func TestSmartAskShapeCompile(t *testing.T) {
	t.Parallel()
	off := false
	rt := askShapeRouter(t, func(c *SmartRouterConfig) { c.MaxTokensHints = &off })
	assert.True(t, rt.ignoreMaxTokens)
	assert.False(t, askShapeRouter(t, nil).ignoreMaxTokens)
}

func TestSmartAskSize(t *testing.T) {
	t.Parallel()
	tests := []struct {
		want string
		n    int
	}{
		{"lt200", 0},
		{"lt200", 199},
		{"lt1k", 200},
		{"lt1k", 999},
		{"lt4k", 1000},
		{"lt4k", 3999},
		{"lt16k", 4000},
		{"lt16k", 15999},
		{"ge16k", 16000},
		{"ge16k", 1 << 30},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%d", tc.n), func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, smartAskSize(tc.n))
		})
	}
}

func TestSmartAskIntentLabel(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "none", smartAskIntent(""))
	for _, name := range smartIntentNames {
		assert.Equal(t, name, smartAskIntent(name))
	}
}

func TestSmartClassifyAskShape(t *testing.T) {
	t.Parallel()
	strip := askShapeRouter(t, func(c *SmartRouterConfig) { c.AskStripTags = []string{stripTag} })
	v1 := askShapeRouter(t, func(c *SmartRouterConfig) { c.Classifier = smartClassifierV1 })
	wrapped := floorCauseRequest("<"+stripTag+">"+strings.Repeat("x", 500)+"</"+stripTag+">fix the bug in parse.go", nil)
	tests := []struct {
		rt         *smartRouter
		req        map[string]any
		name       string
		wantIntent string
		wantBytes  int
	}{
		{name: "v2 counts the ask after stripping", rt: strip, req: wrapped, wantIntent: "debug", wantBytes: len("fix the bug in parse.go")},
		{name: "v2 without strip counts the wrapper", rt: askShapeRouter(t, nil), req: wrapped, wantIntent: "debug", wantBytes: len("<"+stripTag+">") + 500 + len("</"+stripTag+">fix the bug in parse.go")},
		{name: "v1 has no intent", rt: v1, req: floorCauseRequest(askShapeTrivial, nil), wantIntent: "", wantBytes: len(askShapeTrivial)},
		{name: "no user text has no ask", rt: strip, req: map[string]any{"messages": []any{}}, wantIntent: "", wantBytes: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := classifySmart(tc.rt, tc.req, cacheEndpointChat)
			assert.Equal(t, tc.wantIntent, got.intent)
			assert.Equal(t, tc.wantBytes, got.askBytes)
		})
	}
}

func TestRouterAskMetric(t *testing.T) {
	t.Parallel()
	s := newRouterStats()
	var nilStats *routerStats
	nilStats.addAsk(routerAskKey{})
	assert.Empty(t, nilStats.askSnapshot())
	assert.Empty(t, s.askSnapshot(), "no series before the first attempt")
	k := routerAskKey{router: "auto", tier: "mid", intent: "edit", size: "lt1k"}
	s.addAsk(k)
	s.addAsk(k)
	assert.Equal(t, int64(2), s.askSnapshot()[k])
}

func TestRouterAskMetricExposition(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		plan     *routerPlan
		want     string
		wantNone bool
		attempt  int
	}{
		{name: "first attempt counts", plan: askMetricPlan("edit", "lt1k"), want: `llmgateway_router_ask_total{router="r",tier="t0",intent="edit",size="lt1k"} 1`},
		{name: "intent none", plan: askMetricPlan("none", "ge16k"), want: `llmgateway_router_ask_total{router="r",tier="t0",intent="none",size="ge16k"} 1`},
		{name: "later attempt counts nothing", plan: askMetricPlan("edit", "lt1k"), attempt: 1, wantNone: true},
		{name: "tierless router has no ask", plan: askMetricPlan("", ""), wantNone: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := newDecisionFixture(t, 3, "", okHandler).g
			g.cfg.Metrics = &MetricsConfig{Enabled: true}
			assert.NotContains(t, scrape(g), "llmgateway_router_ask_total", "no series before the first attempt")
			g.recordRouterAttempt(tc.plan, tc.attempt, cacheEndpointChat, nil)
			out := scrape(g)
			if tc.wantNone {
				assert.NotContains(t, out, "llmgateway_router_ask_total{")
				return
			}
			assert.Contains(t, out, tc.want)
			assert.NotContains(t, out, `llmgateway_router_ask_total{router="r",tier="t0",reason`)
			for _, line := range strings.Split(out, "\n") {
				if strings.HasPrefix(line, "llmgateway_router_ask_total{") {
					assert.NotContains(t, line, "reason=")
				}
			}
		})
	}
}

func askMetricPlan(intent, size string) *routerPlan {
	return &routerPlan{router: "r", reason: "score", startTier: "t0", askIntent: intent, askSize: size,
		entries: []routerPlanEntry{{tier: "t0"}, {tier: "t1"}}}
}

func TestAdminRouterAskShapeView(t *testing.T) {
	t.Parallel()
	off := false
	cfg := adminRouterTestConfig()
	cfg.SmartRouters["auto"].MaxTokensHints = &off
	cfg.SmartRouters["auto"].AskTextCap = 1024
	cfg.SmartRouters["auto"].MathStrict = true
	_, gw := newAdminGatewayHandle(t, cfg)
	views := gw.buildAdminRouterViews()
	require.Len(t, views, 2)
	var changed, plain int
	for _, v := range views {
		if !v.MaxTokensHints {
			changed++
			assert.Equal(t, 1024, v.AskTextCap)
			assert.True(t, v.MathStrict)
			continue
		}
		plain++
		assert.Zero(t, v.AskTextCap)
		assert.False(t, v.MathStrict)
	}
	assert.Equal(t, 1, changed)
	assert.Equal(t, 1, plain)
}
