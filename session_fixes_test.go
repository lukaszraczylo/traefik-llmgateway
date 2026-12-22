package traefikllmgateway

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionAskHash_WholeAsk(t *testing.T) {
	t.Parallel()
	preamble := strings.Repeat("Please read this shared preamble. ", 400)
	hashOf := func(ask string) int {
		f := extractSmartV2Cap(sessionReq("u1", ask), cacheEndpointChat, nil, 256, false)
		return smartAskHash(&f)
	}
	assert.NotEqual(t, hashOf(preamble+"Now translate it."), hashOf(preamble+"Now summarise it."))
	assert.Equal(t, hashOf(preamble+"a"), hashOf(preamble+"a"))
}

func TestSessionDerivedKey_StripsTagsAndKeepsTheWholeFirstMessage(t *testing.T) {
	gw, rt, _ := sessionGateway(t, func(rc *SmartRouterConfig) { rc.AskStripTags = []string{"system-reminder"} })
	key := func(first string) string {
		req := map[string]any{"messages": []any{map[string]any{"role": "user", "content": first}}}
		f := rt.extractV2(req, cacheEndpointChat)
		return gw.routerSessions.open(rt, req, &f, nil, nil).key
	}
	assert.Equal(t, key("<system-reminder>turn one</system-reminder>\nfix the bug"), key("<system-reminder>turn two</system-reminder>\nfix the bug"))
	long := strings.Repeat("x", 3000)
	assert.NotEqual(t, key(long+"one"), key(long+"two"))
}

func TestSessionOutcome_BadPinsAboveTheServingTier(t *testing.T) {
	t.Parallel()
	s, changed := smartSessionOutcome(smartSession{found: true}, 0, 2, 3, false, true)
	assert.True(t, changed)
	assert.Equal(t, 3, s.pin)
}

func TestSessionRegenerate_NeedsAnAnsweredAsk(t *testing.T) {
	ask := sessionReq("u1", "hi")
	for name, tc := range map[string]struct {
		reason string
		served bool
	}{
		"retry after a failure":  {served: false},
		"repeat after an answer": {served: true, reason: smartReasonBump},
	} {
		t.Run(name, func(t *testing.T) {
			gw, rt, _ := sessionGateway(t, nil)
			first := planOf(t, gw, rt, ask)
			gw.onRouterOutcome(first, 0, tc.served, false)
			second := planOf(t, gw, rt, ask)
			if tc.served {
				assert.Equal(t, tc.reason, second.reason)
				gw.onRouterOutcome(second, 0, false, false)
				third := planOf(t, gw, rt, ask)
				assert.Equal(t, second.startTier, third.startTier, "a failed regenerate does not count twice")
				return
			}
			assert.Equal(t, first.startTier, second.startTier)
			assert.NotEqual(t, smartReasonBump, second.reason)
		})
	}
	t.Run("parallel identical requests", func(t *testing.T) {
		gw, rt, _ := sessionGateway(t, nil)
		first := planOf(t, gw, rt, ask)
		second := planOf(t, gw, rt, ask)
		assert.Equal(t, first.startTier, second.startTier)
	})
}

func TestSessionValueAnswered_DecodesAcrossVersions(t *testing.T) {
	t.Parallel()
	old, ok := smartSessionDecode([]byte("v1|1|1|0|0|5|3|2147483647|100|100"))
	require.True(t, ok)
	assert.False(t, old.answered)
	assert.Equal(t, 2147483647, old.askHash)

	in := smartSession{pin: 1, askHash: 2147483647, answered: true, askAt: 1, seenAt: 2}
	b := smartSessionEncode(in)
	assert.Regexp(t, `^v1(\|\d+){9}$`, string(b), "an older instance accepts the shape")
	out, ok := smartSessionDecode(b)
	require.True(t, ok)
	in.found = true
	assert.Equal(t, in, out)
}
