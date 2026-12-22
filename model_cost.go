package traefikllmgateway

import (
	"sort"
	"strings"
	"sync"
)

const (
	// maxModelCostSeries bounds the (provider, model) pairs kept per process.
	maxModelCostSeries = 1000
	// otherModelLabel collects usage without a known model, and pairs past the bound.
	otherModelLabel = "other"
)

type modelCostTotals struct {
	provider   string
	model      string
	micros     int64
	prompt     int64
	completion int64
}

// modelCostCounter is the per-process billed total by provider and served model.
// The zero value is ready for use.
type modelCostCounter struct {
	totals map[string]*modelCostTotals
	mu     sync.Mutex
}

// add counts one billed request. The model comes from the model scope, or from
// cachedModel for a cache replay, which has no model scope. Callers set both
// only for an id that the provider is known to serve.
func (c *modelCostCounter) add(provider string, scopes []limitScope, cachedModel string, u usage, costMicros int64) {
	if provider == "" || (u.prompt == 0 && u.completion == 0 && costMicros == 0) {
		return
	}
	canonical := cachedModel
	for _, sc := range scopes {
		// A limit-exempt request bills no user, so it is not counted here.
		if sc.noCount {
			return
		}
		if sc.kind == kindModel {
			canonical = sc.id
		}
	}
	model := strings.TrimPrefix(canonical, provider+"/")
	if model == "" {
		model = otherModelLabel
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.totals == nil {
		c.totals = make(map[string]*modelCostTotals)
	}
	key := provider + "/" + model
	t := c.totals[key]
	if t == nil && model != otherModelLabel && len(c.totals) >= maxModelCostSeries {
		model = otherModelLabel
		key = provider + "/" + model
		t = c.totals[key]
	}
	if t == nil {
		t = &modelCostTotals{provider: provider, model: model}
		c.totals[key] = t
	}
	t.micros += costMicros
	t.prompt += u.prompt
	t.completion += u.completion
}

func (c *modelCostCounter) snapshot() []modelCostTotals {
	c.mu.Lock()
	defer c.mu.Unlock()
	keys := make([]string, 0, len(c.totals))
	for key := range c.totals {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]modelCostTotals, 0, len(keys))
	for _, key := range keys {
		out = append(out, *c.totals[key])
	}
	return out
}

// write emits the two per-model families, and nothing before the first billed request.
func (c *modelCostCounter) write(m *metricWriter) {
	snaps := c.snapshot()
	if len(snaps) == 0 {
		return
	}
	m.family("llmgateway_model_cost_micro_usd_total", "counter",
		"Total billed cost, in micro-USD (1000000 = $1), by provider and served model."+aggregationNotePerProcess)
	for _, t := range snaps {
		m.sampleInt("llmgateway_model_cost_micro_usd_total",
			[]metricLabel{{"provider", t.provider}, {"model", t.model}}, t.micros)
	}
	m.family("llmgateway_model_tokens_total", "counter",
		"Total billed tokens, by provider, served model and direction."+aggregationNotePerProcess)
	for _, t := range snaps {
		m.sampleInt("llmgateway_model_tokens_total",
			[]metricLabel{{"provider", t.provider}, {"model", t.model}, {"direction", "prompt"}}, t.prompt)
		m.sampleInt("llmgateway_model_tokens_total",
			[]metricLabel{{"provider", t.provider}, {"model", t.model}, {"direction", "completion"}}, t.completion)
	}
}
