package traefikllmgateway

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSmartMathHits(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		padded  string
		symbols string
		want    []string
		strict  bool
	}{
		{name: "none", padded: " rename the variable", want: nil},
		{name: "one marker", padded: " prove it", want: []string{"prove"}},
		{name: "several markers keep list order", padded: " derive the closed form and prove it", want: []string{"prove", "derive", "closed form"}},
		{name: "formula symbol", padded: " solve", symbols: "$$x$$", want: []string{"sym_dollar"}},
		{name: "marker and symbol", padded: " show that x", symbols: "x ≤ y", want: []string{"show that", "sym_leq"}},
		{name: "f(x inside an identifier counts when lax", padded: " if(x > 0)", symbols: "if(x > 0)", want: []string{"sym_fx"}},
		{name: "f(x inside an identifier is no symbol when strict", padded: " if(x > 0)", symbols: "if(x > 0)", strict: true},
		{name: "f(x at a word start counts when strict", padded: " let", symbols: "let f(x) = 2x", want: []string{"sym_fx"}, strict: true},
		{name: "f(x after a dot is no symbol when strict", padded: " call", symbols: "call obj.f(x)", strict: true},
		{name: "f(x at the start counts when strict", padded: " f", symbols: "f(x) = 1", want: []string{"sym_fx"}, strict: true},
		{name: "improve is not prove", padded: " improve the loop", want: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, smartMathHits(tc.padded, smartMathSymbolHits(tc.symbols, tc.strict)))
		})
	}
}

func TestSmartWeakMathHit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		hits []string
		want bool
	}{
		{name: "no hits", want: false},
		{name: "one weak marker", hits: []string{"derive"}, want: true},
		{name: "one strong marker", hits: []string{"prove"}, want: false},
		{name: "one symbol", hits: []string{"sym_leq"}, want: false},
		{name: "two weak markers", hits: []string{"derive", "converge"}, want: false},
		{name: "weak marker and strong marker", hits: []string{"prove", "derive"}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, smartWeakMathHit(tc.hits))
		})
	}
}

func TestSmartMathStrictRouting(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		ask        string
		wantLax    string
		wantStrict string
	}{
		{name: "if(x in code is not math", ask: "Why does `if(x > 0)` log twice in the handler?", wantLax: "math", wantStrict: "debug"},
		{name: "a single weak marker is not math", ask: "Please derive the struct name from the file name.", wantLax: "math", wantStrict: "unknown"},
		{name: "a real proof stays math", ask: "Prove that the sum of two even numbers is even.", wantLax: "math", wantStrict: "math"},
		{name: "a formula at a word start stays math", ask: "Let f(x) = x^2 and find the critical point.", wantLax: "math", wantStrict: "math"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, strict := range []bool{false, true} {
				rt := evalRouter(t, evalLayouts[0].mins, smartClassifierV2)
				rt.mathStrict = strict
				c := classifySmart(rt, floorCauseRequest(tc.ask, nil), cacheEndpointChat)
				want := tc.wantLax
				if strict {
					want = tc.wantStrict
				}
				assert.Equal(t, want, c.intent, "strict=%v", strict)
			}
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
