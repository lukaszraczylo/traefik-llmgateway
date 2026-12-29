package traefikllmgateway

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSmartCapAsk(t *testing.T) {
	t.Parallel()
	long := "HEAD " + strings.Repeat("zażółć ", 400) + "TAIL"
	for limit := 256; limit < 272; limit++ {
		head := smartCapAsk(long, limit, false)
		both := smartCapAsk(long, limit, true)
		assert.True(t, utf8.ValidString(head), "limit %d", limit)
		assert.True(t, utf8.ValidString(both), "limit %d", limit)
		assert.LessOrEqual(t, len(head), limit)
		assert.LessOrEqual(t, len(both), limit)
		assert.False(t, strings.HasSuffix(head, "TAIL"))
		assert.True(t, strings.HasPrefix(both, "HEAD "), "limit %d", limit)
		assert.True(t, strings.HasSuffix(both, "TAIL"), "limit %d", limit)
	}
	assert.Equal(t, "short", smartCapAsk("short", 256, true))
}

func TestAskTextTailScoresTheQuestionAfterThePaste(t *testing.T) {
	t.Parallel()
	ask := strings.Repeat("The meeting moved to the second floor room. ", 80) + "\n\nProve that the recurrence has a closed form."
	req := userReq(ask)
	base := SmartRouterConfig{Classifier: smartClassifierV2, AskTextCap: 1024, Tiers: []SmartRouterTier{
		{Name: "cheap", Models: []string{"a/x"}}, {Name: "top", MinScore: 500, Models: []string{"a/z"}},
	}}
	compile := func(askTextTail *bool) *smartRouter {
		cfg := base
		cfg.AskTextTail = askTextTail
		rt, err := compileSmartRouter("smart/auto", &cfg, nil)
		require.NoError(t, err)
		return rt
	}
	head, tail := compile(new(bool)), compile(nil)

	assert.Equal(t, "unknown", classifySmart(head, req, cacheEndpointChat).intent)
	assert.Equal(t, "math", classifySmart(tail, req, cacheEndpointChat).intent)
}

func TestAskTextTailNeedsTiers(t *testing.T) {
	t.Parallel()
	_, err := compileSmartRouter("smart/auto", &SmartRouterConfig{AskTextTail: new(bool), Models: []string{"a/x"}}, nil)
	require.ErrorContains(t, err, "askTextTail needs tiers")
}

const (
	evalLongAskGlob = "testdata/router_fixtures_longask/*.json"
	longAskLiveCap  = 1024
)

// Filler for the wrapped sets: ordinary prose the paste detector leaves in place.
var longAskFillers = []struct{ name, text string }{
	{"prose", strings.Repeat("The meeting moved to the second floor room because the usual one is being painted. Anna will bring the printed agenda.\n\n", 16)},
	{"techdoc", strings.Repeat("The billing service stores invoices in a database. The architecture has two parts. A failed nightly job is retried once.\n\n", 16)},
	{"boiler", strings.Repeat("You are running inside the company assistant. Follow the workspace rules and keep answers short and polite.\n\n", 18)},
}

type longAskTally struct{ n, t0, t1, t2, under, over int }

func (m *longAskTally) add(rank, minTier, maxTier int) {
	m.n++
	switch rank {
	case 0:
		m.t0++
	case 1:
		m.t1++
	default:
		m.t2++
	}
	if rank < minTier {
		m.under++
	}
	if rank > maxTier {
		m.over++
	}
}

func longAskMeasure(rt *smartRouter, fixtures []routerFixture) longAskTally {
	var out longAskTally
	for _, fx := range fixtures {
		if strings.Contains(fx.Notes, evalSessionNote) {
			continue
		}
		out.add(classifySmart(rt, fx.Request, fx.endpoint()).rank, fx.MinTier, fx.MaxTier)
	}
	return out
}

func (m longAskTally) row() string {
	pct := func(v int) float64 { return 100 * float64(v) / float64(m.n) }
	return fmt.Sprintf("n=%-4d tiers=%4.1f/%4.1f/%4.1f under=%4.1f%% over=%4.1f%%", m.n, pct(m.t0), pct(m.t1), pct(m.t2), pct(m.under), pct(m.over))
}

// longAskWrap puts the labelled single-turn asks of the older sets beside filler, so their labels are not new.
func longAskWrap(fixtures []routerFixture, filler string, fillerFirst bool) []routerFixture {
	var out []routerFixture
	for _, fx := range fixtures {
		msgs, _ := fx.Request["messages"].([]any)
		if len(msgs) != 1 {
			continue
		}
		msg, _ := msgs[0].(map[string]any)
		ask, isText := msg["content"].(string)
		if !isText || msg["role"] != "user" || len(ask) >= longAskLiveCap/2 {
			continue
		}
		content := ask + "\n\n" + filler
		if fillerFirst {
			content = filler + ask
		}
		req := make(map[string]any, len(fx.Request))
		for k, v := range fx.Request {
			req[k] = v
		}
		req["messages"] = []any{map[string]any{"role": "user", "content": content}}
		fx.Request = req
		out = append(out, fx)
	}
	return out
}

func longAskRouter(t *testing.T, mins [3]int, tail bool) *smartRouter {
	t.Helper()
	rt := evalRouter(t, mins, smartClassifierV2)
	rt.askTextCap, rt.askTextTail = longAskLiveCap, tail
	return rt
}

func TestRouterLongAskReport(t *testing.T) {
	if os.Getenv("ROUTER_REPORT") == "" {
		t.Skip("set ROUTER_REPORT=1 for the report")
	}
	t.Parallel()
	var older []routerFixture
	for _, glob := range []string{evalFixtureGlob, evalDevGlob, evalHoldout2Glob, evalHoldout3Glob} {
		older = append(older, loadRouterFixturesGlob(t, glob)...)
	}
	authored := loadRouterFixturesGlob(t, evalLongAskGlob)
	require.NotEmpty(t, authored)
	groups := map[string][]routerFixture{}
	for _, fx := range authored {
		groups[fx.Group] = append(groups[fx.Group], fx)
	}
	for _, l := range evalLayouts {
		var b strings.Builder
		line := func(name string, set []routerFixture) {
			for _, tail := range []bool{false, true} {
				mode := map[bool]string{false: "head", true: "headTail"}[tail]
				fmt.Fprintf(&b, "  %-32s %-8s %s\n", name, mode, longAskMeasure(longAskRouter(t, l.mins, tail), set).row())
			}
		}
		line("older unchanged (existing)", older)
		line("authored all (mine)", authored)
		for _, g := range []string{"paste-then-question", "question-then-paste", "boiler-trivial", "boiler-hard", "nonenglish"} {
			line("  "+g, groups[g])
		}
		var all, before, after []routerFixture
		for _, f := range longAskFillers {
			first, last := longAskWrap(older, f.text, true), longAskWrap(older, f.text, false)
			before, after = append(before, first...), append(after, last...)
		}
		all = append(append(all, before...), after...)
		line("wrapped: filler then ask", before)
		line("wrapped: ask then filler", after)
		line("wrapped: all", all)
		t.Logf("layout %s v2 askTextCap %d:\n%s", l.name, longAskLiveCap, b.String())
	}
}

const longAskGolden = "testdata/router_fixtures_longask/v2_defaults.golden"

// TestRouterLongAskDefaultsGolden pins score and rank of the long asks under the default sample; the v2 golden pins no cap.
func TestRouterLongAskDefaultsGolden(t *testing.T) {
	t.Parallel()
	got := map[string]map[string][]int{}
	for _, fx := range loadRouterFixturesGlob(t, evalLongAskGlob) {
		got[fx.ID] = map[string][]int{}
		for _, l := range evalLayouts {
			rt, err := compileSmartRouter("smart/auto", &SmartRouterConfig{Classifier: smartClassifierV2, AskTextCap: longAskLiveCap, Tiers: []SmartRouterTier{
				{Name: "cheap", MinScore: l.mins[0], Models: []string{"a/x"}},
				{Name: "mid", MinScore: l.mins[1], Models: []string{"a/y"}},
				{Name: "top", MinScore: l.mins[2], Models: []string{"a/z"}},
			}}, nil)
			require.NoError(t, err)
			c := classifySmart(rt, fx.Request, fx.endpoint())
			got[fx.ID][l.name] = []int{c.score, c.rank}
		}
	}
	out, err := json.MarshalIndent(got, "", " ")
	require.NoError(t, err)
	if os.Getenv("UPDATE_ROUTER_GOLDEN") != "" {
		require.NoError(t, os.WriteFile(longAskGolden, append(out, '\n'), 0o600))
	}
	want, err := os.ReadFile(longAskGolden)
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(out))
}
