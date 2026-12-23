package traefikllmgateway

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const shadowTopAsk = "What architecture and strategy would you recommend for the audit trail service"

func shadowAskConfig(rc *SmartRouterConfig) {
	rc.Classifier, rc.ShadowWeights = smartClassifierV2, zeroCodeShadow()
	rc.Session = &SmartRouterSessionConfig{Enabled: true}
}

func shadowToolTurn(id string) []map[string]any {
	return []map[string]any{
		{"role": "assistant", "tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "ls", "arguments": "{}"}}}},
		{"role": "tool", "tool_call_id": id, "content": "ok"},
	}
}

func TestShadowAsks_IgnoreSessionPinsAndToolSteps(t *testing.T) {
	gw, rt, _ := sessionGateway(t, shadowAskConfig)

	first := planOf(t, gw, rt, sessionReq("u1", shadowTopAsk))
	require.Equal(t, "t2", first.startTier)
	assert.Equal(t, []string{"t2", "t2"}, []string{first.scoreTier, first.shadowScoreTier})

	followUp := planOf(t, gw, rt, sessionReq("u1", shadowTopAsk, "Please rewrite this sentence so that it sounds friendlier: the shop is closed today"))
	assert.Equal(t, []string{"t1", "t1"}, []string{followUp.startTier, followUp.shadowTier}, "the session pin lifts both tiers")
	assert.Equal(t, []string{"t0", "t0"}, []string{followUp.scoreTier, followUp.shadowScoreTier}, "the scores alone, without the session pin")

	step := sessionReq("u2", shadowTopAsk)
	msgs, ok := step["messages"].([]any)
	require.True(t, ok)
	for _, m := range shadowToolTurn("c1") {
		msgs = append(msgs, m)
	}
	step["messages"] = msgs
	loop := planOf(t, gw, rt, step)
	assert.NotEmpty(t, loop.shadowTier, "the full matrix still counts a tool step")
	assert.Empty(t, loop.scoreTier)
	assert.Empty(t, loop.shadowScoreTier)
}

func TestShadowAsks_EmptyWithoutShadow(t *testing.T) {
	gw, rt, _ := sessionGateway(t, func(rc *SmartRouterConfig) {
		rc.Classifier, rc.ShadowClassifier = smartClassifierV2, smartShadowOff
	})
	plan := planOf(t, gw, rt, sessionReq("u1", shadowTopAsk))
	assert.Empty(t, plan.shadowTier)
	assert.Empty(t, plan.shadowScoreTier)
}

func TestShadowAsks_AdminView(t *testing.T) {
	for _, shared := range []bool{false, true} {
		name, addr := "instance", ""
		if shared {
			name, addr = "shared", newBehavioralRedisServer(t).Addr().String()
		}
		t.Run(name, func(t *testing.T) {
			cfg, closeAll := routerSharedConfig([3]int{200, 200, 200}, addr, true)
			t.Cleanup(closeAll)
			cfg.SmartRouters[routerName].Classifier = smartClassifierV2
			cfg.SmartRouters[routerName].ShadowWeights = zeroCodeShadow()
			chat, gw := syncRouterGateway(t, cfg)
			require.Equal(t, 200, chat("hello"))
			require.Equal(t, 200, chat(shadowTopAsk))

			v := routerView(t, gw)
			assert.Equal(t, name, v.Stats.Scope)
			assert.Equal(t, []adminRouterShadowView{{Live: "t0", Shadow: "t0", Count: 1}, {Live: "t2", Shadow: "t2", Count: 1}}, v.Stats.ShadowAsks)
			assert.Equal(t, v.Stats.Shadow, v.Stats.ShadowAsks, "without sessions, rules or floors both matrices agree")
		})
	}
}
