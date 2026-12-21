package traefikllmgateway

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSmartMathHits(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		padded    string
		want      []string
		structHit bool
	}{
		{name: "none", padded: " rename the variable", want: nil},
		{name: "one marker", padded: " prove it", want: []string{"prove"}},
		{name: "several markers keep list order", padded: " derive the closed form and prove it", want: []string{"prove", "derive", "closed form"}},
		{name: "formula symbol", padded: " solve $$x$$", want: []string{"struct"}, structHit: true},
		{name: "marker and symbol", padded: " show that x", want: []string{"show that", "struct"}, structHit: true},
		{name: "improve is not prove", padded: " improve the loop", want: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, smartMathHits(tc.padded, tc.structHit))
		})
	}
}

func TestSmartClassifyMathHits(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ask  string
		want []string
	}{
		{name: "math ask lists its markers", ask: "Please derive the invariant of this loop.", want: []string{"derive", "invariant"}},
		{name: "non math ask lists none", ask: "Rename the variable foo to bar in main.go", want: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt := evalRouter(t, evalLayouts[0].mins, smartClassifierV2)
			c := classifySmart(rt, floorCauseRequest(tc.ask, nil), cacheEndpointChat)
			assert.Equal(t, tc.want, c.mathHits)
		})
	}
}

func TestRouterMathMarkerMetric(t *testing.T) {
	t.Parallel()
	s := newRouterStats()
	var nilStats *routerStats
	nilStats.addMathHit(routerMathKey{})
	assert.Empty(t, nilStats.mathHitSnapshot())
	assert.Empty(t, s.mathHitSnapshot(), "no series before the first attempt")
	k := routerMathKey{router: "auto", marker: "derive"}
	s.addMathHit(k)
	s.addMathHit(k)
	assert.Equal(t, int64(2), s.mathHitSnapshot()[k])
}

func TestRouterMathMarkerExposition(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		hits     []string
		want     []string
		attempt  int
		wantNone bool
	}{
		{name: "each marker counts once", hits: []string{"derive", "invariant"}, want: []string{
			`llmgateway_router_math_marker_total{router="r",marker="derive"} 1`,
			`llmgateway_router_math_marker_total{router="r",marker="invariant"} 1`}},
		{name: "later attempt counts nothing", hits: []string{"derive"}, attempt: 1, wantNone: true},
		{name: "no hits no series", hits: nil, wantNone: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := newDecisionFixture(t, 3, "", okHandler).g
			g.cfg.Metrics = &MetricsConfig{Enabled: true}
			plan := askMetricPlan("math", "lt1k")
			plan.mathHits = tc.hits
			g.recordRouterAttempt(plan, tc.attempt, cacheEndpointChat, nil)
			out := scrape(g)
			if tc.wantNone {
				assert.NotContains(t, out, "llmgateway_router_math_marker_total{")
				return
			}
			for _, line := range tc.want {
				assert.Contains(t, out, line)
			}
			for _, line := range strings.Split(out, "\n") {
				if strings.HasPrefix(line, "llmgateway_router_math_marker_total{") {
					assert.NotContains(t, line, "reason=")
				}
			}
		})
	}
}
