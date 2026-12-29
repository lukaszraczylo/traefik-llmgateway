package main

import (
	"go/parser"
	"go/token"
	"reflect"
	"strings"
	"testing"
	"time"
)

var (
	fixtureNow  = time.Date(2026, time.August, 1, 0, 0, 0, 0, time.UTC)
	fixtureOpts = pruneOptions{now: fixtureNow, maxAgeMonths: defaultMaxAgeMonths}
)

// fixtureJSON is a small LiteLLM file covering each pruning and collision
// branch: sample_spec, disallowed provider and mode, null costs, prefixed
// collisions, float token counts, zero output cost, no token limits.
const fixtureJSON = `{
  "sample_spec": {
    "litellm_provider": "one of https://docs.litellm.ai/docs/providers",
    "input_cost_per_token": 0.0,
    "output_cost_per_token": 0.0,
    "max_input_tokens": "max input tokens, if the provider specifies it."
  },
  "gpt-5": {
    "litellm_provider": "openai", "mode": "chat",
    "input_cost_per_token": 1.25e-06, "output_cost_per_token": 1.0e-05,
    "max_input_tokens": 400000, "max_tokens": 128000
  },
  "bedrock/some-model": {
    "litellm_provider": "bedrock", "mode": "chat",
    "input_cost_per_token": 1e-06, "output_cost_per_token": 1e-06,
    "max_input_tokens": 100000
  },
  "openai/dalle": {
    "litellm_provider": "openai", "mode": "image_generation",
    "output_cost_per_image": 0.04
  },
  "openai/null-cost": {
    "litellm_provider": "openai", "mode": "chat",
    "input_cost_per_token": null, "output_cost_per_token": null,
    "max_input_tokens": 1000
  },
  "deepseek-chat": {
    "litellm_provider": "deepseek", "mode": "chat",
    "input_cost_per_token": 2.8e-07, "output_cost_per_token": 4.2e-07,
    "max_input_tokens": 131072, "max_tokens": 8192
  },
  "deepseek/deepseek-chat": {
    "litellm_provider": "deepseek", "mode": "chat",
    "input_cost_per_token": 2.8e-07, "output_cost_per_token": 4.2e-07,
    "max_input_tokens": 131072, "max_tokens": 8192
  },
  "dashscope/deepseek-v4-flash": {
    "litellm_provider": "dashscope", "mode": "chat",
    "input_cost_per_token": 2e-07, "output_cost_per_token": 4e-07,
    "max_input_tokens": 1000000
  },
  "deepseek-v4-flash": {
    "litellm_provider": "deepseek", "mode": "chat",
    "input_cost_per_token": 4.4e-07, "output_cost_per_token": 1.32e-06,
    "max_input_tokens": 131072
  },
  "deepseek/deepseek-v4-flash": {
    "litellm_provider": "deepseek", "mode": "chat",
    "input_cost_per_token": 4.4e-07, "output_cost_per_token": 1.32e-06,
    "max_input_tokens": 131072
  },
  "xai/grok-4-fast-reasoning": {
    "litellm_provider": "xai", "mode": "chat",
    "input_cost_per_token": 2e-07, "output_cost_per_token": 5e-07,
    "max_input_tokens": 2000000.0, "max_tokens": 2000000.0
  },
  "openai/whisper-notmode": {
    "litellm_provider": "openai", "mode": "audio_transcription",
    "input_cost_per_token": 1e-06, "output_cost_per_token": 1e-06,
    "max_input_tokens": 16000
  },
  "text-embedding-3-large": {
    "litellm_provider": "openai", "mode": "embedding",
    "input_cost_per_token": 1.3e-07, "output_cost_per_token": 0.0,
    "max_input_tokens": 8191, "max_tokens": 8191
  },
  "openai/no-max-tokens-at-all": {
    "litellm_provider": "openai", "mode": "chat",
    "input_cost_per_token": 1e-06, "output_cost_per_token": 2e-06
  },
  "minimax/MiniMax-M2.1-lightning": {
    "litellm_provider": "minimax", "mode": "chat",
    "input_cost_per_token": 3e-07, "output_cost_per_token": 2.4e-06,
    "max_input_tokens": 1000000
  },
  "claude-haiku-4-5": {
    "litellm_provider": "anthropic", "mode": "chat",
    "input_cost_per_token": 1e-06, "output_cost_per_token": 5e-06,
    "max_input_tokens": 200000, "max_tokens": 64000
  },
  "moonshot/kimi-k2.5": {
    "litellm_provider": "moonshot", "mode": "chat",
    "input_cost_per_token": 6e-07, "output_cost_per_token": 2.5e-06,
    "max_input_tokens": 262144
  }
}`

// All top-level keys of fixtureJSON, pruned ones included.
const fixtureUpstreamKeyCount = 17

// TestParseAndPrune_Golden: fixture in, exact pruned table out.
func TestParseAndPrune_Golden(t *testing.T) {
	got, totalUpstream, err := parseAndPrune([]byte(fixtureJSON), fixtureOpts)
	if err != nil {
		t.Fatalf("parseAndPrune: %v", err)
	}
	if totalUpstream != fixtureUpstreamKeyCount {
		t.Errorf("totalUpstream = %d, want %d", totalUpstream, fixtureUpstreamKeyCount)
	}

	want := map[string]builtinEntry{
		"gpt-5": {ContextTokens: 400000, InputCostPerMTokMicroUSD: 1_250_000, OutputCostPerMTokMicroUSD: 10_000_000},
		// A bare key beats a prefixed one with identical values.
		"deepseek-chat": {ContextTokens: 131072, InputCostPerMTokMicroUSD: 280_000, OutputCostPerMTokMicroUSD: 420_000},
		// And one with different values.
		"deepseek-v4-flash":     {ContextTokens: 131072, InputCostPerMTokMicroUSD: 440_000, OutputCostPerMTokMicroUSD: 1_320_000},
		"grok-4-fast-reasoning": {ContextTokens: 2_000_000, InputCostPerMTokMicroUSD: 200_000, OutputCostPerMTokMicroUSD: 500_000},
		// A zero output cost is known, not missing.
		"text-embedding-3-large": {ContextTokens: 8191, InputCostPerMTokMicroUSD: 130_000, OutputCostPerMTokMicroUSD: 0},
		// No token limits: ContextTokens 0, cost kept.
		"no-max-tokens-at-all": {ContextTokens: 0, InputCostPerMTokMicroUSD: 1_000_000, OutputCostPerMTokMicroUSD: 2_000_000},
		// MiniMax-M2.1-lightning: LiteLLM's own entry, kept as-is.
		"MiniMax-M2.1-lightning": {ContextTokens: 1_000_000, InputCostPerMTokMicroUSD: 300_000, OutputCostPerMTokMicroUSD: 2_400_000},
		// The naming-bridge duplicate.
		"MiniMax-M2.1-highspeed": {ContextTokens: 1_000_000, InputCostPerMTokMicroUSD: 300_000, OutputCostPerMTokMicroUSD: 2_400_000},
		// Canonical bare keys need no bridge or prefix strip.
		"claude-haiku-4-5": {ContextTokens: 200_000, InputCostPerMTokMicroUSD: 1_000_000, OutputCostPerMTokMicroUSD: 5_000_000},
		// The "moonshot/" prefix is stripped like any allowlisted one.
		"kimi-k2.5": {ContextTokens: 262144, InputCostPerMTokMicroUSD: 600_000, OutputCostPerMTokMicroUSD: 2_500_000},
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseAndPrune(fixtureJSON) =\n%#v\nwant\n%#v", got, want)
	}
}

// TestRenderGoSource_ValidSortedGo: the output parses, is sorted and has the
// provenance header.
func TestRenderGoSource_ValidSortedGo(t *testing.T) {
	table := map[string]builtinEntry{
		"zzz-model": {ContextTokens: 1, InputCostPerMTokMicroUSD: 1, OutputCostPerMTokMicroUSD: 1},
		"aaa-model": {ContextTokens: 2, InputCostPerMTokMicroUSD: 2, OutputCostPerMTokMicroUSD: 2},
	}
	src, err := renderGoSource(table, sourceMeta{sourceDigest: "deadbeefcafe", totalUpstream: 3111, kept: 2})
	if err != nil {
		t.Fatalf("renderGoSource: %v", err)
	}

	if _, err := parser.ParseFile(token.NewFileSet(), "pricing_data_gen.go", src, parser.AllErrors); err != nil {
		t.Fatalf("generated source does not parse as valid Go: %v\n%s", err, src)
	}
	if !strings.Contains(src, "package traefikllmgateway") {
		t.Error("generated source missing package declaration")
	}
	if !strings.Contains(src, litellmSourceURL) {
		t.Error("generated source missing source URL provenance comment")
	}
	if !strings.Contains(src, "deadbeefcafe") || !strings.Contains(src, "3111") {
		t.Error("generated source missing source-digest / upstream count provenance comment")
	}
	if got, want := strings.Index(src, `"aaa-model"`), strings.Index(src, `"zzz-model"`); got == -1 || want == -1 || got > want {
		t.Errorf(`entries not sorted: index("aaa-model")=%d, index("zzz-model")=%d, want aaa before zzz`, got, want)
	}
}

// TestChooseWinner_Deterministic: bare, then provider priority, then full key.
func TestChooseWinner_Deterministic(t *testing.T) {
	cands := []candidate{
		{fullKey: "dashscope/x", provider: "dashscope", bare: false, entry: builtinEntry{ContextTokens: 1}},
		{fullKey: "deepseek/x", provider: "deepseek", bare: false, entry: builtinEntry{ContextTokens: 2}},
		{fullKey: "x", provider: "deepseek", bare: true, entry: builtinEntry{ContextTokens: 3}},
	}
	if got := chooseWinner(cands); got.entry.ContextTokens != 3 {
		t.Errorf("chooseWinner picked ContextTokens=%d, want 3 (the bare candidate)", got.entry.ContextTokens)
	}

	// With no bare candidate, provider priority decides: "deepseek"
	// precedes "dashscope" in providerPriority.
	noBare := []candidate{
		{fullKey: "dashscope/x", provider: "dashscope", bare: false, entry: builtinEntry{ContextTokens: 1}},
		{fullKey: "deepseek/x", provider: "deepseek", bare: false, entry: builtinEntry{ContextTokens: 2}},
	}
	if got := chooseWinner(noBare); got.entry.ContextTokens != 2 {
		t.Errorf("chooseWinner picked ContextTokens=%d, want 2 (deepseek outranks dashscope)", got.entry.ContextTokens)
	}
}

// TestApplyNamingBridges_DoesNotOverwriteExistingEntry: a directly priced id
// wins over a bridge.
func TestApplyNamingBridges_DoesNotOverwriteExistingEntry(t *testing.T) {
	winners := map[string]candidate{
		"MiniMax-M2.1-lightning": {provider: "minimax", entry: builtinEntry{ContextTokens: 1_000_000, InputCostPerMTokMicroUSD: 300_000, OutputCostPerMTokMicroUSD: 2_400_000}},
		// A directly-priced, independent "-highspeed" entry with a
		// DIFFERENT value than the lightning entry would bridge to.
		"MiniMax-M2.1-highspeed": {provider: "minimax", entry: builtinEntry{ContextTokens: 500_000, InputCostPerMTokMicroUSD: 999, OutputCostPerMTokMicroUSD: 999}},
	}
	table := make(map[string]builtinEntry, len(winners))
	for bare, w := range winners {
		table[bare] = w.entry
	}
	applyNamingBridges(table, winners)

	want := builtinEntry{ContextTokens: 500_000, InputCostPerMTokMicroUSD: 999, OutputCostPerMTokMicroUSD: 999}
	if got := table["MiniMax-M2.1-highspeed"]; got != want {
		t.Errorf(`table["MiniMax-M2.1-highspeed"] = %+v, want %+v (its own direct LiteLLM entry, not the bridged duplicate)`, got, want)
	}
}

// TestContentDigest: equal bytes give equal digests, so a re-run makes no diff.
func TestContentDigest(t *testing.T) {
	a := contentDigest([]byte(`{"gpt-5":{}}`))
	b := contentDigest([]byte(`{"gpt-5":{}}`))
	c := contentDigest([]byte(`{"gpt-5":{"changed":true}}`))

	if a != b {
		t.Errorf("contentDigest is not deterministic: %q != %q for identical input", a, b)
	}
	if a == c {
		t.Errorf("contentDigest(%q) == contentDigest(%q) = %q, want different digests for different input", `{"gpt-5":{}}`, `{"gpt-5":{"changed":true}}`, a)
	}
	if len(a) != contentDigestLen {
		t.Errorf("len(contentDigest(...)) = %d, want %d", len(a), contentDigestLen)
	}
}

func TestIsStale(t *testing.T) {
	now := time.Date(2026, time.September, 29, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name, id, deprecated string
		want                 bool
	}{
		{"undated alias kept", "claude-opus-4-1", "", false},
		{"recent compact date kept", "claude-sonnet-5-20260401", "", false},
		{"old compact date dropped", "claude-opus-4-1-20250805", "", true},
		{"old dashed date dropped", "gpt-4o-2024-11-20", "", true},
		{"just inside cutoff kept", "model-2025-10-01", "", false},
		{"just outside cutoff dropped", "model-2025-09-28", "", true},
		{"date mid-id dropped", "gpt-4o-2024-11-20-preview", "", true},
		{"short MMDD suffix ignored", "grok-4.20-experimental-beta-0304", "", false},
		{"invalid month ignored", "model-20251301", "", false},
		{"past deprecation dropped", "gpt-4-turbo", "2025-06-01", true},
		{"future deprecation kept", "gpt-4-turbo", "2027-01-01", false},
		{"bad deprecation format ignored", "gpt-4-turbo", "soon", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := pruneOptions{now: now, maxAgeMonths: defaultMaxAgeMonths}
			if got := isStale(tc.id, tc.deprecated, opts); got != tc.want {
				t.Errorf("isStale(%q, %q) = %v, want %v", tc.id, tc.deprecated, got, tc.want)
			}
		})
	}
}

func TestParseAndPrune_DropsStaleEntries(t *testing.T) {
	const data = `{
  "gpt-fresh": {"litellm_provider": "openai", "mode": "chat", "input_cost_per_token": 1e-6, "output_cost_per_token": 2e-6},
  "gpt-old-2024-05-13": {"litellm_provider": "openai", "mode": "chat", "input_cost_per_token": 1e-6, "output_cost_per_token": 2e-6},
  "gpt-dead": {"litellm_provider": "openai", "mode": "chat", "deprecation_date": "2026-01-01", "input_cost_per_token": 1e-6, "output_cost_per_token": 2e-6}
}`
	got, _, err := parseAndPrune([]byte(data), fixtureOpts)
	if err != nil {
		t.Fatalf("parseAndPrune: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("kept %d entries %v, want only gpt-fresh", len(got), got)
	}
	if _, ok := got["gpt-fresh"]; !ok {
		t.Errorf("gpt-fresh missing from %v", got)
	}
}

func TestIsStale_Options(t *testing.T) {
	now := time.Date(2026, time.September, 29, 0, 0, 0, 0, time.UTC)
	const old = "gpt-4o-2024-08-06"
	tests := []struct {
		name string
		opts pruneOptions
		id   string
		want bool
	}{
		{"default drops old", pruneOptions{now: now, maxAgeMonths: 12}, old, true},
		{"zero disables rule", pruneOptions{now: now, maxAgeMonths: 0}, old, false},
		{"negative disables rule", pruneOptions{now: now, maxAgeMonths: -1}, old, false},
		{"longer window keeps", pruneOptions{now: now, maxAgeMonths: 36}, old, false},
		{"shorter window drops more", pruneOptions{now: now, maxAgeMonths: 3}, "model-2026-03-01", true},
		{"keep flag exempts", pruneOptions{now: now, maxAgeMonths: 12, keep: map[string]bool{old: true}}, old, false},
		{"alwaysKeep exempts", pruneOptions{now: now, maxAgeMonths: 12}, "claude-sonnet-4-5-20250929", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isStale(tc.id, "", tc.opts); got != tc.want {
				t.Errorf("isStale(%q) = %v, want %v", tc.id, got, tc.want)
			}
		})
	}
}
