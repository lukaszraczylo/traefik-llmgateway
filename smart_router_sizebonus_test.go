package traefikllmgateway

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var deployedMins = []int{0, 150, 350}

func sizeBonusOff(c *SmartRouterConfig) {
	off := false
	c.SizeBonus = &off
}

// agentSessionReq is a request with tools, 30 earlier messages and a prompt above 32000 tokens.
func agentSessionReq(ask string) map[string]any {
	const history = 30
	msgs := make([]any, 0, history+1)
	for i := 0; i < history; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, map[string]any{"role": role, "content": "earlier turn " + strings.Repeat("x", 5000)})
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": ask})
	return map[string]any{"messages": msgs, "tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "bash"}}}}
}

func TestSmartSizeBonus(t *testing.T) {
	t.Parallel()
	bigPrompt := 4*smartBonusPromptTokens + 8
	tests := []struct {
		name    string
		f       smartFeatures
		routine bool
		want    int
	}{
		{name: "small request", f: smartFeatures{}, want: 0},
		{name: "prompt at the limit", f: smartFeatures{promptBytes: 4 * smartBonusPromptTokens}, want: 0},
		{name: "prompt above the limit", f: smartFeatures{promptBytes: bigPrompt}, want: smartBonusPrompt},
		{name: "history at the limit", f: smartFeatures{msgCount: smartLongHistory}, want: 0},
		{name: "history above the limit", f: smartFeatures{msgCount: smartLongHistory + 1}, want: smartBonusHistory},
		{name: "both", f: smartFeatures{promptBytes: bigPrompt, msgCount: smartLongHistory + 1}, want: smartBonusPrompt + smartBonusHistory},
		{name: "routine tool step skips the history points", f: smartFeatures{promptBytes: bigPrompt, msgCount: smartLongHistory + 1}, routine: true, want: smartBonusPrompt},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, smartSizeBonus(&tt.f, tt.routine))
		})
	}
}

// TestSizeBonusConformance pins the constants and the smartScaled values that
// formal/Gateway/SmartRouterV2.lean (section "Size bonus") depends on.
func TestSizeBonusConformance(t *testing.T) {
	t.Parallel()
	assert.Equal(t, 32000, smartBonusPromptTokens)
	assert.Equal(t, 60, smartBonusPrompt)
	assert.Equal(t, 20, smartLongHistory)
	assert.Equal(t, 40, smartBonusHistory)
	assert.Equal(t, 150, smartRefBoundary)
	assert.Equal(t, 200, smartRefSpan)

	narrow := v2Router(t, []int{0, 300, 400}, nil)
	assert.Equal(t, 152, smartScaled(narrow, 76, 250), "below the first boundary a point follows that boundary")
	assert.Equal(t, 38, smartScaled(narrow, 76, 330), "above it a point follows the span to the top boundary")
	assert.Equal(t, 80, smartScaled(narrow, 40, 250))
	assert.Equal(t, 2, smartTierForScore(narrow, 250+152), "sizeBonus_off_can_raise_on_narrow_top: without the bonus")
	assert.Equal(t, 1, smartTierForScore(narrow, 330+38), "sizeBonus_off_can_raise_on_narrow_top: with the bonus")

	deployed := v2Router(t, deployedMins, nil)
	assert.Equal(t, 76, smartScaled(deployed, 76, 100))
	assert.Equal(t, 76, smartScaled(deployed, 76, 200), "the deployed layout scales both sides alike")
}

func TestCompileSmartRouter_SizeBonus(t *testing.T) {
	t.Parallel()
	on := true
	tests := []struct {
		mut  func(*SmartRouterConfig)
		name string
		want bool
	}{
		{name: "absent keeps the bonus", mut: nil, want: true},
		{name: "explicit true", mut: func(c *SmartRouterConfig) { c.SizeBonus = &on }, want: true},
		{name: "explicit false", mut: sizeBonusOff, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, v2Router(t, deployedMins, tt.mut).sizeBonus)
		})
	}
	t.Run("a router with models refuses the key", func(t *testing.T) {
		t.Parallel()
		cfg := &SmartRouterConfig{Models: []string{"a/m0", "a/m1"}}
		sizeBonusOff(cfg)
		_, err := compileSmartRouter("pool", cfg, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "sizeBonus needs tiers")
	})
}

func TestScoreSmartV2_SizeBonusKey(t *testing.T) {
	t.Parallel()
	on := v2Router(t, deployedMins, nil)
	off := v2Router(t, deployedMins, sizeBonusOff)
	known := smartSessionHint{found: true}
	tests := []struct {
		name            string
		ask             string
		wantOn, wantOff int
	}{
		{name: "debug ask", ask: "fix the failing test in auth.go", wantOn: 2, wantOff: 1},
		{name: "edit ask with a code marker", ask: "write a unit test for the parser", wantOn: 2, wantOff: 1},
		{name: "question about code", ask: "what does this function do?", wantOn: 2, wantOff: 1},
		{name: "plain edit ask stays mid", ask: "rename variable foo to bar in utils.py", wantOn: 1, wantOff: 1},
		{name: "thanks drops to the first tier", ask: "thanks", wantOn: 1, wantOff: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := extractSmartV2(agentSessionReq(tt.ask), cacheEndpointChat)
			vOn := scoreSmartV2(on, &f, on.weights, known)
			vOff := scoreSmartV2(off, &f, off.weights, known)
			assert.Equal(t, tt.wantOn, vOn.rank, "with the bonus")
			assert.Equal(t, tt.wantOff, vOff.rank, "without the bonus")
			assert.Equal(t, smartBonusPrompt+smartBonusHistory, vOn.score-vOff.score, "the key removes exactly the two size bonuses")
		})
	}
	t.Run("a small request scores the same", func(t *testing.T) {
		t.Parallel()
		f := extractSmartV2(chatMsgs(msg("user", "fix the failing test in auth.go")), cacheEndpointChat)
		assert.Equal(t, scoreSmartV2(on, &f, on.weights, known), scoreSmartV2(off, &f, off.weights, known))
	})
	t.Run("the other shape bonuses stay", func(t *testing.T) {
		t.Parallel()
		f := smartFeatures{found: true, prose: "write", lower: "write", jsonMode: smartJSONSchema, promptBytes: 4*smartBonusPromptTokens + 8}
		vOn := scoreSmartV2(on, &f, on.weights, known)
		vOff := scoreSmartV2(off, &f, off.weights, known)
		assert.Equal(t, smartBonusPrompt, vOn.score-vOff.score)
		assert.GreaterOrEqual(t, vOff.score, smartBonusSchema)
	})
}

// TestRouterFixturesSizeBonusOff runs every eval fixture with the key off. On the deployed layout
// the key never raises a tier (sizeBonus_off_never_raises); the under-route gate must still hold.
func TestRouterFixturesSizeBonusOff(t *testing.T) {
	t.Parallel()
	for _, glob := range []string{evalFixtureGlob, evalDevGlob, evalHoldout2Glob, evalHoldout3Glob} {
		fixtures := loadRouterFixturesGlob(t, glob)
		on := v2Router(t, deployedMins, nil)
		off := v2Router(t, deployedMins, sizeBonusOff)
		lowered := 0
		for _, fx := range fixtures {
			if strings.Contains(fx.Notes, evalSessionNote) {
				continue
			}
			rOn := classifySmart(on, fx.Request, fx.endpoint()).rank
			rOff := classifySmart(off, fx.Request, fx.endpoint()).rank
			assert.LessOrEqual(t, rOff, rOn, "%s: turning the size bonus off must not raise the tier", fx.ID)
			if rOff < rOn {
				lowered++
			}
		}
		res := runEval(off, fixtures)
		t.Logf("%s sizeBonus=false: %d fixtures routed lower\n%s", glob, lowered, res.table())
		assert.LessOrEqual(t, res.total.under*100, evalMaxUnderPct*res.total.n, "%s under-route with the key off: %v", glob, res.total.underIDs)
		for _, g := range []string{evalGroupToolLoop, evalGroupNonEng} {
			if res.groups[g] != nil {
				assert.Zero(t, res.groups[g].under, "%s %s under-route: %v", glob, g, res.groups[g].underIDs)
			}
		}
	}
}
