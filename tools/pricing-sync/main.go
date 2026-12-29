// Command pricing-sync regenerates pricing_data_gen.go, the built-in table of
// context window and cost per model that resolveModelMeta falls back to. It
// fetches LiteLLM's price file at build time only, never at plugin runtime.
//
// Pruning keeps the interpreted table small. An entry must pass all of:
//   - a provider in allowedProviders (only those whose model ids operators use
//     bare; openrouter and novita are left out to keep the table small);
//   - a mode in allowedModes;
//   - numeric input and output cost per token (undecodable entries are
//
// skipped);
//   - freshness: deprecation_date not past, and no date in the id older than
//     -max-age-months (0 disables). Undated ids are kept; -keep and alwaysKeep
//     are exempt.
//
// The table is keyed by bare id, so chooseWinner picks one of several LiteLLM
// keys. namingBridges copies an entry under a second name where a provider's
// API names the same model differently.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"go/format"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// litellmSourceURL is fetched on every `make pricing-sync`.
const litellmSourceURL = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"

// fetchTimeout bounds the fetch of a ~2MB file.
const fetchTimeout = 60 * time.Second

// microUSDPerUSDPerToken converts USD per token to micro-USD per million
// tokens: 1e6 tokens * 1e6 micro-USD.
const microUSDPerUSDPerToken = 1e12

// sampleSpecKey is LiteLLM's schema-example entry.
const sampleSpecKey = "sample_spec"

// defaultMaxAgeMonths is the -max-age-months flag's default.
const defaultMaxAgeMonths = 12

// alwaysKeep lists ids that the freshness rule never drops because they are
// still served.
var alwaysKeep = map[string]bool{
	"claude-sonnet-4-5-20250929": true,
}

// pruneOptions is the freshness rule's configuration. maxAgeMonths <= 0
// turns the rule off.
type pruneOptions struct {
	now          time.Time
	keep         map[string]bool
	maxAgeMonths int
}

// idDatePattern finds a full calendar date in a model id, as YYYYMMDD or
// YYYY-MM-DD, delimited by the id's ends or a "-" or "_".
var idDatePattern = regexp.MustCompile(`(?:^|[-_])(20\d{2})-?(0[1-9]|1[0-2])-?(0[1-9]|[12]\d|3[01])(?:$|[-_])`)

// isStale reports an entry whose deprecation_date is before opts.now, or whose
// id date is older than opts.maxAgeMonths. Ids in opts.keep and alwaysKeep
// never fail.
func isStale(bareID, deprecationDate string, opts pruneOptions) bool {
	if opts.maxAgeMonths <= 0 || opts.keep[bareID] || alwaysKeep[bareID] {
		return false
	}
	if deprecationDate != "" {
		if d, err := time.Parse("2006-01-02", deprecationDate); err == nil && d.Before(opts.now) {
			return true
		}
	}
	m := idDatePattern.FindStringSubmatch(bareID)
	if m == nil {
		return false
	}
	d, err := time.Parse("20060102", m[1]+m[2]+m[3])
	if err != nil {
		return false
	}
	return d.Before(opts.now.AddDate(0, -opts.maxAgeMonths, 0))
}

// allowedProviders is the provider allowlist. LiteLLM files Qwen under
// "dashscope"; it has no "qwen" or "alibaba" provider.
var allowedProviders = map[string]bool{
	"openai":    true,
	"anthropic": true,
	"deepseek":  true,
	"xai":       true, // Grok
	"minimax":   true,
	"cerebras":  true,
	"dashscope": true, // Qwen / Alibaba Cloud
	// moonshot holds the Kimi models.
	"moonshot": true,
}

// providerPriority orders allowedProviders for chooseWinner's collision
// tiebreak — same set, as a stable slice instead of a randomly-ordered
// map.
var providerPriority = []string{"openai", "anthropic", "deepseek", "xai", "minimax", "cerebras", "dashscope", "moonshot"}

// allowedModes is the mode allowlist.
var allowedModes = map[string]bool{"chat": true, "embedding": true}

// namingBridge is one entry of namingBridges.
type namingBridge struct {
	provider   string
	fromSuffix string
	toSuffix   string
}

// namingBridges: LiteLLM calls MiniMax's fast tier "-lightning", MiniMax's API
// reports "-highspeed". MiniMax-M2.7 has no LiteLLM entry; price it in
// modelMeta.
var namingBridges = []namingBridge{
	{provider: "minimax", fromSuffix: "-lightning", toSuffix: "-highspeed"},
}

// applyNamingBridges duplicates each matching winner under the bridged id. A
// directly priced id always wins.
func applyNamingBridges(table map[string]builtinEntry, winners map[string]candidate) {
	for bare, w := range winners {
		for _, br := range namingBridges {
			if w.provider != br.provider || !strings.HasSuffix(bare, br.fromSuffix) {
				continue
			}
			bridged := strings.TrimSuffix(bare, br.fromSuffix) + br.toSuffix
			if _, exists := table[bridged]; exists {
				continue
			}
			table[bridged] = w.entry
		}
	}
}

// litellmEntry is the subset read. Token fields are *float64 because some
// entries report JSON floats (2000000.0), which *int rejects.
type litellmEntry struct {
	DeprecationDate    string   `json:"deprecation_date"`
	InputCostPerToken  *float64 `json:"input_cost_per_token"`
	OutputCostPerToken *float64 `json:"output_cost_per_token"`
	CacheReadCost      *float64 `json:"cache_read_input_token_cost"`
	CacheCreationCost  *float64 `json:"cache_creation_input_token_cost"`
	MaxInputTokens     *float64 `json:"max_input_tokens"`
	MaxTokens          *float64 `json:"max_tokens"`
	LiteLLMProvider    string   `json:"litellm_provider"`
	Mode               string   `json:"mode"`
}

// builtinEntry mirrors the plugin's builtinModelMeta, so the generator does not
// import the plugin.
type builtinEntry struct {
	ContextTokens                  int
	InputCostPerMTokMicroUSD       int64
	OutputCostPerMTokMicroUSD      int64
	CachedInputCostPerMTokMicroUSD int64
	CacheWriteCostPerMTokMicroUSD  int64
}

// candidate is one LiteLLM key competing for a bare id.
type candidate struct {
	fullKey  string
	provider string
	entry    builtinEntry
	bare     bool // true when fullKey itself carried no "provider/" prefix
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "pricing-sync: FAIL:", err)
		os.Exit(1)
	}
}

func run() error {
	maxAge := flag.Int("max-age-months", defaultMaxAgeMonths, "drop entries older than this many months; 0 disables the freshness rule")
	keepList := flag.String("keep", "", "comma-separated bare ids the freshness rule never drops")
	flag.Parse()
	repoRoot := "."
	if flag.NArg() > 0 {
		repoRoot = flag.Arg(0)
	}
	keep := map[string]bool{}
	for _, id := range strings.Split(*keepList, ",") {
		if id = strings.TrimSpace(id); id != "" {
			keep[id] = true
		}
	}
	outPath := filepath.Join(repoRoot, "pricing_data_gen.go")

	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()

	data, err := fetchLiteLLMPrices(ctx, litellmSourceURL)
	if err != nil {
		return fmt.Errorf("fetch %s: %w", litellmSourceURL, err)
	}

	table, totalUpstream, err := parseAndPrune(data, pruneOptions{now: time.Now(), maxAgeMonths: *maxAge, keep: keep})
	if err != nil {
		return fmt.Errorf("parse and prune: %w", err)
	}

	src, err := renderGoSource(table, sourceMeta{
		sourceDigest:  contentDigest(data),
		totalUpstream: totalUpstream,
		kept:          len(table),
	})
	if err != nil {
		return fmt.Errorf("render generated source: %w", err)
	}

	if err := os.WriteFile(outPath, []byte(src), 0o644); err != nil { //nolint:gosec // generated Go source, not a secret
		return fmt.Errorf("write %s: %w", outPath, err)
	}

	fmt.Printf("pricing-sync: wrote %s: %d entries kept (pruned from %d upstream entries)\n", outPath, len(table), totalUpstream)
	return nil
}

// fetchLiteLLMPrices issues the network fetch, returning the raw
// response body.
func fetchLiteLLMPrices(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("do request: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // read-side close

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	return body, nil
}

// parseAndPrune applies the pruning rules to LiteLLM's {key: entry} object and
// returns the table and the total key count.
func parseAndPrune(data []byte, opts pruneOptions) (map[string]builtinEntry, int, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, 0, fmt.Errorf("decode top-level object: %w", err)
	}

	byBare := make(map[string][]candidate)
	for key, rawEntry := range raw {
		if key == sampleSpecKey {
			continue
		}
		var e litellmEntry
		if err := json.Unmarshal(rawEntry, &e); err != nil {
			// An entry of another shape is not a model.
			continue
		}
		if !allowedProviders[e.LiteLLMProvider] || !allowedModes[e.Mode] {
			continue
		}
		if e.InputCostPerToken == nil || e.OutputCostPerToken == nil {
			continue
		}

		bare, isBareKey := bareModelID(key, e.LiteLLMProvider)
		if isStale(bare, e.DeprecationDate, opts) {
			continue
		}
		entry := builtinEntry{
			ContextTokens:             contextTokens(e),
			InputCostPerMTokMicroUSD:  microUSDPerMTok(*e.InputCostPerToken),
			OutputCostPerMTokMicroUSD: microUSDPerMTok(*e.OutputCostPerToken),
		}
		if e.CacheReadCost != nil && *e.CacheReadCost > 0 {
			entry.CachedInputCostPerMTokMicroUSD = microUSDPerMTok(*e.CacheReadCost)
		}
		if e.CacheCreationCost != nil && *e.CacheCreationCost > 0 {
			entry.CacheWriteCostPerMTokMicroUSD = microUSDPerMTok(*e.CacheCreationCost)
		}
		byBare[bare] = append(byBare[bare], candidate{
			fullKey:  key,
			provider: e.LiteLLMProvider,
			bare:     isBareKey,
			entry:    entry,
		})
	}

	winners := make(map[string]candidate, len(byBare))
	for bare, candidates := range byBare {
		winners[bare] = chooseWinner(candidates)
	}

	table := make(map[string]builtinEntry, len(winners))
	for bare, w := range winners {
		table[bare] = w.entry
	}
	applyNamingBridges(table, winners)

	return table, len(raw), nil
}

// bareModelID strips a "{provider}/" prefix and reports whether key was already
// bare.
func bareModelID(key, provider string) (bare string, isBareKey bool) {
	prefix := provider + "/"
	if strings.HasPrefix(key, prefix) {
		return strings.TrimPrefix(key, prefix), false
	}
	return key, true
}

// contextTokens is max_input_tokens, else max_tokens, else 0 (unknown).
func contextTokens(e litellmEntry) int {
	if e.MaxInputTokens != nil && *e.MaxInputTokens > 0 {
		return int(math.Round(*e.MaxInputTokens))
	}
	if e.MaxTokens != nil && *e.MaxTokens > 0 {
		return int(math.Round(*e.MaxTokens))
	}
	return 0
}

// microUSDPerMTok converts and rounds to nearest, so float drift cannot
// undershoot by one unit.
func microUSDPerMTok(costPerToken float64) int64 {
	return int64(math.Round(costPerToken * microUSDPerUSDPerToken))
}

// chooseWinner picks one candidate for a bare id; candidates is never empty.
func chooseWinner(candidates []candidate) candidate {
	best := candidates[0]
	for _, c := range candidates[1:] {
		if candidateLess(c, best) {
			best = c
		}
	}
	return best
}

// candidateLess: a bare key beats a prefixed one, then provider priority, then
// the smaller full key.
func candidateLess(a, b candidate) bool {
	if a.bare != b.bare {
		return a.bare
	}
	ai, bi := providerPriorityIndex(a.provider), providerPriorityIndex(b.provider)
	if ai != bi {
		return ai < bi
	}
	return a.fullKey < b.fullKey
}

// providerPriorityIndex returns provider's index in providerPriority, or
// len(providerPriority) if somehow absent (defensive only — every
// candidate's provider already passed the allowedProviders check, which
// is drawn from the exact same set).
func providerPriorityIndex(provider string) int {
	for i, p := range providerPriority {
		if p == provider {
			return i
		}
	}
	return len(providerPriority)
}

// contentDigestLen is the number of hex characters kept of the digest.
const contentDigestLen = 12

// contentDigest is a short SHA-256 of data.
func contentDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:contentDigestLen]
}

// sourceMeta is the generated file's header. The digest, not a date, keeps the
// file unchanged when the data is.
type sourceMeta struct {
	sourceDigest  string
	totalUpstream int
	kept          int
}

// renderGoSource formats the generated file: a header and one gofmt'd map
// literal, no generics (Yaegi), sorted by key.
func renderGoSource(table map[string]builtinEntry, meta sourceMeta) (string, error) {
	keys := make([]string, 0, len(table))
	for k := range table {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	b.WriteString("package traefikllmgateway\n\n")
	fmt.Fprintf(&b, "// Code generated by tools/pricing-sync from LiteLLM's\n")
	fmt.Fprintf(&b, "// model_prices_and_context_window.json — DO NOT EDIT.\n")
	fmt.Fprintf(&b, "//\n")
	fmt.Fprintf(&b, "// Source: %s\n", litellmSourceURL)
	fmt.Fprintf(&b, "// Source digest: sha256:%s\n", meta.sourceDigest)
	fmt.Fprintf(&b, "// %d entries kept (pruned from %d upstream entries — see\n", meta.kept, meta.totalUpstream)
	fmt.Fprintf(&b, "// tools/pricing-sync/main.go's own doc comment for the exact pruning\n")
	fmt.Fprintf(&b, "// rule and bare-id collision resolution).\n")
	fmt.Fprintf(&b, "//\n")
	fmt.Fprintf(&b, "// Regenerate with: make pricing-sync\n")
	b.WriteString("var builtinModelMetaTable = map[string]builtinModelMeta{\n")
	for _, k := range keys {
		e := table[k]
		fmt.Fprintf(&b, "\t%q: {ContextTokens: %d, InputCostPerMTokMicroUSD: %d, OutputCostPerMTokMicroUSD: %d",
			k, e.ContextTokens, e.InputCostPerMTokMicroUSD, e.OutputCostPerMTokMicroUSD)
		if e.CachedInputCostPerMTokMicroUSD > 0 {
			fmt.Fprintf(&b, ", CachedInputCostPerMTokMicroUSD: %d", e.CachedInputCostPerMTokMicroUSD)
		}
		if e.CacheWriteCostPerMTokMicroUSD > 0 {
			fmt.Fprintf(&b, ", CacheWriteCostPerMTokMicroUSD: %d", e.CacheWriteCostPerMTokMicroUSD)
		}
		b.WriteString("},\n")
	}
	b.WriteString("}\n")

	formatted, err := format.Source([]byte(b.String()))
	if err != nil {
		return "", fmt.Errorf("gofmt generated source: %w", err)
	}
	return string(formatted), nil
}
