package traefikllmgateway

import (
	"fmt"
	"sort"
	"strings"
)

// microUSDPerUSD converts stored micro-USD integers to USD. It is not
// tokensPerMillion, which has the same value but is a token count.
const microUSDPerUSD = 1_000_000

// freeTierSuffix marks a model free by its id (OpenRouter's convention). The
// override wins over it, and it wins over the built-in table.
const freeTierSuffix = ":free"

// resolvedModelMeta is a model's context window and cost. Check ContextKnown
// and CostKnown: a free model's cost is zero and known.
type resolvedModelMeta struct {
	// Vision is the operator's explicit modelMeta.vision; nil means unset.
	Vision                    *bool
	ContextTokens             int
	InputCostPerMTokMicroUSD  int64
	OutputCostPerMTokMicroUSD int64
	ContextKnown              bool
	CostKnown                 bool
}

// resolveModelMeta layers metadata. Context: modelMeta override
// ("provider/model", then "model") with ContextTokens > 0, else the discovered
// value, else the built-in table by bare id. Cost: an override with Free or a
// cost > 0, else a ":free" suffix (cost only), else the built-in table. An
// absent value stays unknown.
func resolveModelMeta(provider, model string, cfg map[string]*ModelMetaConfig, discoveredContext int, discoveredKnown bool) resolvedModelMeta {
	var out resolvedModelMeta
	out.Vision = configuredVision(provider, model, cfg)
	override := lookupModelMetaConfig(provider, model, cfg)
	builtin, builtinOK := builtinModelMetaTable[model]

	switch {
	case override != nil && override.ContextTokens > 0:
		out.ContextTokens, out.ContextKnown = override.ContextTokens, true
	case discoveredKnown && discoveredContext > 0:
		out.ContextTokens, out.ContextKnown = discoveredContext, true
	case builtinOK && builtin.ContextTokens > 0:
		out.ContextTokens, out.ContextKnown = builtin.ContextTokens, true
	}

	switch {
	case override != nil && override.Free:
		out.InputCostPerMTokMicroUSD, out.OutputCostPerMTokMicroUSD, out.CostKnown = 0, 0, true
	case override != nil && (override.InputCostPerMTokMicroUSD > 0 || override.OutputCostPerMTokMicroUSD > 0):
		out.InputCostPerMTokMicroUSD = override.InputCostPerMTokMicroUSD
		out.OutputCostPerMTokMicroUSD = override.OutputCostPerMTokMicroUSD
		out.CostKnown = true
	case strings.HasSuffix(model, freeTierSuffix):
		out.InputCostPerMTokMicroUSD, out.OutputCostPerMTokMicroUSD, out.CostKnown = 0, 0, true
	case builtinOK && (builtin.InputCostPerMTokMicroUSD > 0 || builtin.OutputCostPerMTokMicroUSD > 0):
		out.InputCostPerMTokMicroUSD = builtin.InputCostPerMTokMicroUSD
		out.OutputCostPerMTokMicroUSD = builtin.OutputCostPerMTokMicroUSD
		out.CostKnown = true
	}
	return out
}

// priceKnown reports whether the model has a billing price: a pricing override
// or built-in entry (canonical id first, then bare), or a modelMeta entry
// marked Free.
func priceKnown(canonical, bare string, overrides map[string]*ModelPricing, meta map[string]*ModelMetaConfig) bool {
	if _, ok := lookupPricing(canonical, overrides); ok {
		return true
	}
	if _, ok := lookupPricing(bare, overrides); ok {
		return true
	}
	return modelMetaFree(canonical, bare, meta)
}

// modelMetaFree reports whether modelMeta marks the model Free: the
// "provider/model" entry decides when it exists, else the bare one. priceKnown,
// billing and /v1/models must agree, or a free local model that shares a bare
// id with a priced one is charged.
func modelMetaFree(canonical, bare string, meta map[string]*ModelMetaConfig) bool {
	if m, ok := meta[canonical]; ok && m != nil {
		return m.Free
	}
	if m, ok := meta[bare]; ok && m != nil {
		return m.Free
	}
	return false
}

// lookupModelMetaConfig returns the override for "provider/model", else
// "model", else nil. A nil entry counts as absent.
func lookupModelMetaConfig(provider, model string, cfg map[string]*ModelMetaConfig) *ModelMetaConfig {
	if cfg == nil {
		return nil
	}
	if v, ok := cfg[provider+"/"+model]; ok && v != nil {
		return v
	}
	if v, ok := cfg[model]; ok && v != nil {
		return v
	}
	return nil
}

// visionCapable reports whether a resolved vision flag admits image input.
// An unknown flag counts as capable so existing deployments keep today's
// behaviour.
func visionCapable(v *bool) bool {
	if v != nil {
		return *v
	}
	return true
}

// configuredVision returns the explicitly configured Vision value, or nil
// when no applicable modelMeta entry sets it. Exact "provider/model" wins
// over the bare key only when it sets Vision itself.
func configuredVision(provider, model string, cfg map[string]*ModelMetaConfig) *bool {
	if v, ok := cfg[provider+"/"+model]; ok && v != nil && v.Vision != nil {
		return v.Vision
	}
	if v, ok := cfg[model]; ok && v != nil && v.Vision != nil {
		return v.Vision
	}
	return nil
}

// resolveAliasModelMeta gives an alias its target's metadata; a modelMeta entry
// for the alias id overrides it field by field.
func resolveAliasModelMeta(alias, targetProvider, targetModel string, cfg map[string]*ModelMetaConfig, discoveredContext int, discoveredKnown bool) resolvedModelMeta {
	out := resolveModelMeta(targetProvider, targetModel, cfg, discoveredContext, discoveredKnown)
	if cfg == nil {
		return out
	}
	override, ok := cfg[alias]
	if !ok || override == nil {
		return out
	}
	if override.Vision != nil {
		v := *override.Vision
		out.Vision = &v
	}
	if override.ContextTokens > 0 {
		out.ContextTokens, out.ContextKnown = override.ContextTokens, true
	}
	switch {
	case override.Free:
		out.InputCostPerMTokMicroUSD, out.OutputCostPerMTokMicroUSD, out.CostKnown = 0, 0, true
	case override.InputCostPerMTokMicroUSD > 0 || override.OutputCostPerMTokMicroUSD > 0:
		out.InputCostPerMTokMicroUSD = override.InputCostPerMTokMicroUSD
		out.OutputCostPerMTokMicroUSD = override.OutputCostPerMTokMicroUSD
		out.CostKnown = true
	}
	return out
}

// microUSDPerMTokToUSD converts a micro-USD-per-million-tokens integer
// (ModelMetaConfig/builtinModelMeta's storage unit) to plain
// USD-per-million-tokens for exposure in a JSON API (GET /v1/models'
// "pricing" extension field: "floats in USD per MTok").
func microUSDPerMTokToUSD(micro int64) float64 {
	return float64(micro) / microUSDPerUSD
}

// validateModelMeta validates cfg.ModelMeta and returns it, nil when empty.
// Keys are checked in sorted order, so the same error is reported every run.
func validateModelMeta(raw map[string]*ModelMetaConfig) (map[string]*ModelMetaConfig, error) {
	if len(raw) == 0 {
		return nil, nil
	}

	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		v := raw[k]
		if v == nil {
			return nil, fmt.Errorf("llmgateway: modelMeta: entry %q must not be nil", k)
		}
		if v.ContextTokens < 0 {
			return nil, fmt.Errorf("llmgateway: modelMeta: entry %q: contextTokens must not be negative", k)
		}
		if v.InputCostPerMTokMicroUSD < 0 || v.OutputCostPerMTokMicroUSD < 0 {
			return nil, fmt.Errorf("llmgateway: modelMeta: entry %q: cost fields must not be negative", k)
		}
		if v.Free && (v.InputCostPerMTokMicroUSD != 0 || v.OutputCostPerMTokMicroUSD != 0) {
			return nil, fmt.Errorf("llmgateway: modelMeta: entry %q: free=true is contradictory with a non-zero cost field", k)
		}
	}
	return raw, nil
}
