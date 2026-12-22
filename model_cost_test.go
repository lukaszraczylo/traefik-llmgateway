package traefikllmgateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

func ptrFloat(v float64) *float64 { return &v }

func TestCost_OneHourCacheWrite(t *testing.T) {
	u := usage{prompt: 1000, cacheWrite: 1000, cacheWrite1h: 400}
	cases := []struct {
		name  string
		model string
		price ModelPricing
		u     usage
		want  int64
	}{
		{"claude, unset: twice the input price", "anthropic/claude-x", ModelPricing{InputPerM: 3}, u, 600*3 + 400*6},
		{"claude, own 5m price is untouched", "claude-x", ModelPricing{InputPerM: 3, CacheWritePerM: ptrFloat(4)}, u, 600*4 + 400*6},
		{"claude, never below the 5m price", "claude-x", ModelPricing{InputPerM: 3, CacheWritePerM: ptrFloat(10)}, u, 1000 * 10},
		{"claude, explicit 1h wins", "claude-x", ModelPricing{InputPerM: 3, CacheWrite1hPerM: ptrFloat(3)}, u, 1000 * 3},
		{"other model keeps the 5m price", "acme/model", ModelPricing{InputPerM: 3, CacheWritePerM: ptrFloat(4)}, u, 1000 * 4},
		{"no split reported", "claude-x", ModelPricing{InputPerM: 3, CacheWritePerM: ptrFloat(4)}, usage{prompt: 1000, cacheWrite: 1000}, 1000 * 4},
		{"1h above the total is clamped", "claude-x", ModelPricing{InputPerM: 3}, usage{prompt: 100, cacheWrite: 100, cacheWrite1h: 500}, 100 * 6},
		{"negative 1h is ignored", "claude-x", ModelPricing{InputPerM: 3}, usage{prompt: 100, cacheWrite: 100, cacheWrite1h: -5}, 100 * 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			price := tc.price
			got, ok := costMicrosKnownFor(tc.model, tc.u, map[string]*ModelPricing{tc.model: &price}, func(string) {})
			require.True(t, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCachedUsage_ReadsOneHourWrites(t *testing.T) {
	got := cachedUsage([]byte(`{"usage":{"input_tokens":1,"cache_creation_input_tokens":30,"cache_creation":{"ephemeral_5m_input_tokens":10,"ephemeral_1h_input_tokens":20}}}`))
	assert.Equal(t, int64(30), got.cacheWrite)
	assert.Equal(t, int64(20), got.cacheWrite1h)
}

const (
	oneHourUsage = `"usage":{"input_tokens":1,"output_tokens":0,"cache_creation_input_tokens":1000,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":1000}}`
	oneHourReply = `{"id":"m","type":"message","role":"assistant","model":"claude-test","stop_reason":"end_turn","content":[{"type":"text","text":"ok"}],` + oneHourUsage + `}`
	oneHourSSE   = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"claude-test\"," + oneHourUsage + "}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":0}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
)

// oneHourGateway serves a Claude model at 1000 USD per 1M input tokens, so
// the 1000 written tokens cost 1 USD per input multiple.
func oneHourGateway(t *testing.T, oneHour *float64, budgetUSD float64) *Gateway {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, oneHourSSE)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, oneHourReply)
	}))
	t.Cleanup(srv.Close)
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"anthropic": {Type: providerTypeAnthropic, BaseURL: srv.URL, APIKey: "sk-ant-up", Models: []string{"claude-test"}}, // #nosec G101 -- test fixture
	}
	cfg.Pricing = map[string]*ModelPricing{"anthropic/claude-test": {InputPerM: 1000, CacheWrite1hPerM: oneHour}}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: &LimitsConfig{CostPerDayUSD: budgetUSD}}}}
	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "llmgw")
	require.NoError(t, err)
	gw, ok := h.(*Gateway)
	require.True(t, ok)
	return gw
}

func oneHourCall(gw *Gateway, path string, stream bool) *httptest.ResponseRecorder {
	model := "anthropic/claude-test"
	if path == "/anthropic/v1/messages" {
		model = "claude-test"
	}
	body := `{"model":"` + model + `","max_tokens":10,"messages":[{"role":"user","content":"hi"}]`
	if stream {
		body += `,"stream":true`
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body+"}"))
	req.Header.Set("Authorization", "Bearer sk-alice")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	return rec
}

func TestOneHourCacheWrite_EveryRouteBills(t *testing.T) {
	const doubled, asBefore = int64(2_001_000), int64(1_001_000)
	for _, path := range []string{messagesPath, "/v1/chat/completions", "/anthropic/v1/messages"} {
		for _, stream := range []bool{false, true} {
			for _, tc := range []struct {
				oneHour *float64
				want    int64
			}{{nil, doubled}, {ptrFloat(1000), asBefore}} {
				gw := oneHourGateway(t, tc.oneHour, 100)
				rec := oneHourCall(gw, path, stream)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				got := gw.limiter.currentUsage([]limitScope{{kind: "user", id: "alice"}})
				assert.Equal(t, tc.want, got[0].costPerDayMicros, "%s stream=%v oneHour set=%v", path, stream, tc.oneHour != nil)
			}
		}
	}
}

func TestOneHourCacheWrite_BudgetPath(t *testing.T) {
	gw := oneHourGateway(t, nil, 1.5)
	require.Equal(t, http.StatusOK, oneHourCall(gw, messagesPath, false).Code)
	assert.Equal(t, http.StatusTooManyRequests, oneHourCall(gw, messagesPath, false).Code, "2 USD spent of 1.5")

	gw = oneHourGateway(t, ptrFloat(1000), 1.5)
	require.Equal(t, http.StatusOK, oneHourCall(gw, messagesPath, false).Code)
	assert.Equal(t, http.StatusOK, oneHourCall(gw, messagesPath, false).Code, "1 USD spent of 1.5")
}

func TestConfig_OneHourPriceBelowFiveMinutePrice(t *testing.T) {
	cases := []struct {
		name  string
		price ModelPricing
		ok    bool
	}{
		{"below the input price", ModelPricing{InputPerM: 3, CacheWrite1hPerM: ptrFloat(2)}, false},
		{"below cacheWritePerM", ModelPricing{InputPerM: 3, CacheWritePerM: ptrFloat(5), CacheWrite1hPerM: ptrFloat(4)}, false},
		{"equal to the 5m price", ModelPricing{InputPerM: 3, CacheWrite1hPerM: ptrFloat(3)}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			price := tc.price
			err := validateWave2Config(&Config{Pricing: map[string]*ModelPricing{"m": &price}})
			assert.Equal(t, tc.ok, err == nil, "%v", err)
		})
	}
}
