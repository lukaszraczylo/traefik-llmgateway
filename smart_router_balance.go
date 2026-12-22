package traefikllmgateway

import (
	"fmt"
	"sync"
	"sync/atomic"
)

const (
	// smartSelectionBalanced tries the candidate with the fewest requests in flight first.
	smartSelectionBalanced = "balanced"
	// smartTierlessName names the one tier of a router declared with models.
	smartTierlessName = "pool"

	inflightKeySep = "\x00"
)

// inflightTracker counts this instance's upstream requests in flight per provider and model.
// A key is dropped at zero, so the map holds at most one key per request in flight.
type inflightTracker struct {
	counts map[string]int
	mu     sync.Mutex
}

func newInflightTracker() *inflightTracker {
	return &inflightTracker{counts: make(map[string]int)}
}

func inflightKey(provider, model string) string {
	return provider + inflightKeySep + model
}

// begin counts one request; the returned func ends it and is safe to call twice.
func (t *inflightTracker) begin(provider, model string) func() {
	key := inflightKey(provider, model)
	t.mu.Lock()
	t.counts[key]++
	t.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			if t.counts[key] <= 1 {
				delete(t.counts, key)
			} else {
				t.counts[key]--
			}
			t.mu.Unlock()
		})
	}
}

func (t *inflightTracker) count(provider, model string) int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	n := t.counts[inflightKey(provider, model)]
	t.mu.Unlock()
	return n
}

// smartBalancer holds one rotation counter per tier of a router with balanced selection.
type smartBalancer struct {
	next []uint64
}

func newSmartBalancer(tiers int) *smartBalancer {
	return &smartBalancer{next: make([]uint64, tiers)}
}

// offset returns the tier's rotation offset. Only the tier a plan starts at advances its counter:
// a plan that starts lower would otherwise skip offsets and pin the tier to one candidate.
func (b *smartBalancer) offset(rank int, advance bool) uint64 {
	if advance {
		return atomic.AddUint64(&b.next[rank], 1) - 1
	}
	return atomic.LoadUint64(&b.next[rank])
}

// smartBalancedPerm returns the try order of one tier as indices: rotate by offset, then
// stable-sort candidates with room before saturated ones and by in-flight count.
func smartBalancedPerm(saturated []bool, inFlight []int, offset uint64) []int {
	n := len(saturated)
	idx := make([]int, n)
	if n == 0 {
		return idx
	}
	start := int(offset % uint64(n)) // #nosec G115 -- the remainder is below n, which is an int
	for i := 0; i < n; i++ {
		idx[i] = (start + i) % n
	}
	// Insertion sort: stable, and a tier holds a handful of candidates.
	for i := 1; i < n; i++ {
		for j := i; j > 0 && smartBalancedLess(saturated, inFlight, idx[j], idx[j-1]); j-- {
			idx[j], idx[j-1] = idx[j-1], idx[j]
		}
	}
	return idx
}

func smartBalancedLess(saturated []bool, inFlight []int, a, b int) bool {
	if saturated[a] != saturated[b] {
		return !saturated[a]
	}
	return inFlight[a] < inFlight[b]
}

func routersUseBalancer(routers map[string]*smartRouter) bool {
	for _, rt := range routers {
		if rt.balancer != nil {
			return true
		}
	}
	return false
}

// balancedOrder puts one tier's candidates in balanced try order; it only permutes them.
func (g *Gateway) balancedOrder(rt *smartRouter, rank int, cands []resolveCandidate, advance bool) []resolveCandidate {
	if rt.balancer == nil {
		return cands
	}
	offset := rt.balancer.offset(rank, advance)
	n := len(cands)
	if n < 2 {
		return cands
	}
	saturated := make([]bool, n)
	inFlight := make([]int, n)
	for i := 0; i < n; i++ {
		in, limit := g.providerLoad(cands[i].providerName)
		saturated[i] = smartSaturated(in, limit)
		inFlight[i] = g.inflight.count(cands[i].providerName, cands[i].upstreamModel)
	}
	out := make([]resolveCandidate, n)
	for pos, i := range smartBalancedPerm(saturated, inFlight, offset) {
		out[pos] = cands[i]
	}
	return out
}

// smartTierlessConfig turns a router declared with models into its one-tier form. Such a router
// has no classifier, so every key that needs one is refused.
func smartTierlessConfig(router string, cfg *SmartRouterConfig) (*SmartRouterConfig, error) {
	refused := []struct {
		key string
		set bool
	}{
		{"keywordRules", len(cfg.KeywordRules) > 0},
		{"defaultTier", cfg.DefaultTier != ""},
		{"toolsMinTier", cfg.ToolsMinTier != ""},
		{"weights", cfg.Weights != nil},
		{"shadowWeights", cfg.ShadowWeights != nil},
		{"classifier", cfg.Classifier != ""},
		{"shadowClassifier", cfg.ShadowClassifier != ""},
		{"riskZ", cfg.RiskZ != nil},
		{"intentTiers", len(cfg.IntentTiers) > 0},
		{"session", cfg.Session != nil},
		{"decision", cfg.Decision != nil},
		{"calibration", cfg.Calibration != nil},
		{"downgradeBand", cfg.DowngradeBand != nil},
		{"sizeBonus", cfg.SizeBonus != nil},
		{"targetTopShare", cfg.TargetTopShare != 0},
		{"reasoningHints", cfg.ReasoningHints != nil},
		{"maxTokensHints", cfg.MaxTokensHints != nil},
		{"askTextCap", cfg.AskTextCap != 0},
		{"askTextTail", cfg.AskTextTail != nil},
		{"toolFailAnchored", cfg.ToolFailAnchored != nil},
		{"mathStrict", cfg.MathStrict},
		{"relaxMarkerFloor", cfg.RelaxMarkerFloor},
		{"askStripTags", len(cfg.AskStripTags) > 0},
		{"saturationDowngrade", cfg.SaturationDowngrade},
		{"timeoutFallback", cfg.TimeoutFallback},
		{fmt.Sprintf("selection %q", smartSelectionHash), cfg.Selection == smartSelectionHash},
	}
	if len(cfg.Tiers) > 0 {
		return nil, fmt.Errorf("llmgateway: smartRouters: router %q: set tiers or models, not both", router)
	}
	for _, r := range refused {
		if r.set {
			return nil, fmt.Errorf("llmgateway: smartRouters: router %q: %s needs tiers, and a router with models has none", router, r.key)
		}
	}
	seen := make(map[string]bool, len(cfg.Models))
	for _, model := range cfg.Models {
		if seen[model] {
			return nil, fmt.Errorf("llmgateway: smartRouters: router %q: model %q is listed twice", router, model)
		}
		seen[model] = true
	}
	out := *cfg
	out.Tiers = []SmartRouterTier{{Name: smartTierlessName, Models: cfg.Models}}
	if out.Selection == "" {
		out.Selection = smartSelectionBalanced
	}
	return &out, nil
}

// smartTierlessClassification is the fixed classification of a router with models: its one tier,
// with the image flag the vision check needs.
func smartTierlessClassification(req map[string]any, endpoint string) smartClassification {
	_, images := smartMessagesSize(req, endpoint)
	return smartClassification{reason: smartReasonDefault, shadowRank: -1, decisionTier: -1, heuristicRank: -1, hasImage: images > 0}
}
