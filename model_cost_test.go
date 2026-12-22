package traefikllmgateway

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModelCostCounter(t *testing.T) {
	scoped := []limitScope{{kind: "user", id: "u"}, {kind: kindModel, id: "p/org/m"}}
	for _, tc := range []struct {
		name     string
		provider string
		cached   string
		scopes   []limitScope
		want     []modelCostTotals
		u        usage
		cost     int64
	}{
		{"served model", "p", "", scoped, []modelCostTotals{{provider: "p", model: "org/m", micros: 5, prompt: 3, completion: 4}}, usage{prompt: 3, completion: 4}, 5},
		{"no model scope", "p", "", scoped[:1], []modelCostTotals{{provider: "p", model: "other", micros: 2, prompt: 1}}, usage{prompt: 1}, 2},
		{"cache replay", "p", "p/c", scoped[:1], []modelCostTotals{{provider: "p", model: "c", micros: 1, prompt: 2}}, usage{prompt: 2}, 1},
		{"cost only", "p", "", scoped, []modelCostTotals{{provider: "p", model: "org/m", micros: 7}}, usage{}, 7},
		{"nothing billed", "p", "", scoped, []modelCostTotals{}, usage{}, 0},
		{"no provider", "", "", scoped, []modelCostTotals{}, usage{prompt: 1}, 1},
		{"limit-exempt", "p", "", []limitScope{{kind: "user", id: "u", noCount: true}, {kind: kindModel, id: "p/m", noCount: true}}, []modelCostTotals{}, usage{prompt: 1}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c modelCostCounter
			c.add(tc.provider, tc.scopes, tc.cached, tc.u, tc.cost)
			assert.Equal(t, tc.want, c.snapshot())
		})
	}
}

func TestModelCostCounterBoundsSeries(t *testing.T) {
	var c modelCostCounter
	for i := range maxModelCostSeries + 10 {
		c.add("p", []limitScope{{kind: kindModel, id: fmt.Sprintf("p/m%d", i)}}, "", usage{prompt: 1}, 1)
	}
	snaps := c.snapshot()
	require.Len(t, snaps, maxModelCostSeries+1)
	var micros int64
	for _, s := range snaps {
		micros += s.micros
	}
	assert.EqualValues(t, maxModelCostSeries+10, micros)
}

func TestModelCostCounterWrite(t *testing.T) {
	var c modelCostCounter
	m := &metricWriter{}
	c.write(m)
	assert.Empty(t, m.buf.String())
	c.add("p", []limitScope{{kind: kindModel, id: "p/m"}}, "", usage{prompt: 3, completion: 4}, 5)
	c.write(m)
	out := m.buf.String()
	assert.Contains(t, out, `llmgateway_model_cost_micro_usd_total{provider="p",model="m"} 5`)
	assert.Contains(t, out, `llmgateway_model_tokens_total{provider="p",model="m",direction="prompt"} 3`)
	assert.Contains(t, out, `llmgateway_model_tokens_total{provider="p",model="m",direction="completion"} 4`)
}

// The gateway prices every call of oneHourGateway, so the sums are not zero.
func TestModelCostMetrics_SumEqualsUserBill(t *testing.T) {
	for _, tc := range []struct {
		name   string
		path   string
		stream bool
	}{
		{"passthrough JSON", "/anthropic/v1/messages", false},
		{"passthrough SSE", "/anthropic/v1/messages", true},
		{"messages", messagesPath, false},
		{"priced chat", "/v1/chat/completions", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw := oneHourGateway(t, nil, 100)
			for range 2 {
				require.Equal(t, http.StatusOK, oneHourCall(gw, tc.path, tc.stream).Code)
			}
			var micros, prompt, completion int64
			for _, s := range gw.limiter.modelCosts.snapshot() {
				assert.Equal(t, "claude-test", s.model)
				micros, prompt, completion = micros+s.micros, prompt+s.prompt, completion+s.completion
			}
			billed := gw.limiter.currentUsage([]limitScope{{kind: "user", id: "alice"}})[0]
			assert.Positive(t, micros)
			assert.Equal(t, billed.costPerDayMicros, micros)
			assert.Equal(t, billed.tokensInPerDay, prompt)
			assert.Equal(t, billed.tokensOutPerDay, completion)
			assert.Contains(t, string(gw.renderMetrics()), `llmgateway_model_cost_micro_usd_total{provider="anthropic",model="claude-test"}`)
		})
	}
}

func TestModelCostMetrics_Off(t *testing.T) {
	off := false
	gw := oneHourGateway(t, nil, 100)
	gw.cfg.Metrics = &MetricsConfig{Enabled: true, StateMetrics: &off}
	require.Equal(t, http.StatusOK, oneHourCall(gw, messagesPath, false).Code)
	assert.NotContains(t, string(gw.renderMetrics()), "llmgateway_model_")
}
