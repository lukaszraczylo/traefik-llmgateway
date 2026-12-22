package traefikllmgateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResolveModelMeta_Layering is the feature's core table-driven test:
// config override > discovered > builtin > absent, checked independently
// for context and for cost (discovery never reports cost, so cost only
// has three layers).
func TestResolveModelMeta_Layering(t *testing.T) {
	const provider = "openai"
	const model = "test-model"

	cases := []struct {
		cfg             map[string]*ModelMetaConfig
		name            string
		discoveredCtx   int
		wantCtx         int
		wantInput       int64
		wantOutput      int64
		discoveredKnown bool
		wantCtxKnown    bool
		wantCostKnown   bool
	}{
		{
			name:         "everything absent",
			wantCtxKnown: false,
		},
		{
			name:            "discovered context only, no cost anywhere",
			discoveredCtx:   4096,
			discoveredKnown: true,
			wantCtx:         4096,
			wantCtxKnown:    true,
		},
		{
			name: "config override wins over discovered",
			cfg: map[string]*ModelMetaConfig{
				model: {ContextTokens: 8192},
			},
			discoveredCtx:   4096,
			discoveredKnown: true,
			wantCtx:         8192,
			wantCtxKnown:    true,
		},
		{
			name: "config exact provider/model key wins over bare key",
			cfg: map[string]*ModelMetaConfig{
				model:                  {ContextTokens: 1000},
				provider + "/" + model: {ContextTokens: 2000},
			},
			wantCtx:      2000,
			wantCtxKnown: true,
		},
		{
			name: "config override sets cost, discovery ignored for cost",
			cfg: map[string]*ModelMetaConfig{
				model: {InputCostPerMTokMicroUSD: 100, OutputCostPerMTokMicroUSD: 200},
			},
			wantInput:     100,
			wantOutput:    200,
			wantCostKnown: true,
		},
		{
			name: "free config override zeroes cost explicitly, known",
			cfg: map[string]*ModelMetaConfig{
				model: {Free: true},
			},
			wantInput:     0,
			wantOutput:    0,
			wantCostKnown: true,
		},
		{
			name:          "builtin table used when nothing else known",
			wantCtx:       0, // "test-model" is not in builtinModelMetaTable
			wantCostKnown: false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := resolveModelMeta(provider, model, c.cfg, c.discoveredCtx, c.discoveredKnown)
			if got.ContextKnown != c.wantCtxKnown || got.ContextTokens != c.wantCtx {
				t.Errorf("context = (%d, known=%v), want (%d, known=%v)", got.ContextTokens, got.ContextKnown, c.wantCtx, c.wantCtxKnown)
			}
			if got.CostKnown != c.wantCostKnown || got.InputCostPerMTokMicroUSD != c.wantInput || got.OutputCostPerMTokMicroUSD != c.wantOutput {
				t.Errorf("cost = (%d, %d, known=%v), want (%d, %d, known=%v)",
					got.InputCostPerMTokMicroUSD, got.OutputCostPerMTokMicroUSD, got.CostKnown,
					c.wantInput, c.wantOutput, c.wantCostKnown)
			}
		})
	}
}

// TestResolveModelMeta_BuiltinTable exercises the real, generated
// builtinModelMetaTable directly (pricing_data_gen.go) for both context
// and cost, and confirms an operator's config override still wins over
// it.
func TestResolveModelMeta_BuiltinTable(t *testing.T) {
	const bareID = "deepseek-chat" // a stable, real LiteLLM entry (deepseek's own bare key)
	builtin, ok := builtinModelMetaTable[bareID]
	if !ok || builtin.ContextTokens <= 0 || builtin.InputCostPerMTokMicroUSD <= 0 {
		t.Fatalf("builtinModelMetaTable[%q] = %+v, ok=%v — test fixture assumption broke, pick another stable id", bareID, builtin, ok)
	}

	got := resolveModelMeta("acme", bareID, nil, 0, false)
	if !got.ContextKnown || got.ContextTokens != builtin.ContextTokens {
		t.Errorf("context = (%d, known=%v), want (%d, known=true)", got.ContextTokens, got.ContextKnown, builtin.ContextTokens)
	}
	if !got.CostKnown || got.InputCostPerMTokMicroUSD != builtin.InputCostPerMTokMicroUSD || got.OutputCostPerMTokMicroUSD != builtin.OutputCostPerMTokMicroUSD {
		t.Errorf("cost = (%d, %d, known=%v), want (%d, %d, known=true)",
			got.InputCostPerMTokMicroUSD, got.OutputCostPerMTokMicroUSD, got.CostKnown,
			builtin.InputCostPerMTokMicroUSD, builtin.OutputCostPerMTokMicroUSD)
	}

	overridden := resolveModelMeta("acme", bareID, map[string]*ModelMetaConfig{bareID: {ContextTokens: 1}}, 0, false)
	if overridden.ContextTokens != 1 {
		t.Errorf("config override over builtin: context = %d, want 1", overridden.ContextTokens)
	}
	// Cost is untouched by the context-only override — still falls
	// through to the builtin table (independent per-field layering).
	if overridden.InputCostPerMTokMicroUSD != builtin.InputCostPerMTokMicroUSD {
		t.Errorf("cost should still fall through to builtin when override sets only context, got %d, want %d", overridden.InputCostPerMTokMicroUSD, builtin.InputCostPerMTokMicroUSD)
	}
}

// TestResolveModelMeta_FreeTierSuffix covers freeTierSuffix's layer
// (review addendum): a ":free"-suffixed id is free by naming convention
// alone, ranked above the built-in table but below an operator's own
// config override, and never invents a context window.
func TestResolveModelMeta_FreeTierSuffix(t *testing.T) {
	t.Run("free-by-suffix wins over a builtin paid entry under the identical key", func(t *testing.T) {
		const id = "review-fixture-model:free"
		t.Cleanup(func() { delete(builtinModelMetaTable, id) })
		builtinModelMetaTable[id] = builtinModelMeta{ContextTokens: 999, InputCostPerMTokMicroUSD: 5_000_000, OutputCostPerMTokMicroUSD: 5_000_000}

		got := resolveModelMeta("openrouter", id, nil, 0, false)
		if !got.CostKnown || got.InputCostPerMTokMicroUSD != 0 || got.OutputCostPerMTokMicroUSD != 0 {
			t.Errorf("cost = (%d, %d, known=%v), want (0, 0, true) — free-by-suffix must beat a builtin paid entry", got.InputCostPerMTokMicroUSD, got.OutputCostPerMTokMicroUSD, got.CostKnown)
		}
		// Context still resolves independently — the builtin entry's own
		// ContextTokens is a real, known value for this exact key, so it
		// is NOT suppressed by the free-tier cost rule (freeTierSuffix
		// affects cost only).
		if !got.ContextKnown || got.ContextTokens != 999 {
			t.Errorf("context = (%d, known=%v), want (999, true) — freeTierSuffix must not touch context resolution", got.ContextTokens, got.ContextKnown)
		}
	})

	t.Run("free-by-suffix never invents context when nothing else knows it", func(t *testing.T) {
		got := resolveModelMeta("openrouter", "some-model-nobody-prices:free", nil, 0, false)
		if got.ContextKnown {
			t.Errorf("context = %+v, want unknown — free-by-suffix must never invent a context window", got)
		}
		if !got.CostKnown || got.InputCostPerMTokMicroUSD != 0 || got.OutputCostPerMTokMicroUSD != 0 {
			t.Errorf("cost = %+v, want known zero", got)
		}
	})

	t.Run("an explicit operator override still beats free-by-suffix", func(t *testing.T) {
		const id = "review-fixture-model-2:free"
		cfg := map[string]*ModelMetaConfig{id: {InputCostPerMTokMicroUSD: 1, OutputCostPerMTokMicroUSD: 2}}
		got := resolveModelMeta("openrouter", id, cfg, 0, false)
		if !got.CostKnown || got.InputCostPerMTokMicroUSD != 1 || got.OutputCostPerMTokMicroUSD != 2 {
			t.Errorf("cost = (%d, %d, known=%v), want (1, 2, true) — an explicit operator override must win over the free-by-suffix rule", got.InputCostPerMTokMicroUSD, got.OutputCostPerMTokMicroUSD, got.CostKnown)
		}
	})

	t.Run("a non-free config override still beats free-by-suffix even at zero context", func(t *testing.T) {
		const id = "review-fixture-model-3:free"
		cfg := map[string]*ModelMetaConfig{id: {Free: false, InputCostPerMTokMicroUSD: 0, OutputCostPerMTokMicroUSD: 0}}
		// A present-but-all-zero, non-Free override entry sets nothing at
		// this layer (matches ModelMetaConfig's own "zero falls through"
		// contract) — the free-tier suffix rule still applies underneath
		// it, not the (absent) override.
		got := resolveModelMeta("openrouter", id, cfg, 0, false)
		if !got.CostKnown || got.InputCostPerMTokMicroUSD != 0 {
			t.Errorf("cost = %+v, want known zero via the free-by-suffix fallback", got)
		}
	})

	t.Run("an id without the suffix is unaffected", func(t *testing.T) {
		got := resolveModelMeta("openrouter", "plain-model-id", nil, 0, false)
		if got.CostKnown {
			t.Errorf("cost = %+v, want unknown for a plain id with no :free suffix and no other layer", got)
		}
	})
}

// TestLookupModelMetaConfig covers lookupModelMetaConfig's own
// precedence and nil-safety directly.
func TestLookupModelMetaConfig(t *testing.T) {
	t.Run("nil cfg", func(t *testing.T) {
		if got := lookupModelMetaConfig("p", "m", nil); got != nil {
			t.Errorf("got %+v, want nil", got)
		}
	})
	t.Run("nil entry treated as absent", func(t *testing.T) {
		cfg := map[string]*ModelMetaConfig{"m": nil}
		if got := lookupModelMetaConfig("p", "m", cfg); got != nil {
			t.Errorf("got %+v, want nil (nil map value must not be dereferenced)", got)
		}
	})
	t.Run("bare key match", func(t *testing.T) {
		want := &ModelMetaConfig{ContextTokens: 5}
		cfg := map[string]*ModelMetaConfig{"m": want}
		if got := lookupModelMetaConfig("p", "m", cfg); got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})
	t.Run("exact provider/model beats bare", func(t *testing.T) {
		bare := &ModelMetaConfig{ContextTokens: 1}
		exact := &ModelMetaConfig{ContextTokens: 2}
		cfg := map[string]*ModelMetaConfig{"m": bare, "p/m": exact}
		if got := lookupModelMetaConfig("p", "m", cfg); got != exact {
			t.Errorf("got %+v, want the exact-key entry %+v", got, exact)
		}
	})
}

// TestResolveAliasModelMeta_Inheritance asserts an alias inherits its
// target's fully resolved metadata, and that an alias-level modelMeta
// entry overrides the inherited values independently per field.
func TestResolveAliasModelMeta_Inheritance(t *testing.T) {
	const alias = "aliased/coding"
	const targetProvider = "anthropic"
	const targetModel = "claude-x"

	t.Run("no alias entry: inherits target fully", func(t *testing.T) {
		cfg := map[string]*ModelMetaConfig{
			targetProvider + "/" + targetModel: {ContextTokens: 200000, InputCostPerMTokMicroUSD: 3_000_000, OutputCostPerMTokMicroUSD: 15_000_000},
		}
		got := resolveAliasModelMeta(alias, targetProvider, targetModel, cfg, 0, false)
		if got.ContextTokens != 200000 || !got.ContextKnown {
			t.Errorf("context = (%d, %v), want (200000, true)", got.ContextTokens, got.ContextKnown)
		}
		if got.InputCostPerMTokMicroUSD != 3_000_000 || got.OutputCostPerMTokMicroUSD != 15_000_000 || !got.CostKnown {
			t.Errorf("cost = (%d, %d, %v), want (3000000, 15000000, true)", got.InputCostPerMTokMicroUSD, got.OutputCostPerMTokMicroUSD, got.CostKnown)
		}
	})

	t.Run("alias entry overrides context only, cost still inherited", func(t *testing.T) {
		cfg := map[string]*ModelMetaConfig{
			targetProvider + "/" + targetModel: {ContextTokens: 200000, InputCostPerMTokMicroUSD: 3_000_000, OutputCostPerMTokMicroUSD: 15_000_000},
			alias:                              {ContextTokens: 999},
		}
		got := resolveAliasModelMeta(alias, targetProvider, targetModel, cfg, 0, false)
		if got.ContextTokens != 999 {
			t.Errorf("context = %d, want 999 (alias override)", got.ContextTokens)
		}
		if got.InputCostPerMTokMicroUSD != 3_000_000 || !got.CostKnown {
			t.Errorf("cost should still be inherited from target: got (%d, known=%v)", got.InputCostPerMTokMicroUSD, got.CostKnown)
		}
	})

	t.Run("alias entry sets free, overrides inherited cost", func(t *testing.T) {
		cfg := map[string]*ModelMetaConfig{
			targetProvider + "/" + targetModel: {InputCostPerMTokMicroUSD: 3_000_000, OutputCostPerMTokMicroUSD: 15_000_000},
			alias:                              {Free: true},
		}
		got := resolveAliasModelMeta(alias, targetProvider, targetModel, cfg, 0, false)
		if !got.CostKnown || got.InputCostPerMTokMicroUSD != 0 || got.OutputCostPerMTokMicroUSD != 0 {
			t.Errorf("cost = (%d, %d, known=%v), want (0, 0, true)", got.InputCostPerMTokMicroUSD, got.OutputCostPerMTokMicroUSD, got.CostKnown)
		}
	})

	t.Run("nil cfg never panics", func(t *testing.T) {
		got := resolveAliasModelMeta(alias, targetProvider, targetModel, nil, 0, false)
		if got.ContextKnown || got.CostKnown {
			t.Errorf("got %+v, want everything unknown", got)
		}
	})

	t.Run("nil alias entry value treated as absent, still inherits", func(t *testing.T) {
		cfg := map[string]*ModelMetaConfig{
			targetProvider + "/" + targetModel: {ContextTokens: 111},
			alias:                              nil,
		}
		got := resolveAliasModelMeta(alias, targetProvider, targetModel, cfg, 0, false)
		if got.ContextTokens != 111 || !got.ContextKnown {
			t.Errorf("got %+v, want inherited ContextTokens=111 (nil alias entry must not panic or override)", got)
		}
	})

	t.Run("alias entry sets non-free cost directly, overrides inherited cost", func(t *testing.T) {
		cfg := map[string]*ModelMetaConfig{
			targetProvider + "/" + targetModel: {InputCostPerMTokMicroUSD: 1, OutputCostPerMTokMicroUSD: 2},
			alias:                              {InputCostPerMTokMicroUSD: 100, OutputCostPerMTokMicroUSD: 200},
		}
		got := resolveAliasModelMeta(alias, targetProvider, targetModel, cfg, 0, false)
		if !got.CostKnown || got.InputCostPerMTokMicroUSD != 100 || got.OutputCostPerMTokMicroUSD != 200 {
			t.Errorf("got cost=(%d, %d, known=%v), want (100, 200, true) — alias's own non-free cost override", got.InputCostPerMTokMicroUSD, got.OutputCostPerMTokMicroUSD, got.CostKnown)
		}
	})
}

// TestMicroUSDPerMTokToUSD pins the currency conversion.
func TestMicroUSDPerMTokToUSD(t *testing.T) {
	cases := []struct {
		micro int64
		want  float64
	}{
		{0, 0},
		{1_250_000, 1.25},
		{10_000_000, 10},
	}
	for _, c := range cases {
		if got := microUSDPerMTokToUSD(c.micro); got != c.want {
			t.Errorf("microUSDPerMTokToUSD(%d) = %v, want %v", c.micro, got, c.want)
		}
	}
}

// TestValidateModelMeta covers construction-time validation: the
// zero-behavior-change nil/empty case, every rejection rule, and a
// deterministic first-error-wins ordering across multiple bad entries.
func TestValidateModelMeta(t *testing.T) {
	t.Run("nil/empty preserves prior behavior", func(t *testing.T) {
		got, err := validateModelMeta(nil)
		if err != nil || got != nil {
			t.Errorf("validateModelMeta(nil) = (%v, %v), want (nil, nil)", got, err)
		}
		got, err = validateModelMeta(map[string]*ModelMetaConfig{})
		if err != nil || got != nil {
			t.Errorf("validateModelMeta({}) = (%v, %v), want (nil, nil)", got, err)
		}
	})

	t.Run("valid entries pass through unchanged", func(t *testing.T) {
		raw := map[string]*ModelMetaConfig{
			"m1": {ContextTokens: 100, InputCostPerMTokMicroUSD: 1, OutputCostPerMTokMicroUSD: 2},
			"m2": {Free: true},
		}
		got, err := validateModelMeta(raw)
		if err != nil {
			t.Fatalf("validateModelMeta: %v", err)
		}
		if len(got) != 2 {
			t.Errorf("got %d entries, want 2", len(got))
		}
	})

	t.Run("nil entry rejected", func(t *testing.T) {
		_, err := validateModelMeta(map[string]*ModelMetaConfig{"m": nil})
		if err == nil {
			t.Fatal("want error for nil entry")
		}
	})

	t.Run("negative context rejected", func(t *testing.T) {
		_, err := validateModelMeta(map[string]*ModelMetaConfig{"m": {ContextTokens: -1}})
		if err == nil {
			t.Fatal("want error for negative contextTokens")
		}
	})

	t.Run("negative cost rejected", func(t *testing.T) {
		_, err := validateModelMeta(map[string]*ModelMetaConfig{"m": {InputCostPerMTokMicroUSD: -1}})
		if err == nil {
			t.Fatal("want error for negative input cost")
		}
		_, err = validateModelMeta(map[string]*ModelMetaConfig{"m": {OutputCostPerMTokMicroUSD: -1}})
		if err == nil {
			t.Fatal("want error for negative output cost")
		}
	})

	t.Run("free with non-zero cost rejected as contradictory", func(t *testing.T) {
		_, err := validateModelMeta(map[string]*ModelMetaConfig{"m": {Free: true, InputCostPerMTokMicroUSD: 1}})
		if err == nil {
			t.Fatal("want error for free:true with a non-zero cost field")
		}
	})

	t.Run("multiple invalid entries report the first in sorted key order", func(t *testing.T) {
		raw := map[string]*ModelMetaConfig{
			"zzz": {ContextTokens: -1},
			"aaa": {ContextTokens: -1},
		}
		_, err := validateModelMeta(raw)
		if err == nil {
			t.Fatal("want error")
		}
		if got := err.Error(); !strings.Contains(got, `"aaa"`) {
			t.Errorf("error = %q, want it to name the sorted-first key %q", got, "aaa")
		}
	})
}

// TestPriceKnown covers priceKnown's own layering (review-auth finding
// F1, 2026-09 audit): a pricing override or the built-in tables (via
// lookupPricing) count as known, and — the fix itself — a modelMeta entry
// marked Free counts as known too, checked by canonical id first and bare
// id second, matching modelPriceKnown's own two-id order
// (routes_unified.go).
func TestPriceKnown(t *testing.T) {
	t.Run("no pricing and no modelMeta is unknown", func(t *testing.T) {
		if priceKnown("openai/totally-unpriced", "totally-unpriced", nil, nil) {
			t.Error("want unknown")
		}
	})

	t.Run("builtin pricing table via bare id counts as known", func(t *testing.T) {
		if !priceKnown("openai/gpt-5", "gpt-5", nil, nil) {
			t.Error("want known: gpt-5 is in builtinPricing")
		}
	})

	t.Run("pricing override via canonical id counts as known", func(t *testing.T) {
		overrides := map[string]*ModelPricing{"local/my-model": {InputPerM: 1, OutputPerM: 1}}
		if !priceKnown("local/my-model", "my-model", overrides, nil) {
			t.Error("want known: override keyed on the canonical id")
		}
	})

	t.Run("modelMeta free:true via canonical id counts as known (the fix)", func(t *testing.T) {
		meta := map[string]*ModelMetaConfig{"local/free-model": {Free: true}}
		if !priceKnown("local/free-model", "free-model", nil, meta) {
			t.Error("want known: modelMeta declares this model free")
		}
	})

	t.Run("modelMeta free:true via bare id counts as known", func(t *testing.T) {
		meta := map[string]*ModelMetaConfig{"free-model": {Free: true}}
		if !priceKnown("local/free-model", "free-model", nil, meta) {
			t.Error("want known: bare-id modelMeta entry applies wherever the id resolves")
		}
	})

	t.Run("modelMeta entry without free:true does not count as known on its own", func(t *testing.T) {
		meta := map[string]*ModelMetaConfig{"local/ctx-only": {ContextTokens: 8000}}
		if priceKnown("local/ctx-only", "ctx-only", nil, meta) {
			t.Error("want unknown: a context-only modelMeta entry says nothing about price")
		}
	})

	t.Run("provider/model entry decides over a bare free:true entry, matching /v1/models display", func(t *testing.T) {
		meta := map[string]*ModelMetaConfig{
			"gpt-oss-120b":      {Free: true},
			"groq/gpt-oss-120b": {ContextTokens: 131072},
		}
		if modelMetaFree("groq/gpt-oss-120b", "gpt-oss-120b", meta) {
			t.Error("want not free: the exact provider/model entry wins, as lookupModelMetaConfig does for display")
		}
		if !modelMetaFree("local/gpt-oss-120b", "gpt-oss-120b", meta) {
			t.Error("want free: no provider/model entry, so the bare free:true entry applies")
		}
	})

	t.Run("nil modelMeta entry pointer is not dereferenced", func(t *testing.T) {
		meta := map[string]*ModelMetaConfig{"local/nil-entry": nil}
		if priceKnown("local/nil-entry", "nil-entry", nil, meta) {
			t.Error("want unknown: a nil map entry must not be treated as free")
		}
	})
}

func TestModelVisionCapable(t *testing.T) {
	t.Parallel()
	yes, no := true, false
	tests := []struct {
		cfg  map[string]*ModelMetaConfig
		name string
		want bool
	}{
		{nil, "nil cfg is capable", true},
		{map[string]*ModelMetaConfig{"other": {Vision: &no}}, "no entry is capable", true},
		{map[string]*ModelMetaConfig{"m": nil}, "nil entry is capable", true},
		{map[string]*ModelMetaConfig{"m": {ContextTokens: 5}}, "unset vision is capable", true},
		{map[string]*ModelMetaConfig{"m": {Vision: &no}}, "bare false", false},
		{map[string]*ModelMetaConfig{"m": {Vision: &yes}}, "bare true", true},
		{map[string]*ModelMetaConfig{"p/m": {Vision: &no}, "m": {Vision: &yes}}, "exact false beats bare true", false},
		{map[string]*ModelMetaConfig{"p/m": {Vision: &yes}, "m": {Vision: &no}}, "exact true beats bare false", true},
		{map[string]*ModelMetaConfig{"p/m": {ContextTokens: 9}, "m": {Vision: &no}}, "exact without vision falls through to bare false", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := visionCapable(configuredVision("p", "m", tt.cfg)); got != tt.want {
				t.Errorf("visionCapable(configuredVision) = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestModelMetaConfig_VisionJSONRoundTrip(t *testing.T) {
	t.Parallel()
	var unset, set ModelMetaConfig
	if err := json.Unmarshal([]byte(`{"contextTokens":1}`), &unset); err != nil {
		t.Fatal(err)
	}
	if unset.Vision != nil {
		t.Errorf("absent vision decoded to %v, want nil", *unset.Vision)
	}
	if err := json.Unmarshal([]byte(`{"vision":false}`), &set); err != nil {
		t.Fatal(err)
	}
	if set.Vision == nil || *set.Vision {
		t.Errorf("vision:false decoded to %v, want pointer to false", set.Vision)
	}
	out, err := json.Marshal(&unset)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "vision") {
		t.Errorf("unset vision must be omitted from JSON, got %s", out)
	}
}

func TestAdminModelMetaView_Vision(t *testing.T) {
	t.Parallel()
	yes, no := true, false
	cfg := map[string]*ModelMetaConfig{
		"p/seen":  {Vision: &yes},
		"p/blind": {Vision: &no},
		"p/other": {ContextTokens: 1000},
	}
	cases := []struct {
		want     *bool
		model    string
		wantJSON bool
	}{
		{&yes, "seen", true},
		{&no, "blind", true},
		{nil, "other", false},
		{nil, "absent", false},
	}
	for _, c := range cases {
		view := buildAdminModelMetaView(resolveModelMeta("p", c.model, cfg, 0, false))
		if (view.Vision == nil) != (c.want == nil) || (c.want != nil && *view.Vision != *c.want) {
			t.Fatalf("%s: Vision = %v, want %v", c.model, view.Vision, c.want)
		}
		raw, err := json.Marshal(view)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(raw), `"vision"`); got != c.wantJSON {
			t.Fatalf("%s: json %s, vision present = %v, want %v", c.model, raw, got, c.wantJSON)
		}
	}
}

func boolPtr(v bool) *bool { return &v }

func TestDiscoveredVisionOf(t *testing.T) {
	t.Parallel()
	tests := []struct {
		want  *bool
		name  string
		entry string
	}{
		{nil, "vllm sends nothing", `{"id":"m","max_model_len":8192}`},
		{boolPtr(false), "llama.cpp text only", `{"id":"m","architecture":{"input_modalities":["text"],"output_modalities":["text"]}}`},
		{boolPtr(true), "openrouter image", `{"id":"m","architecture":{"input_modalities":["text","image"]}}`},
		{nil, "empty modality list is unknown", `{"id":"m","architecture":{"input_modalities":[]}}`},
		{boolPtr(true), "open webui true", `{"id":"m","info":{"meta":{"capabilities":{"vision":true}}}}`},
		{boolPtr(false), "open webui false beats image modality", `{"id":"m","architecture":{"input_modalities":["image"]},"info":{"meta":{"capabilities":{"vision":false}}}}`},
		{nil, "architecture as a string is ignored", `{"id":"m","architecture":"llama"}`},
		{boolPtr(true), "info without vision falls back to modalities", `{"id":"m","architecture":{"input_modalities":["text","image"]},"info":{"meta":{}}}`},
		{nil, "vision of wrong type is ignored", `{"id":"m","info":{"meta":{"capabilities":{"vision":"yes"}}}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var e modelMetadataEntry
			require.NoError(t, json.Unmarshal([]byte(tt.entry), &e))
			got := discoveredVisionOf(e.Architecture, e.Info)
			if tt.want == nil {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, *tt.want, *got)
		})
	}
}

// A llama.cpp-style `capabilities` array next to the fields we read must not fail the whole payload.
func TestFetchModelMetadata_CapturesVisionPerUpstream(t *testing.T) {
	t.Parallel()
	main := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"data":[{"id":"main","max_model_len":4096,"capabilities":["completion"],"architecture":{"input_modalities":["text"]}}]}`)
	}))
	t.Cleanup(main.Close)
	vis := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"data":[{"id":"ds","max_model_len":1048576,"info":{"meta":{"capabilities":{"vision":true}}}},{"id":"main","architecture":{"input_modalities":["image"]}}]}`)
	}))
	t.Cleanup(vis.Close)
	ad := newOpenAIAdapter("d1", main.URL, "")
	ad.modelBases = map[string]string{"ds": vis.URL}
	ad.metadataPath = "/v1/models"

	ctxs, err := ad.fetchModelMetadata(context.Background())
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"main": 4096, "ds": 1048576}, ctxs)

	got := ad.discoveredVision()
	require.Len(t, got, 2)
	assert.False(t, got["main"], "main's own upstream wins over another upstream's entry for the same id")
	assert.True(t, got["ds"])
}

func TestRegistry_ResolveMetaUsesDiscoveredVision(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"data":[{"id":"ds","info":{"meta":{"capabilities":{"vision":true}}}},{"id":"txt","architecture":{"input_modalities":["text"]}},{"id":"plain"}]}`)
	}))
	t.Cleanup(srv.Close)
	ad := newOpenAIAdapter("d1", srv.URL, "")
	ad.metadataPath = "/v1/models"
	cfg := &Config{
		Providers: map[string]*ProviderConfig{"d1": {Discovery: true, MetadataPath: "/v1/models"}},
		ModelMeta: map[string]*ModelMetaConfig{"txt": {Vision: boolPtr(true)}},
	}
	reg, err := newModelRegistry(map[string]providerAdapter{"d1": ad}, cfg, func(string, ...any) {})
	require.NoError(t, err)
	reg.captureModelMetadata(context.Background(), "d1", ad, reg.states["d1"])

	ds := reg.resolveMetaFor("d1", "ds")
	require.NotNil(t, ds.Vision)
	assert.True(t, *ds.Vision)

	txt := reg.resolveMetaFor("d1", "txt")
	require.NotNil(t, txt.Vision)
	assert.True(t, *txt.Vision, "operator modelMeta beats discovery")

	assert.Nil(t, reg.resolveMetaFor("d1", "plain").Vision, "nothing known stays unknown")
}

func TestResolveAliasModelMeta_AliasVisionWins(t *testing.T) {
	t.Parallel()
	cfg := map[string]*ModelMetaConfig{
		"m":    {Vision: boolPtr(true)},
		"fast": {Vision: boolPtr(false)},
	}
	got := resolveAliasModelMeta("fast", "p", "m", cfg, 0, false)
	require.NotNil(t, got.Vision)
	assert.False(t, *got.Vision)

	inherited := resolveAliasModelMeta("other", "p", "m", cfg, 0, false)
	require.NotNil(t, inherited.Vision)
	assert.True(t, *inherited.Vision)
}

func TestModelObject_Capabilities(t *testing.T) {
	t.Parallel()
	tests := []struct {
		vision     *bool
		name       string
		modalities []any
	}{
		{name: "unknown omits both fields"},
		{name: "vision", vision: boolPtr(true), modalities: []any{"text", "image"}},
		{name: "text only", vision: boolPtr(false), modalities: []any{"text"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			raw, err := json.Marshal(modelObject("m", "p", resolvedModelMeta{Vision: tt.vision}))
			require.NoError(t, err)
			var obj map[string]any
			require.NoError(t, json.Unmarshal(raw, &obj))
			if tt.vision == nil {
				assert.NotContains(t, obj, "architecture")
				assert.NotContains(t, obj, "info")
				return
			}
			assert.Equal(t, tt.modalities, obj["architecture"].(map[string]any)["input_modalities"])
			caps := obj["info"].(map[string]any)["meta"].(map[string]any)["capabilities"].(map[string]any)
			assert.Equal(t, *tt.vision, caps["vision"])

			var e modelMetadataEntry
			require.NoError(t, json.Unmarshal(raw, &e))
			back := discoveredVisionOf(e.Architecture, e.Info)
			require.NotNil(t, back, "a downstream gateway reads back what this one emits")
			assert.Equal(t, *tt.vision, *back)
		})
	}
}

func TestHandleModels_EmitsVision(t *testing.T) {
	t.Parallel()
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"uni": {Type: "openai", APIKey: "sk-test", Models: []string{"ds", "plain"}},
	}
	cfg.ModelMeta = map[string]*ModelMetaConfig{"ds": {Vision: boolPtr(true)}}
	cfg.ModelAliases = map[string]string{"model-fast": "uni/ds"}
	h := newModelsCatalogGateway(t, cfg)

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer sk-user")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var body struct {
		Data []modelMetadataEntry `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	got := map[string]*bool{}
	for _, e := range body.Data {
		got[e.ID] = discoveredVisionOf(e.Architecture, e.Info)
	}
	for _, id := range []string{"ds", "model-fast"} {
		require.NotNil(t, got[id], id)
		assert.True(t, *got[id], id)
	}
	assert.Nil(t, got["plain"])
}

func TestVisionCapable(t *testing.T) {
	t.Parallel()
	assert.True(t, visionCapable(nil), "unknown keeps the candidate")
	assert.True(t, visionCapable(boolPtr(true)))
	assert.False(t, visionCapable(boolPtr(false)))
}

func newModelsCatalogGateway(t *testing.T, cfg *Config) http.Handler {
	t.Helper()
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "tester", Group: "default", APIKey: "sk-user"}}}
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	require.NoError(t, err)
	return h
}

func TestHandleModels_MaxContextLength(t *testing.T) {
	t.Parallel()
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"openai": {Type: "openai", APIKey: "sk-test", Models: []string{"known", "mystery-model", "big", "small", "shared"}},
		"other":  {Type: "openai", APIKey: "sk-test", Models: []string{"shared"}},
	}
	cfg.ModelMeta = map[string]*ModelMetaConfig{
		"known":         {ContextTokens: 128000},
		"openai/shared": {ContextTokens: 64000},
		"big":           {ContextTokens: 200000},
		"small":         {ContextTokens: 32000},
		"override":      {ContextTokens: 8000},
	}
	cfg.ModelAliases = map[string]string{
		"inherit":  "openai/known",
		"override": "openai/known",
	}
	cfg.SmartRouters = map[string]*SmartRouterConfig{
		"smart": {Tiers: []SmartRouterTier{{Name: "low", Models: []string{"openai/big", "openai/small"}}}},
	}
	h := newModelsCatalogGateway(t, cfg)

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer sk-user")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var body struct {
		Data []map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	byID := make(map[string]map[string]any, len(body.Data))
	for _, e := range body.Data {
		byID[e["id"].(string)] = e
	}

	cases := []struct {
		name string
		id   string
		want int
	}{
		{"modelMeta contextTokens set", "known", 128000},
		{"provider/model form", "openai/shared", 64000},
		{"provider/model form without metadata", "other/shared", 0},
		{"unknown omits the field", "mystery-model", 0},
		{"alias inherits target", "inherit", 128000},
		{"alias with own override", "override", 8000},
		{"smart router largest target window", "smart", 200000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entry, ok := byID[tc.id]
			require.True(t, ok, "missing %q in %v", tc.id, byID)
			got, present := entry["max_context_length"]
			if tc.want == 0 {
				assert.False(t, present, "max_context_length must be omitted, got %v", got)
				return
			}
			assert.Equal(t, float64(tc.want), got)
			assert.Equal(t, entry["context_window"], got)
		})
	}
}

// A downstream gateway reading this gateway's /v1/models through
// metadataPath must learn the same context values the producer advertises.
func TestHandleModels_MaxContextLength_RoundTripsThroughMetadataFetcher(t *testing.T) {
	t.Parallel()
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"openai": {Type: "openai", APIKey: "sk-test", Models: []string{"known", "mystery-model"}},
	}
	cfg.ModelMeta = map[string]*ModelMetaConfig{"known": {ContextTokens: 128000}}
	cfg.ModelAliases = map[string]string{"inherit": "openai/known"}
	h := newModelsCatalogGateway(t, cfg)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer sk-user")
		h.ServeHTTP(w, r)
	}))
	defer upstream.Close()

	a := newOpenAIAdapter("down", upstream.URL, "sk-user")
	a.metadataPath = "/v1/models"
	got, err := a.fetchModelMetadata(context.Background())
	require.NoError(t, err)

	assert.Equal(t, map[string]int{
		"known":   128000,
		"inherit": 128000,
	}, got)
}
