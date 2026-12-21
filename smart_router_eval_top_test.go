package traefikllmgateway

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	evalTopGlob = "testdata/router_fixtures_top/*.json"
	topRank     = 2
	topMidMax   = 2
	topAskCap   = 1024
)

// topAskShapeVariants are the combined ask-shape variants a gated set must route without extra under-routes.
var topAskShapeVariants = map[string]bool{"maxTok+cap": true, "maxTok+cap+t0": true, "mathStrict": true, "mathStrict+shape": true}

func topAskShape(rt *smartRouter) {
	rt.ignoreMaxTokens = true
	rt.askTextCap = topAskCap
}

type topSet struct {
	name     string
	fixtures []routerFixture
	gated    bool
}

type topGroupStat struct {
	n, top, topOverMid, restricted int
}

type topMeasure struct {
	groups      map[string]*topGroupStat
	reasonN     map[string]int
	reasonTop   map[string]int
	total       topGroupStat
	under, over int
}

// topVariant rewrites a request and optionally adjusts the router before classification.
type topVariant struct {
	request func(map[string]any) map[string]any
	router  func(*smartRouter)
	name    string
}

func topCloneRequest(tb testing.TB, req map[string]any) map[string]any {
	tb.Helper()
	raw, err := json.Marshal(req)
	require.NoError(tb, err)
	var out map[string]any
	require.NoError(tb, json.Unmarshal(raw, &out))
	return out
}

func topMapStrings(v any, fn func(string) string) any {
	switch x := v.(type) {
	case string:
		return fn(x)
	case []any:
		for i := range x {
			x[i] = topMapStrings(x[i], fn)
		}
	case map[string]any:
		for k := range x {
			x[k] = topMapStrings(x[k], fn)
		}
	}
	return v
}

func topMarkerNeutraliser() func(string) string {
	parts := make([]string, len(smartReasoningMarkers))
	for i, m := range smartReasoningMarkers {
		parts[i] = regexp.QuoteMeta(m)
	}
	re := regexp.MustCompile("(?i)" + strings.Join(parts, "|"))
	return func(s string) string {
		return re.ReplaceAllStringFunc(s, func(m string) string { return strings.Repeat("_", len(m)) })
	}
}

func topVariants(tb testing.TB) []topVariant {
	tb.Helper()
	neutral := topMarkerNeutraliser()
	return []topVariant{
		{name: "baseline"},
		{name: "riskZ=0", router: func(rt *smartRouter) { rt.riskZ = 0 }},
		{name: "reasoningHints=off", router: func(rt *smartRouter) { rt.ignoreHints = true }},
		{name: "relaxMarkerFloor", router: func(rt *smartRouter) { rt.relaxMarkerFloor = true }},
		{name: "hints-off+relax", router: func(rt *smartRouter) { rt.ignoreHints, rt.relaxMarkerFloor = true, true }},
		{name: "mathStrict", router: func(rt *smartRouter) { rt.mathStrict = true }},
		{name: "mathStrict+shape", router: func(rt *smartRouter) {
			topAskShape(rt)
			rt.mathStrict = true
		}},
		{name: "maxTokens=off", router: func(rt *smartRouter) { rt.ignoreMaxTokens = true }},
		{name: "askCap=1024", router: func(rt *smartRouter) { rt.askTextCap = topAskCap }},
		{name: "maxTok+cap", router: topAskShape},
		{name: "maxTok+cap+t0", router: func(rt *smartRouter) {
			topAskShape(rt)
			rt.weights.tools = 0
		}},
		{name: "no-thinking", request: func(r map[string]any) map[string]any {
			delete(r, "thinking")
			delete(r, "reasoning_effort")
			return r
		}},
		{name: "no-markers", request: func(r map[string]any) map[string]any {
			topMapStrings(r["messages"], neutral)
			topMapStrings(r["system"], neutral)
			return r
		}},
		{name: "no-tools", request: func(r map[string]any) map[string]any {
			delete(r, "tools")
			return r
		}},
	}
}

func topMeasureSet(tb testing.TB, mins [3]int, v topVariant, fixtures []routerFixture) topMeasure {
	tb.Helper()
	rt := evalRouter(tb, mins, smartClassifierV2)
	if v.router != nil {
		v.router(rt)
	}
	m := topMeasure{groups: map[string]*topGroupStat{}, reasonN: map[string]int{}, reasonTop: map[string]int{}}
	for _, fx := range fixtures {
		if strings.Contains(fx.Notes, evalSessionNote) {
			continue
		}
		req := fx.Request
		if v.request != nil {
			req = v.request(topCloneRequest(tb, req))
		}
		c := classifySmart(rt, req, fx.endpoint())
		g := m.groups[fx.Group]
		if g == nil {
			g = &topGroupStat{}
			m.groups[fx.Group] = g
		}
		isTop := c.rank == topRank
		restricted := fx.MaxTier < topMidMax
		for _, s := range []*topGroupStat{g, &m.total} {
			s.n++
			s.top += boolInt(isTop)
			s.restricted += boolInt(restricted)
			s.topOverMid += boolInt(isTop && restricted)
		}
		m.reasonN[c.reason]++
		m.reasonTop[c.reason] += boolInt(isTop)
		m.under += boolInt(c.rank < fx.MinTier)
		m.over += boolInt(c.rank > fx.MaxTier)
	}
	return m
}

func topPct(part, whole int) string {
	if whole == 0 {
		return "-"
	}
	return fmt.Sprintf("%d%%", part*100/whole)
}

func (m topMeasure) table(set string) string {
	names := make([]string, 0, len(m.groups))
	for g := range m.groups {
		names = append(names, g)
	}
	sort.Strings(names)
	var b strings.Builder
	line := func(label string, s topGroupStat) {
		fmt.Fprintf(&b, "  %-16s %-11s n=%-3d top=%-3d topShare=%-4s maxTier<2=%-3d topOverMid=%d\n", set, label, s.n, s.top, topPct(s.top, s.n), s.restricted, s.topOverMid)
	}
	for _, g := range names {
		line(g, *m.groups[g])
	}
	line("TOTAL", m.total)
	reasons := make([]string, 0, len(m.reasonN))
	for r := range m.reasonN {
		reasons = append(reasons, r)
	}
	sort.Strings(reasons)
	for _, r := range reasons {
		fmt.Fprintf(&b, "  %-16s reason=%-9s n=%-3d top=%-3d topShare=%s\n", set, r, m.reasonN[r], m.reasonTop[r], topPct(m.reasonTop[r], m.reasonN[r]))
	}
	return b.String()
}

func topSets(tb testing.TB) []topSet {
	tb.Helper()
	return []topSet{
		{"main", loadRouterFixtures(tb), true},
		{"dev", loadRouterFixturesGlob(tb, evalDevGlob), true},
		{"holdout2", loadRouterFixturesGlob(tb, evalHoldout2Glob), true},
		{"holdout3", loadRouterFixturesGlob(tb, evalHoldout3Glob), true},
		{"top-new", loadRouterFixturesGlob(tb, evalTopGlob), false},
	}
}

// TestRouterTopShareReport logs top-tier share and over-selection per set and group; it asserts nothing about the numbers.
func TestRouterTopShareReport(t *testing.T) {
	t.Parallel()
	sets := topSets(t)
	for _, l := range evalLayouts {
		t.Run(l.name, func(t *testing.T) {
			var b strings.Builder
			for _, s := range sets {
				require.NotEmpty(t, s.fixtures, s.name)
				b.WriteString(topMeasureSet(t, l.mins, topVariant{name: "baseline"}, s.fixtures).table(s.name))
			}
			t.Logf("layout %v v2 top share:\n%s", l.mins, b.String())
		})
	}
}

// TestRouterTopAblation re-runs the measurement with one factor disabled at a time.
func TestRouterTopAblation(t *testing.T) {
	t.Parallel()
	sets := topSets(t)
	variants := topVariants(t)
	for _, l := range evalLayouts {
		t.Run(l.name, func(t *testing.T) {
			var b strings.Builder
			for _, s := range sets {
				base := topMeasureSet(t, l.mins, variants[0], s.fixtures)
				if s.gated {
					assert.LessOrEqual(t, base.under*100, evalMaxUnderPct*base.total.n, "%s baseline under-route", s.name)
				}
				for _, v := range variants {
					m := topMeasureSet(t, l.mins, v, s.fixtures)
					if s.gated && topAskShapeVariants[v.name] {
						assert.LessOrEqual(t, m.under*100, evalMaxUnderPct*m.total.n, "%s %s under-route", s.name, v.name)
					}
					fmt.Fprintf(&b, "  %-9s %-12s n=%-3d top=%-3d maxTier<2=%-3d topOverMid=%-3d under=%-2d over=%-3d dTopOverMid=%+d dUnder=%+d\n",
						s.name, v.name, m.total.n, m.total.top, m.total.restricted, m.total.topOverMid, m.under, m.over,
						m.total.topOverMid-base.total.topOverMid, m.under-base.under)
				}
			}
			t.Logf("layout %v v2 ablation:\n%s", l.mins, b.String())
		})
	}
}

func TestRouterTopFixturesSchema(t *testing.T) {
	t.Parallel()
	ids := map[string]bool{}
	for _, fx := range loadRouterFixturesGlob(t, evalTopGlob) {
		assert.False(t, ids[fx.ID], "duplicate id %s", fx.ID)
		ids[fx.ID] = true
		assert.NotEmpty(t, fx.Notes, fx.ID)
		assert.True(t, fx.MinTier >= 0 && fx.MinTier <= fx.MaxTier && fx.MaxTier <= topRank, "%s tier range", fx.ID)
		assert.NotEmpty(t, fx.Request["messages"], fx.ID)
	}
	assert.NotEmpty(t, ids)
}
