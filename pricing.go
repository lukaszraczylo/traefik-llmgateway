package traefikllmgateway

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
)

// tokensPerMillion is the unit of the per-1M-token prices.
const tokensPerMillion = 1_000_000

// builtinPricing is the built-in price table in USD per 1M tokens: provider
// list prices as of 2026-08, not refreshed automatically. Use the "pricing"
// config overrides for billing accuracy.
var builtinPricing = map[string]ModelPricing{
	"gpt-5":             {InputPerM: 1.25, OutputPerM: 10},
	"gpt-5-mini":        {InputPerM: 0.25, OutputPerM: 2},
	"gpt-4o":            {InputPerM: 2.5, OutputPerM: 10},
	"o3":                {InputPerM: 2, OutputPerM: 8},
	"claude-opus-4-5":   {InputPerM: 5, OutputPerM: 25},
	"claude-sonnet-4-5": {InputPerM: 3, OutputPerM: 15},
	"claude-haiku-4-5":  {InputPerM: 1, OutputPerM: 5},
	"gemini-2.5-pro":    {InputPerM: 1.25, OutputPerM: 10},
	"gemini-2.5-flash":  {InputPerM: 0.3, OutputPerM: 2.5},
	"grok-4":            {InputPerM: 3, OutputPerM: 15},
}

// unknownModelWarnCap bounds warnedModels: model ids come from client bodies,
// so the set could grow without limit.
const unknownModelWarnCap = 128

// warnCapMessage is the one summary warning at the cap.
const warnCapMessage = "pricing: unknown-model warning cap reached; further unknown models unwarned"

// warnedModels dedups unknown-model warnings once per process, across all
// instances and requests.
var (
	warnedModelsMu  sync.Mutex
	warnedModels    = map[string]bool{}
	warnCapNotified bool
)

// costMicrosKnownFor returns the micro-USD cost of u, and whether a price was
// found. (0, false) means unpriced, which is not the same as free.
//
// Security: a caller that gates spend must handle ok == false. If unpriced
// traffic counts as zero cost, a cost budget never fires.
//
// warn is the calling instance's sink, never a package global, so that one
// middleware instance does not log for another.
func costMicrosKnownFor(model string, u usage, overrides map[string]*ModelPricing, warn func(string)) (int64, bool) {
	price, ok := lookupPricing(model, overrides)
	if !ok {
		warnUnknownModelFor(model, warn)
		return 0, false
	}
	return computeCostMicros(withAnthropicOneHourRate(model, price), u), true
}

// anthropicOneHourMultiple is Anthropic's one-hour cache-write price as a
// multiple of the input price.
const anthropicOneHourMultiple = 2

// withAnthropicOneHourRate prices an unset one-hour write of a Claude model,
// never below the five-minute rate.
func withAnthropicOneHourRate(model string, price ModelPricing) ModelPricing {
	if price.CacheWrite1hPerM != nil || !strings.Contains(strings.ToLower(model), "claude") {
		return price
	}
	// Yaegi v0.16.1 has no max builtin.
	rate := anthropicOneHourMultiple * price.InputPerM
	if price.CacheWritePerM != nil && *price.CacheWritePerM > rate {
		rate = *price.CacheWritePerM
	}
	price.CacheWrite1hPerM = &rate
	return price
}

// computeCostMicros prices u: each token count times its per-1M price in
// micro-USD, summed, then divided once and rounded. Rounding once keeps cheap
// requests from truncating to a zero cost. Token counts come from the upstream,
// so the arithmetic saturates instead of wrapping (a negative cost would be
// clamped to 0 and escape the budget).
//
// Cache tokens are part of the prompt: see splitPromptTokens. A nil cache price
// falls back to the input price.
func computeCostMicros(price ModelPricing, u usage) int64 {
	inputMicrosPerM := int64(math.Round(price.InputPerM * tokensPerMillion))
	outputMicrosPerM := int64(math.Round(price.OutputPerM * tokensPerMillion))
	cachedMicrosPerM := cacheRateMicrosPerM(price.CachedInputPerM, inputMicrosPerM)
	writeMicrosPerM := cacheRateMicrosPerM(price.CacheWritePerM, inputMicrosPerM)

	cached, write, uncached := splitPromptTokens(u)
	write1h := u.cacheWrite1h
	if write1h < 0 {
		write1h = 0
	}
	if write1h > write {
		write1h = write
	}
	oneHourMicrosPerM := int64(math.Round(price.cacheWrite1hPerM() * tokensPerMillion))

	total := saturatingMulInt64(uncached, inputMicrosPerM)
	total = saturatingAddInt64(total, saturatingMulInt64(cached, cachedMicrosPerM))
	total = saturatingAddInt64(total, saturatingMulInt64(write-write1h, writeMicrosPerM))
	total = saturatingAddInt64(total, saturatingMulInt64(write1h, oneHourMicrosPerM))
	total = saturatingAddInt64(total, saturatingMulInt64(u.completion, outputMicrosPerM))

	return roundedDivInt64(total, tokensPerMillion)
}

// promptCacheSavedMicros is the micro-USD a cache read saved against the
// plain input price, never negative.
func promptCacheSavedMicros(price ModelPricing, u usage) int64 {
	if price.CachedInputPerM == nil {
		return 0
	}
	inputMicrosPerM := int64(math.Round(price.InputPerM * tokensPerMillion))
	cachedMicrosPerM := cacheRateMicrosPerM(price.CachedInputPerM, inputMicrosPerM)
	diff := inputMicrosPerM - cachedMicrosPerM
	if diff <= 0 {
		return 0
	}
	cached, _, _ := splitPromptTokens(u)
	return roundedDivInt64(saturatingMulInt64(cached, diff), tokensPerMillion)
}

// builtinCachePrices converts a table entry's cache prices; nil when unknown.
func builtinCachePrices(m builtinModelMeta) (*float64, *float64) {
	var cached, write *float64
	if m.CachedInputCostPerMTokMicroUSD > 0 {
		v := microUSDPerMTokToUSD(m.CachedInputCostPerMTokMicroUSD)
		cached = &v
	}
	if m.CacheWriteCostPerMTokMicroUSD > 0 {
		v := microUSDPerMTokToUSD(m.CacheWriteCostPerMTokMicroUSD)
		write = &v
	}
	return cached, write
}

func cacheRateMicrosPerM(perM *float64, fallbackMicrosPerM int64) int64 {
	if perM == nil {
		return fallbackMicrosPerM
	}
	return int64(math.Round(*perM * tokensPerMillion))
}

// splitPromptTokens clamps cached to [0, prompt] and cacheWrite to [0,
// prompt-cached], so that odd usage never prices above the uncached cost or
// below zero. It returns both and the uncached rest.
func splitPromptTokens(u usage) (int64, int64, int64) {
	prompt := u.prompt
	if prompt < 0 {
		prompt = 0
	}
	cached := u.cached
	if cached < 0 {
		cached = 0
	}
	if cached > prompt {
		cached = prompt
	}
	write := u.cacheWrite
	if write < 0 {
		write = 0
	}
	if write > prompt-cached {
		write = prompt - cached
	}
	return cached, write, prompt - cached - write
}

// roundedDivInt64 divides and rounds half away from zero. It uses the
// remainder, because total+denom/2 can overflow when total is math.MaxInt64.
// denom is positive.
func roundedDivInt64(total, denom int64) int64 {
	q := total / denom
	r := total % denom
	if r < 0 {
		r = -r
	}
	if r*2 >= denom {
		if total >= 0 {
			q++
		} else {
			q--
		}
	}
	return q
}

// saturatingMulInt64 returns a*b, clamped to the int64 range. It checks by
// division, not math/bits, for Yaegi.
func saturatingMulInt64(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	p := a * b
	if p/b != a {
		if (a > 0) == (b > 0) {
			return math.MaxInt64
		}
		return math.MinInt64
	}
	return p
}

// saturatingAddInt64 returns a+b, clamped to the int64 range.
func saturatingAddInt64(a, b int64) int64 {
	sum := a + b
	if b > 0 && sum < a {
		return math.MaxInt64
	}
	if b < 0 && sum > a {
		return math.MinInt64
	}
	return sum
}

// Price sources of billingPriceSource and of the catalog's PriceSource. A
// ":free" suffix alone is "unpriced" here; the catalog shows it in DisplayFree.
const (
	priceSourceOverride = "override"
	priceSourceBuiltin  = "builtin"
	priceSourceLitellm  = "litellm"
	priceSourceFree     = "free"
	priceSourceUnpriced = "unpriced"
)

// lookupPricingSource is lookupPricing that also returns the matching layer.
func lookupPricingSource(model string, overrides map[string]*ModelPricing) (price ModelPricing, source string, ok bool) {
	if p, ok := overrides[model]; ok && p != nil {
		return *p, priceSourceOverride, true
	}
	if p, ok := builtinPricing[model]; ok {
		if m, found := builtinModelMetaTable[model]; found {
			cached, write := builtinCachePrices(m)
			if p.CachedInputPerM == nil {
				p.CachedInputPerM = cached
			}
			if p.CacheWritePerM == nil {
				p.CacheWritePerM = write
			}
		}
		return p, priceSourceBuiltin, true
	}
	if m, ok := builtinModelMetaTable[model]; ok && (m.InputCostPerMTokMicroUSD > 0 || m.OutputCostPerMTokMicroUSD > 0) {
		p := ModelPricing{
			InputPerM:  microUSDPerMTokToUSD(m.InputCostPerMTokMicroUSD),
			OutputPerM: microUSDPerMTokToUSD(m.OutputCostPerMTokMicroUSD),
		}
		p.CachedInputPerM, p.CacheWritePerM = builtinCachePrices(m)
		return p, priceSourceLitellm, true
	}
	return ModelPricing{}, "", false
}

// lookupPricing tries overrides (a nil entry does not match), then
// builtinPricing, then the LiteLLM table builtinModelMetaTable. A zero cost in
// that table means no data, so at least one side must be positive. GET
// /v1/models reads the same table, so the shown price and the billed price
// agree.
func lookupPricing(model string, overrides map[string]*ModelPricing) (ModelPricing, bool) {
	price, _, ok := lookupPricingSource(model, overrides)
	return price, ok
}

// billingPriceSource returns the source and price that billing charges, in
// unifiedCostMicros' order: modelMetaFree, then canonical ("provider/model"),
// then bare, else unpriced. Keep the two in step. The ":free" suffix does not
// affect billing.
func billingPriceSource(canonical, bare string, overrides map[string]*ModelPricing, meta map[string]*ModelMetaConfig) (source string, price ModelPricing) {
	if modelMetaFree(canonical, bare, meta) {
		return priceSourceFree, ModelPricing{}
	}
	if p, src, ok := lookupPricingSource(canonical, overrides); ok {
		return src, p
	}
	if p, src, ok := lookupPricingSource(bare, overrides); ok {
		return src, p
	}
	return priceSourceUnpriced, ModelPricing{}
}

// validatePricing rejects a negative, NaN or Inf price at construction: such a
// price counts as priced but silently disables cost budgets. Keys are checked
// in sorted order, so the reported error is stable.
func validatePricing(raw map[string]*ModelPricing) (map[string]*ModelPricing, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		p := raw[k]
		if p == nil {
			return nil, fmt.Errorf("llmgateway: pricing: entry %q must not be nil", k)
		}
		fields := []struct {
			name string
			v    float64
		}{
			{"inputPerM", p.InputPerM},
			{"outputPerM", p.OutputPerM},
		}
		if p.CachedInputPerM != nil {
			fields = append(fields, struct {
				name string
				v    float64
			}{"cachedInputPerM", *p.CachedInputPerM})
		}
		if p.CacheWritePerM != nil {
			fields = append(fields, struct {
				name string
				v    float64
			}{"cacheWritePerM", *p.CacheWritePerM})
		}
		for _, f := range fields {
			if math.IsNaN(f.v) || math.IsInf(f.v, 0) {
				return nil, fmt.Errorf("llmgateway: pricing: entry %q: %s must be a finite number, got %v", k, f.name, f.v)
			}
			if f.v < 0 {
				return nil, fmt.Errorf("llmgateway: pricing: entry %q: %s must not be negative, got %v", k, f.name, f.v)
			}
		}
	}
	return raw, nil
}

// warnUnknownModelFor calls warn once per model per process. After
// unknownModelWarnCap names it sends one summary and stops.
func warnUnknownModelFor(model string, warn func(string)) {
	// An upstream can echo an id of any size, and warn keeps what it gets.
	model = shortenRefusedText(model)
	warnedModelsMu.Lock()
	defer warnedModelsMu.Unlock()
	if warnedModels[model] {
		return
	}
	if len(warnedModels) >= unknownModelWarnCap {
		if !warnCapNotified {
			warnCapNotified = true
			warn(warnCapMessage)
		}
		return
	}
	warnedModels[model] = true
	warn(model)
}
