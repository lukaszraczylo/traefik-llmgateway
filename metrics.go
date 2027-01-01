package traefikllmgateway

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// MetricsConfig configures the Prometheus endpoint. nil or Enabled false means
// no route. It exposes per-user and per-group cost, so it requires the admin
// API key, except for sources in AllowedCIDRs.
//
// Security: AllowedCIDRs matches RemoteAddr. Behind a Service or proxy that
// rewrites the source address (SNAT), external callers can appear inside a
// private range: a block such as 10.0.0.0/8 can give them all cost data without
// a key. Use the narrowest block that holds only the scrapers, for example a
// pod CIDR 10.42.0.0/16, and confirm which address RemoteAddr shows.
type MetricsConfig struct {
	// StateMetrics emits the breaker-open, limit-store failure and router
	// outcome families. Unset means true.
	StateMetrics *bool `json:"stateMetrics,omitempty"`
	// Path overrides the served path. Empty (the default) serves at
	// metricsPathDefault ("/metrics").
	Path string `json:"path,omitempty"`
	// AllowedCIDRs lists source blocks that can scrape without an admin key.
	// Never a whole RFC1918 range (see the type comment). Empty means every
	// scrape needs the key.
	AllowedCIDRs []string `json:"allowedCIDRs,omitempty"`
	Enabled      bool     `json:"enabled,omitempty"`
	// ModelLabel adds per (provider, model) series. Default false: with about
	// 1,000 discovered models the series count explodes.
	ModelLabel bool `json:"modelLabel,omitempty"`
}

func stateMetricsEnabled(cfg *Config) bool {
	return cfg.Metrics == nil || cfg.Metrics.StateMetrics == nil || *cfg.Metrics.StateMetrics
}

// metricsPathDefault is the path when MetricsConfig.Path is empty.
const metricsPathDefault = "/metrics"

// metricsEnabled is the gate for the metrics route.
func metricsEnabled(cfg *Config) bool {
	return cfg.Metrics != nil && cfg.Metrics.Enabled
}

// metricsPath returns the metrics route path; it is meaningful only when
// metricsEnabled.
func metricsPath(cfg *Config) string {
	if cfg.Metrics != nil && cfg.Metrics.Path != "" {
		return cfg.Metrics.Path
	}
	return metricsPathDefault
}

// parseMetricsCIDRs parses AllowedCIDRs at construction. A bad entry is a
// constructor error, not a silently ignored one.
func parseMetricsCIDRs(mc *MetricsConfig) ([]*net.IPNet, error) {
	if mc == nil || len(mc.AllowedCIDRs) == 0 {
		return nil, nil
	}
	nets := make([]*net.IPNet, 0, len(mc.AllowedCIDRs))
	for _, raw := range mc.AllowedCIDRs {
		_, ipNet, err := net.ParseCIDR(raw)
		if err != nil {
			return nil, fmt.Errorf("llmgateway: metrics: invalid allowedCIDRs entry %q: %w", raw, err)
		}
		nets = append(nets, ipNet)
	}
	return nets, nil
}

// handleMetrics serves the Prometheus endpoint: an allowlisted source first,
// else an admin key, as in handleAdminAPI. The allowlist is checked first so
// that a keyless scraper never counts as an auth failure.
func (g *Gateway) handleMetrics(sw *statusTrackingWriter, r *http.Request) {
	if g.metricsSourceAllowed(r) {
		g.serveMetrics(r.Context(), sw)
		return
	}
	u, _, ok := g.auth.identifyKeyed(r)
	g.logAuthEvent(ok, authEventUserName(u), r, "")
	if !ok {
		writeOAIError(sw, http.StatusUnauthorized, "authentication_error", "invalid or missing API key")
		return
	}
	if !u.admin {
		writeOAIError(sw, http.StatusForbidden, "invalid_request_error", "admin access required")
		return
	}
	g.serveMetrics(r.Context(), sw)
}

// metricsSourceAllowed reports whether the source address is in AllowedCIDRs.
func (g *Gateway) metricsSourceAllowed(r *http.Request) bool {
	if len(g.metricsNets) == 0 {
		return false
	}
	ip := net.ParseIP(clientIP(r))
	if ip == nil {
		return false
	}
	for _, n := range g.metricsNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// serveMetrics writes the exposition document, uncached and with nosniff.
func (g *Gateway) serveMetrics(ctx context.Context, w http.ResponseWriter) {
	g.maybeSweepTargetHealth()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(g.renderMetrics()) // headers already committed; nothing useful to do on write failure
	writeReloadStatusMetric(ctx, w)
}

// Sized on purpose: Yaegi treats distinct empty struct types as one context key.
type reloadStatusCtxKey struct{ _ [11]byte }

// WithReloadStatus adds llmgateway_config_reload_failed to /metrics for requests under ctx.
func WithReloadStatus(ctx context.Context, failed *atomic.Bool) context.Context {
	return context.WithValue(ctx, reloadStatusCtxKey{}, failed)
}

// The status belongs to the process, not to a gateway: a rejected config never becomes one.
func writeReloadStatusMetric(ctx context.Context, w io.Writer) {
	failed, ok := ctx.Value(reloadStatusCtxKey{}).(*atomic.Bool)
	if !ok {
		return
	}
	var m metricWriter
	m.family("llmgateway_config_reload_failed", "gauge",
		"1 while the last reload of the config file failed and this replica serves an older config, else 0. Standalone binary only. Aggregate across replicas with max().")
	m.sampleInt("llmgateway_config_reload_failed", nil, gaugeBool(failed.Load()))
	_, _ = w.Write(m.buf.Bytes())
}

// escapeLabelValue escapes s for a label value: backslash, double quote and
// newline. The result must be injective (else duplicate series) and valid UTF-8
// (invalid UTF-8 fails the whole Prometheus scrape; a duplicate series does
// not). Thus each undecodable byte becomes \xHH: a single backslash in the
// output can only be this marker, because real backslashes are doubled. Valid
// runes, also a real U+FFFD (width 3, not 1), pass unchanged. The fast path
// avoids allocation for ordinary names.
func escapeLabelValue(s string) string {
	if !strings.ContainsAny(s, "\\\"\n") && utf8.ValidString(s) {
		return s
	}

	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			// Undecodable byte: \xHH, not U+FFFD and not a raw copy.
			b.WriteString(`\x`)
			b.WriteByte(hexDigit(s[i] >> 4))
			b.WriteByte(hexDigit(s[i] & 0x0f))
			i++
			continue
		}
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		default:
			// Every byte of a multi-byte rune is >= 0x80, so a verbatim copy
			// hides no special character.
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

// hexDigit returns the hex digit of the low nibble of n, without fmt.
func hexDigit(n byte) byte {
	const digits = "0123456789abcdef"
	return digits[n&0x0f]
}

// metricLabel is one label pair.
type metricLabel struct {
	name  string
	value string
}

// metricWriter builds one exposition document and escapes every label value.
type metricWriter struct {
	buf bytes.Buffer
}

// family writes the HELP and TYPE lines. Names are literals in this file, so
// they are not validated.
func (m *metricWriter) family(name, kind, help string) {
	m.buf.WriteString("# HELP ")
	m.buf.WriteString(name)
	m.buf.WriteByte(' ')
	m.buf.WriteString(help)
	m.buf.WriteByte('\n')
	m.buf.WriteString("# TYPE ")
	m.buf.WriteString(name)
	m.buf.WriteByte(' ')
	m.buf.WriteString(kind)
	m.buf.WriteByte('\n')
}

// sample writes one series line.
func (m *metricWriter) sample(name string, labels []metricLabel, value string) {
	m.buf.WriteString(name)
	if len(labels) > 0 {
		m.buf.WriteByte('{')
		for i, l := range labels {
			if i > 0 {
				m.buf.WriteByte(',')
			}
			m.buf.WriteString(l.name)
			m.buf.WriteString(`="`)
			m.buf.WriteString(escapeLabelValue(l.value))
			m.buf.WriteByte('"')
		}
		m.buf.WriteByte('}')
	}
	m.buf.WriteByte(' ')
	m.buf.WriteString(value)
	m.buf.WriteByte('\n')
}

// sampleInt writes one integer series.
func (m *metricWriter) sampleInt(name string, labels []metricLabel, v int64) {
	m.sample(name, labels, strconv.FormatInt(v, 10))
}

// sampleFloat writes one float series.
func (m *metricWriter) sampleFloat(name string, labels []metricLabel, v float64) {
	m.sample(name, labels, strconv.FormatFloat(v, 'g', -1, 64))
}

// histogram writes the _bucket (cumulative, ascending le, ending at +Inf), _sum
// and _count lines. A parser rejects the whole scrape if they are malformed.
// buckets is dense (one count per latencyBucketBounds index) and overflow is
// the count past the last bound. _count is the +Inf total, so they cannot
// disagree. labels is never appended to in place.
func (m *metricWriter) histogram(name string, labels []metricLabel, buckets []int64, overflow int64, sum float64) {
	cumulative := int64(0)
	for i, bound := range latencyBucketBounds {
		cumulative += buckets[i]
		bucketLabels := make([]metricLabel, len(labels)+1)
		copy(bucketLabels, labels)
		bucketLabels[len(labels)] = metricLabel{"le", strconv.FormatFloat(bound, 'g', -1, 64)}
		m.sampleInt(name+"_bucket", bucketLabels, cumulative)
	}
	cumulative += overflow
	infLabels := make([]metricLabel, len(labels)+1)
	copy(infLabels, labels)
	infLabels[len(labels)] = metricLabel{"le", "+Inf"}
	m.sampleInt(name+"_bucket", infLabels, cumulative)

	m.sampleFloat(name+"_sum", labels, sum)
	m.sampleInt(name+"_count", labels, cumulative)
}

// aggregationNoteStoreBacked goes on store-backed families. With Redis, every
// replica reports the same gateway-wide value (windowKey has no instance part),
// so aggregate with max(): sum() counts it once per replica. Without Redis the
// values are per process, so use sum().
const aggregationNoteStoreBacked = " AGGREGATION ACROSS REPLICAS: with Redis configured, this value is the gateway-wide total read from shared limit state and is IDENTICAL on every replica's own /metrics response — aggregate with max(), never sum(), or a multi-replica deployment overcounts by the replica count. Without Redis (the in-memory fallback), this SAME family becomes genuinely per-process instead, and sum() becomes the correct aggregation. Know which one you are running."

// aggregationNotePerProcess goes on in-process counters that never use Redis;
// sum() is right.
const aggregationNotePerProcess = " AGGREGATION ACROSS REPLICAS: this counter lives only in this process's memory, never in Redis, regardless of Config.Redis — aggregate with sum(), which is always correct for it, unlike the store-backed families above."

// Breaker state is shared through Redis only with redis.sharedState.
const aggregationNoteProviderHealthy = " AGGREGATION ACROSS REPLICAS: with redis.sharedState on, the discovery circuit breaker is shared via Redis, so every replica reports the same value and max() is correct. Without it, each replica runs its own breaker, so the value can differ per replica; use min() to surface \"at least one replica sees this provider as unhealthy\". sum() is meaningless for a 0/1 gauge."

// Shared breakers agree only with redis.sharedState.
const aggregationNoteBreakerOpen = " AGGREGATION ACROSS REPLICAS: use max() to surface \"at least one replica has this breaker open\". sum() is meaningless for a 0/1 gauge."

// gaugeBool renders a 0/1 gauge value.
func gaugeBool(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// Target health is per process, from each replica's own traffic and probes,
// never shared.
const aggregationNoteTargetHealthy = " AGGREGATION ACROSS REPLICAS: each replica tracks this target's health independently from its own passive traffic and, if enabled, its own active probes — never shared via Redis — so this can legitimately differ per replica. Read it per-instance where possible; if you must aggregate, use min() to surface \"at least one replica sees this target as unhealthy\" — sum() is meaningless for a 0/1 gauge."

// Each replica finds out its own connection health (limiter.storeLatched); it
// is never shared.
const aggregationNoteStoreHealth = " AGGREGATION ACROSS REPLICAS: each replica discovers its own connection health to the configured store independently — this cannot itself be read from the store being described — so it can legitimately differ per replica. Read it per-instance where possible; if you must aggregate, use min() to surface \"at least one replica currently sees the store as down\" — sum() is meaningless for a 0/1 gauge."

// renderMetrics builds the document from the same batched readers as the admin
// endpoints, so there is one counting path. The exception is the rejection
// counter (limiter.rejections).
func (g *Gateway) renderMetrics() []byte {
	var m metricWriter
	g.writeUsageMetrics(&m)
	if stateMetricsEnabled(g.cfg) {
		g.limiter.modelCosts.write(&m)
	}
	g.writeProviderMetrics(&m)
	g.writeTargetMetrics(&m)
	g.writeLatencyMetrics(&m)
	g.writeFirstOutputMetrics(&m)
	g.writeResponseMetrics(&m)
	g.writeProvenanceMetrics(&m)
	g.writeRouterMetrics(&m)
	g.writeRouterOutcomeMetrics(&m)
	g.writePromptCacheMetrics(&m)
	g.writeRejectionMetrics(&m)
	g.writeStoreHealthMetrics(&m)
	g.writeStoreFailureMetrics(&m)
	return m.buf.Bytes()
}

// writeUsageMetrics emits requests, tokens, cost and budget ratio for every
// user, group and the total, in one chunked read. A storeDown scope is skipped:
// a gap is honest, a zero is not.
func (g *Gateway) writeUsageMetrics(m *metricWriter) {
	userSummaries, groupSummaries := g.auth.snapshot()

	scopes := make([]limitScope, 0, len(userSummaries)+len(groupSummaries)+1)
	for _, us := range userSummaries {
		scopes = append(scopes, limitScope{kind: "user", id: us.name, limits: us.limits})
	}
	for _, gs := range groupSummaries {
		scopes = append(scopes, limitScope{kind: "group", id: gs.name, limits: gs.limits})
	}
	scopes = append(scopes, limitScope{kind: totalScopeKind, id: totalScopeID, limits: nil})

	usage := g.chunkedCurrentUsage(scopes)

	m.family("llmgateway_requests_total", "counter",
		"Total requests admitted for accounting today (UTC calendar day; resets at UTC midnight), by scope."+aggregationNoteStoreBacked)
	for _, su := range usage {
		if su.storeDown {
			continue
		}
		m.sampleInt("llmgateway_requests_total",
			[]metricLabel{{"scope_kind", su.kind}, {"scope_id", su.id}}, su.requestsPerDay)
	}

	m.family("llmgateway_tokens_total", "counter",
		"Total tokens accounted today (UTC calendar day; resets at UTC midnight), by scope and direction."+aggregationNoteStoreBacked)
	for _, su := range usage {
		if su.storeDown {
			continue
		}
		m.sampleInt("llmgateway_tokens_total",
			[]metricLabel{{"scope_kind", su.kind}, {"scope_id", su.id}, {"direction", "prompt"}}, su.tokensInPerDay)
		m.sampleInt("llmgateway_tokens_total",
			[]metricLabel{{"scope_kind", su.kind}, {"scope_id", su.id}, {"direction", "completion"}}, su.tokensOutPerDay)
	}

	m.family("llmgateway_cost_micro_usd_total", "counter",
		"Total cost accounted today (UTC calendar day; resets at UTC midnight), in micro-USD (1000000 = $1), by scope."+aggregationNoteStoreBacked)
	for _, su := range usage {
		if su.storeDown {
			continue
		}
		m.sampleInt("llmgateway_cost_micro_usd_total",
			[]metricLabel{{"scope_kind", su.kind}, {"scope_id", su.id}}, su.costPerDayMicros)
	}

	m.family("llmgateway_budget_consumed_ratio", "gauge",
		"Fraction of a configured limit already consumed in its own window; 1.0 means fully consumed, above 1.0 means the limit has been breached. Emitted only for a scope with that particular limit configured."+aggregationNoteStoreBacked)
	for i, su := range usage {
		if su.storeDown {
			continue
		}
		for _, br := range budgetRatios(su, scopes[i].limits) {
			m.sampleFloat("llmgateway_budget_consumed_ratio",
				[]metricLabel{{"scope_kind", su.kind}, {"scope_id", su.id}, {"budget", br.name}},
				float64(br.used)/float64(br.limit))
		}
	}
}

// budgetRatioSpec is one configured limit with its usage; name matches the name
// in a 429 message (requestLimitViolation).
type budgetRatioSpec struct {
	name  string
	used  int64
	limit int64
}

// budgetRatios returns one entry per set limit (<=0 is unlimited). Token limits
// count input plus output, as checkAndCount does. nil lc gives nil.
func budgetRatios(su scopeUsage, lc *LimitsConfig) []budgetRatioSpec {
	if lc == nil {
		return nil
	}
	var out []budgetRatioSpec
	add := func(name string, used, limit int64) {
		if limit <= 0 {
			return
		}
		out = append(out, budgetRatioSpec{name: name, used: used, limit: limit})
	}
	add("requests-per-minute", su.requestsPerMinute, lc.RequestsPerMinute)
	add("requests-per-day", su.requestsPerDay, lc.RequestsPerDay)
	add("tokens-per-day", su.tokensInPerDay+su.tokensOutPerDay, lc.TokensPerDay)
	add("tokens-per-month", su.tokensInPerMonth+su.tokensOutPerMonth, lc.TokensPerMonth)
	add("cost-per-day", su.costPerDayMicros, usdToMicros(lc.CostPerDayUSD))
	add("cost-per-month", su.costPerMonthMicros, usdToMicros(lc.CostPerMonthUSD))
	return out
}

// writeProviderMetrics emits attempts, failures and healthy per provider, and
// per model with Metrics.ModelLabel, from one providerUsage round trip.
func (g *Gateway) writeProviderMetrics(m *metricWriter) {
	snaps := g.registry.snapshot()

	includeModel := g.cfg.Metrics != nil && g.cfg.Metrics.ModelLabel

	scopes := make([]limitScope, 0, len(snaps))
	for _, s := range snaps {
		scopes = append(scopes, limitScope{kind: kindProvider, id: s.name})
	}
	if includeModel {
		for _, s := range snaps {
			for _, model := range s.models {
				scopes = append(scopes, limitScope{kind: kindProviderModel, id: providerModelScopeID(s.name, model)})
			}
		}
	}
	counters := g.limiter.providerUsage(scopes)
	providerCounts := counters[:len(snaps)]

	// Skip a storeDown counter: a zero would look like a counter reset. Write
	// each family in one complete pass: the format requires its lines to be
	// contiguous.
	m.family("llmgateway_provider_attempts_total", "counter",
		"Total upstream attempts today (UTC calendar day; resets at UTC midnight), by provider."+aggregationNoteStoreBacked)
	for i, s := range snaps {
		if providerCounts[i].storeDown {
			continue
		}
		m.sampleInt("llmgateway_provider_attempts_total", []metricLabel{{"provider", s.name}}, providerCounts[i].attemptsDay)
	}

	m.family("llmgateway_provider_failures_total", "counter",
		"Total upstream attempts today classified as a provider fault (transport error, 429, or 5xx — the same classification recordProviderAttempt/isTransient apply), by provider."+aggregationNoteStoreBacked)
	for i, s := range snaps {
		if providerCounts[i].storeDown {
			continue
		}
		m.sampleInt("llmgateway_provider_failures_total", []metricLabel{{"provider", s.name}}, providerCounts[i].failuresDay)
	}

	m.family("llmgateway_provider_healthy", "gauge",
		"1 when the provider's discovery circuit breaker is not open (closed or half-open), 0 when open (discoveryHealthy, registry.go)."+aggregationNoteProviderHealthy)
	for _, s := range snaps {
		healthy := int64(1)
		if s.health == breakerOpen {
			healthy = 0
		}
		m.sampleInt("llmgateway_provider_healthy", []metricLabel{{"provider", s.name}}, healthy)
	}

	g.writeBreakerOpenMetrics(m, snaps)

	if !includeModel {
		return
	}
	modelCounts := counters[len(snaps):]

	// Again one contiguous pass per family.
	m.family("llmgateway_provider_model_attempts_total", "counter",
		"Total upstream attempts today (UTC calendar day; resets at UTC midnight), by provider and model. Opt-in via metrics.modelLabel — see MetricsConfig's own doc comment for the cardinality trade-off."+aggregationNoteStoreBacked)
	mi := 0
	for _, s := range snaps {
		for _, model := range s.models {
			mc := modelCounts[mi]
			mi++
			if mc.storeDown { // skip, as above
				continue
			}
			m.sampleInt("llmgateway_provider_model_attempts_total", []metricLabel{{"provider", s.name}, {"model", model}}, mc.attemptsDay)
		}
	}

	m.family("llmgateway_provider_model_failures_total", "counter",
		"Total upstream attempts today classified as a provider fault, by provider and model. Opt-in via metrics.modelLabel."+aggregationNoteStoreBacked)
	mi = 0
	for _, s := range snaps {
		for _, model := range s.models {
			mc := modelCounts[mi]
			mi++
			if mc.storeDown {
				continue
			}
			m.sampleInt("llmgateway_provider_model_failures_total", []metricLabel{{"provider", s.name}, {"model", model}}, mc.failuresDay)
		}
	}
}

// writeBreakerOpenMetrics emits the gauge for each breaker that can hold state:
// discovery for a discovery provider, request once tracked.
func (g *Gateway) writeBreakerOpenMetrics(m *metricWriter, snaps []providerSnapshot) {
	if !stateMetricsEnabled(g.cfg) {
		return
	}
	const name = "llmgateway_provider_breaker_open"
	headed := false
	sample := func(provider, source string, open bool) {
		if !headed {
			headed = true
			m.family(name, "gauge",
				"1 while a provider's circuit breaker is open, else 0. source=\"request\" is the failover breaker that authentication failures open for all models, source=\"discovery\" the model listing breaker."+aggregationNoteBreakerOpen)
		}
		m.sampleInt(name, []metricLabel{{"provider", provider}, {"source", source}}, gaugeBool(open))
	}
	for _, s := range snaps {
		if open, known := g.failoverHealth.breakerState(s.name); known {
			sample(s.name, "request", open)
		}
		if g.registry.states[s.name].discoveryEnabled {
			sample(s.name, "discovery", !g.registry.discoveryHealthy(s.name))
		}
	}
	g.writeModelBreakerMetrics(m)
}

// writeModelBreakerMetrics emits only open model breakers, so healthy models add no series.
func (g *Gateway) writeModelBreakerMetrics(m *metricWriter) {
	const name = "llmgateway_model_breaker_open"
	ids := g.failoverHealth.openModelBreakers()
	if len(ids) == 0 {
		return
	}
	m.family(name, "gauge",
		"1 while the failover breaker of one provider's model is open. A closed breaker has no sample."+aggregationNoteBreakerOpen)
	for _, id := range ids {
		provider, model, _ := strings.Cut(id, "/")
		m.sampleInt(name, []metricLabel{{"provider", provider}, {"model", model}}, 1)
	}
}

// writeTargetMetrics emits llmgateway_target_healthy for configured MCP servers
// and agents, so removed targets leave no series. A never observed target has
// no sample. Without targets, the family is absent.
func (g *Gateway) writeTargetMetrics(m *metricWriter) {
	if len(g.cfg.MCPServers) == 0 && len(g.cfg.Agents) == 0 {
		return
	}
	m.family("llmgateway_target_healthy", "gauge",
		"1 when an MCP server or A2A agent's health (last passive observation or active probe) is healthy, 0 when its consecutive-failure count has reached targetHealth.failureThreshold. No sample while never yet observed."+aggregationNoteTargetHealthy)

	for _, name := range sortedMCPServerNames(g.cfg.MCPServers) {
		writeTargetHealthySample(m, g.targetHealth.snapshot(targetKindMCP, name), targetScopeKind(targetKindMCP), name)
	}
	for _, name := range sortedAgentNames(g.cfg.Agents) {
		writeTargetHealthySample(m, g.targetHealth.snapshot(targetKindAgent, name), targetScopeKind(targetKindAgent), name)
	}
}

// writeTargetHealthySample writes nothing for an unknown state. kindLabel is
// "mcp" or "agent", not the internal kind "a2a".
func writeTargetHealthySample(m *metricWriter, snap targetHealthSnapshot, kindLabel, name string) {
	if snap.state == targetHealthUnknown {
		return
	}
	healthy := int64(1)
	if snap.state == targetHealthUnhealthy {
		healthy = 0
	}
	m.sampleInt("llmgateway_target_healthy", []metricLabel{{"kind", kindLabel}, {"target", name}}, healthy)
}

// Upstream latency is measured only; no control logic reads it.

// latencyBucketBounds are the bounds in seconds of the TTFB and duration
// histograms, one shared set so that both read on one axis. 300 is
// defaultRequestTimeout; 600 covers a longer override.
var latencyBucketBounds = []float64{0.1, 0.25, 0.5, 1, 2, 5, 10, 15, 30, 60, 120, 300, 600}

// Latency is in process only, never in Redis, so sum() across replicas is
// right.
const aggregationNoteLatency = " AGGREGATION ACROSS REPLICAS: this histogram lives only in this process's memory, never in Redis, regardless of Config.Redis — each replica reports only the upstream traffic it personally handled, so aggregate with sum() (histogram_quantile over a sum()-aggregated set, for a real percentile), which is always correct for it, unlike the store-backed families above that flip between sum() and max() depending on whether Redis is configured."

// latencySample is what a watchdogBody gives its recorder once, at Close. ttfb
// is valid only with hasTTFB; do not invent a zero. streaming comes from the
// response Content-Type.
type latencySample struct {
	duration time.Duration
	ttfb     time.Duration
	// firstOutput is set by the route, not by the watchdog body.
	firstOutput    time.Duration
	tokens         int64
	hasTTFB        bool
	streaming      bool
	hasFirstOutput bool
}

// latencyKey labels one histogram pair. model is empty unless
// Metrics.ModelLabel is on and the model is known (native passthrough never
// knows it).
type latencyKey struct {
	provider  string
	model     string
	streaming bool
}

// latencyHistogram holds dense TTFB and duration buckets; they become
// cumulative only at render time. overflow counts values past the last bound.
type latencyHistogram struct {
	ttfbBuckets      []int64
	durationBuckets  []int64
	ttfbSum          float64
	durationSum      float64
	ttfbCount        int64
	ttfbOverflow     int64
	durationCount    int64
	durationOverflow int64
}

// newLatencyHistogram allocates the dense buckets, once per key.
func newLatencyHistogram() *latencyHistogram {
	return &latencyHistogram{
		ttfbBuckets:     make([]int64, len(latencyBucketBounds)),
		durationBuckets: make([]int64, len(latencyBucketBounds)),
	}
}

// observeLatencyBucket adds one observation to its bucket, or to overflow, and
// to sum and count.
func observeLatencyBucket(buckets []int64, overflow *int64, sum *float64, count *int64, d time.Duration) {
	*sum += d.Seconds()
	*count++
	idx, isOverflow := latencyBucketIndex(d)
	if isOverflow {
		*overflow++
		return
	}
	buckets[idx]++
}

// latencyBucketIndex returns the first bound that d is <= (Prometheus "le"), or
// overflow. limits.go uses it for the stats latency counters, so both must
// agree.
func latencyBucketIndex(d time.Duration) (idx int, overflow bool) {
	v := d.Seconds()
	for i, bound := range latencyBucketBounds {
		if v <= bound {
			return i, false
		}
	}
	return len(latencyBucketBounds), true
}

// latencyStore is the per-replica latency accumulator. Methods accept a nil
// receiver, for tests that build a bare &Gateway{}.
type latencyStore struct {
	// Fields before mu for fieldalignment.
	data map[latencyKey]*latencyHistogram
	mu   sync.Mutex
}

// newLatencyStore returns an empty store.
func newLatencyStore() *latencyStore {
	return &latencyStore{data: make(map[latencyKey]*latencyHistogram)}
}

// record adds one sample under key. It runs per request, never per stream
// chunk.
func (s *latencyStore) record(key latencyKey, sample latencySample) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.data[key]
	if h == nil {
		h = newLatencyHistogram()
		s.data[key] = h
	}
	if sample.hasTTFB {
		observeLatencyBucket(h.ttfbBuckets, &h.ttfbOverflow, &h.ttfbSum, &h.ttfbCount, sample.ttfb)
	}
	observeLatencyBucket(h.durationBuckets, &h.durationOverflow, &h.durationSum, &h.durationCount, sample.duration)
}

// latencySnapshot is a copy of one key's histograms, safe without the lock.
type latencySnapshot struct {
	key              latencyKey
	ttfbBuckets      []int64
	durationBuckets  []int64
	ttfbSum          float64
	durationSum      float64
	ttfbCount        int64
	ttfbOverflow     int64
	durationCount    int64
	durationOverflow int64
}

// snapshot copies every histogram under the lock.
func (s *latencyStore) snapshot() []latencySnapshot {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]latencySnapshot, 0, len(s.data))
	for k, h := range s.data {
		out = append(out, latencySnapshot{
			key:              k,
			ttfbBuckets:      append([]int64(nil), h.ttfbBuckets...),
			durationBuckets:  append([]int64(nil), h.durationBuckets...),
			ttfbSum:          h.ttfbSum,
			durationSum:      h.durationSum,
			ttfbCount:        h.ttfbCount,
			ttfbOverflow:     h.ttfbOverflow,
			durationCount:    h.durationCount,
			durationOverflow: h.durationOverflow,
		})
	}
	return out
}

// recordLatency records under (provider, streaming), and also under the model
// key with Metrics.ModelLabel. It is the only write path into g.latency and is
// wired only when metrics are enabled.
func (g *Gateway) recordLatency(provider, model string, sample latencySample) {
	g.latency.record(latencyKey{provider: provider, streaming: sample.streaming}, sample)
	if model != "" && g.cfg.Metrics != nil && g.cfg.Metrics.ModelLabel {
		g.latency.record(latencyKey{provider: provider, streaming: sample.streaming, model: model}, sample)
	}
}

// recordFirstOutput keeps the first-output histogram in memory only, so it costs Redis nothing.
func (g *Gateway) recordFirstOutput(provider, model string, after time.Duration) {
	sample := latencySample{ttfb: after, hasTTFB: true, streaming: true}
	g.firstOutput.record(latencyKey{provider: provider, streaming: true}, sample)
	if model != "" && g.cfg.Metrics != nil && g.cfg.Metrics.ModelLabel {
		g.firstOutput.record(latencyKey{provider: provider, streaming: true, model: model}, sample)
	}
}

func (g *Gateway) writeFirstOutputMetrics(m *metricWriter) {
	snaps := g.firstOutput.snapshot()
	sort.Slice(snaps, func(i, j int) bool {
		a, b := snaps[i].key, snaps[j].key
		if a.provider != b.provider {
			return a.provider < b.provider
		}
		return a.model < b.model
	})
	writeFirstOutputFamily(m, "llmgateway_upstream_first_output_seconds", snaps, false)
	writeFirstOutputFamily(m, "llmgateway_upstream_model_first_output_seconds", snaps, true)
}

func writeFirstOutputFamily(m *metricWriter, name string, snaps []latencySnapshot, models bool) {
	declared := false
	for _, s := range snaps {
		if (s.key.model != "") == models {
			if !declared {
				m.family(name, "histogram", "Time from the upstream request to the first stream event with text, reasoning, a refusal or a tool call, in seconds."+aggregationNoteLatency)
				declared = true
			}
			labels := []metricLabel{{"provider", s.key.provider}, {"stream", "true"}}
			if models {
				labels = append(labels, metricLabel{"model", s.key.model})
			}
			m.histogram(name, labels, s.ttfbBuckets, s.ttfbOverflow, s.ttfbSum)
		}
	}
}

// writeLatencyMetrics emits TTFB and duration histograms, plus separate
// llmgateway_upstream_model_* names with ModelLabel. Separate names prevent
// double counting, because every sample is in both key sets. Each family is
// contiguous. A family without observations is absent. The sort only makes
// output stable.
func (g *Gateway) writeLatencyMetrics(m *metricWriter) {
	snaps := g.latency.snapshot()
	note := aggregationNoteLatency
	if g.fleetLatencyEnabled() {
		fleet, ok := g.fleetLatencySnapshots()
		if !ok {
			return
		}
		snaps = fleet
		note = aggregationNoteStoreBacked
	}
	if len(snaps) == 0 {
		return
	}
	sort.Slice(snaps, func(i, j int) bool {
		a, b := snaps[i].key, snaps[j].key
		if a.provider != b.provider {
			return a.provider < b.provider
		}
		if a.streaming != b.streaming {
			return !a.streaming // false sorts first
		}
		return a.model < b.model
	})

	// Keys without a model and with one go under different metric names (see
	// above).
	var base, withModel []latencySnapshot
	for _, s := range snaps {
		if s.key.model == "" {
			base = append(base, s)
		} else {
			withModel = append(withModel, s)
		}
	}

	writeUpstreamLatencyFamily(m, "llmgateway_upstream_ttfb_seconds",
		"Time to first successful byte read from an upstream response body, in seconds, measured from just before the request was sent (watchdogBody, timeout.go). Meaningful as a distinct \"how fast did the provider start responding\" signal only for stream=\"true\": a non-streaming provider buffers its whole completion before sending anything, so its own TTFB is approximately equal to its own llmgateway_upstream_duration_seconds and carries the same output-length contamination duration does — always split by the stream label before comparing across requests of different lengths, never averaged across it."+note,
		"llmgateway_upstream_duration_seconds",
		"Total upstream response body duration, in seconds, from just before the request was sent to the last successful read or Close (watchdogBody, timeout.go) — covers the whole body, not just headers. Roughly TTFB + output_tokens/tokens_per_sec: a long generation legitimately takes longer than a short one on an equally healthy provider, so a raw average across requests of very different output length is not by itself a \"provider degraded\" signal — llmgateway_tokens_total's completion direction (this file) gives the token side of that ratio for the non-streaming population, where duration approximates total generation time."+note,
		base, false)

	if len(withModel) == 0 {
		return
	}
	writeUpstreamLatencyFamily(m, "llmgateway_upstream_model_ttfb_seconds",
		"Time to first successful byte read from an upstream response body, in seconds, by provider, stream, and model. Opt-in via metrics.modelLabel — see MetricsConfig's own doc comment for the cardinality trade-off. A separate metric name from llmgateway_upstream_ttfb_seconds (M4 fix), not the same series with an extra label, so summing one family never double-counts the other's requests."+note,
		"llmgateway_upstream_model_duration_seconds",
		"Total upstream response body duration, in seconds, by provider, stream, and model. Opt-in via metrics.modelLabel. A separate metric name from llmgateway_upstream_duration_seconds (M4 fix), not the same series with an extra label, so summing one family never double-counts the other's requests."+note,
		withModel, true)
}

// writeUpstreamLatencyFamily writes the TTFB family and then the duration
// family, each contiguous. includeModel adds the model label.
func writeUpstreamLatencyFamily(m *metricWriter, ttfbName, ttfbHelp, durationName, durationHelp string, snaps []latencySnapshot, includeModel bool) {
	labelsFor := func(s latencySnapshot) []metricLabel {
		labels := []metricLabel{{"provider", s.key.provider}, {"stream", strconv.FormatBool(s.key.streaming)}}
		if includeModel {
			labels = append(labels, metricLabel{"model", s.key.model})
		}
		return labels
	}

	m.family(ttfbName, "histogram", ttfbHelp)
	for _, s := range snaps {
		if s.ttfbCount > 0 {
			m.histogram(ttfbName, labelsFor(s), s.ttfbBuckets, s.ttfbOverflow, s.ttfbSum)
		}
	}

	m.family(durationName, "histogram", durationHelp)
	for _, s := range snaps {
		if s.durationCount > 0 {
			m.histogram(durationName, labelsFor(s), s.durationBuckets, s.durationOverflow, s.durationSum)
		}
	}
}

// Usage provenance: REPORTED is real provider usage. ESTIMATED is a
// non-streaming response without usage: prompt billed as ceil(len(body)/4),
// completion as zero. UNBILLED is a stream without usage: counted, but no
// tokens billed, so a provider that ignores stream_options.include_usage serves
// free against every budget. Keep the two apart. These values never feed back
// into billing.

const (
	provenanceReported  = "reported"
	provenanceEstimated = "estimated"
	provenanceUnbilled  = "unbilled"
)

// provenanceKey is bounded by configured providers times 3, so it needs no cap.
type provenanceKey struct {
	provider   string
	provenance string
}

// provenanceCounts holds the requests and the accounted tokens of one key.
type provenanceCounts struct {
	requests int64
	tokens   int64
}

// provenanceStore is the per-replica accumulator. A nil receiver is safe, as
// for latencyStore.
type provenanceStore struct {
	data map[provenanceKey]*provenanceCounts
	mu   sync.Mutex
}

// newProvenanceStore returns an empty store.
func newProvenanceStore() *provenanceStore {
	return &provenanceStore{data: make(map[provenanceKey]*provenanceCounts)}
}

// record adds one request and its tokens.
func (s *provenanceStore) record(provider, provenance string, tokens int64) {
	if s == nil {
		return
	}
	key := provenanceKey{provider: provider, provenance: provenance}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.data[key]
	if c == nil {
		c = &provenanceCounts{}
		s.data[key] = c
	}
	c.requests++
	c.tokens += tokens
}

// provenanceSnapshot is a copy of one key's counts.
type provenanceSnapshot struct {
	key      provenanceKey
	requests int64
	tokens   int64
}

// snapshot copies the counts under the lock.
func (s *provenanceStore) snapshot() []provenanceSnapshot {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]provenanceSnapshot, 0, len(s.data))
	for k, c := range s.data {
		out = append(out, provenanceSnapshot{key: k, requests: c.requests, tokens: c.tokens})
	}
	return out
}

// recordUsageProvenance is called for a completed candidate response (callErr
// == nil), only with metrics enabled.
func (g *Gateway) recordUsageProvenance(provider, provenance string, tokens int64) {
	g.provenance.record(provider, provenance, tokens)
}

// writeProvenanceMetrics emits the request and token provenance counters;
// absent until the first observation.
func (g *Gateway) writeProvenanceMetrics(m *metricWriter) {
	snaps := g.provenance.snapshot()
	note := aggregationNotePerProcess
	if g.fleetStore() {
		fleet, ok := g.fleetProvenance()
		if !ok {
			return
		}
		snaps = fleet
		note = aggregationNoteStoreBacked
	}
	if len(snaps) == 0 {
		return
	}
	sort.Slice(snaps, func(i, j int) bool {
		a, b := snaps[i].key, snaps[j].key
		if a.provider != b.provider {
			return a.provider < b.provider
		}
		return a.provenance < b.provenance
	})

	// One contiguous pass per family.
	m.family("llmgateway_usage_provenance_requests_total", "counter",
		"Total accounted candidate outcomes (a successful upstream response, callErr == nil, that reached usage accounting in runUnified, routes_unified.go), by provider and provenance. provenance is \"reported\" (the provider returned real usage), \"estimated\" (a non-streaming response carried none, so prompt was substituted with ceil(len(body)/4) and completion billed as zero — usage.estimated, limits.go), or \"unbilled\" (a streaming response carried none, so the request is counted but zero tokens are billed). This family only reports how an already-billed number was arrived at; it never changes what gets billed."+note)
	for _, s := range snaps {
		m.sampleInt("llmgateway_usage_provenance_requests_total",
			[]metricLabel{{"provider", s.key.provider}, {"provenance", s.key.provenance}}, s.requests)
	}

	m.family("llmgateway_usage_provenance_tokens_total", "counter",
		"Total tokens billed under each provenance (the SAME result.total() runUnified already passed to accounting, routes_unified.go — never a second, independent count), by provider and provenance. sum(...{provenance=\"reported\"}) / sum(...) across every provenance is the fraction of billed tokens that came from real provider-reported usage."+note)
	for _, s := range snaps {
		m.sampleInt("llmgateway_usage_provenance_tokens_total",
			[]metricLabel{{"provider", s.key.provider}, {"provenance", s.key.provenance}}, s.tokens)
	}
}

// writeRejectionMetrics emits the rejection counter from limiter.rejections:
// the req counters count every attempt, so rejections cannot be derived from
// them. With a fleet store, it writes the fleet counts.
func (g *Gateway) writeRejectionMetrics(m *metricWriter) {
	if g.fleetStore() {
		g.writeFleetRejectionMetrics(m)
		return
	}
	snaps := g.limiter.rejectionSnapshot()
	sort.Slice(snaps, func(i, j int) bool {
		if snaps[i].kind != snaps[j].kind {
			return snaps[i].kind < snaps[j].kind
		}
		return snaps[i].id < snaps[j].id
	})

	m.family("llmgateway_rate_limit_rejections_total", "counter",
		fmt.Sprintf(
			"Total requests refused by a rate or budget limit since process start, by scope. Unlike the request/token/cost counters above, this is a process-lifetime counter, not UTC-day-windowed, but it does NOT reset only on restart: a scope's own count resets to 0 when that user is removed via a hot-reloaded users file, and every tracked scope resets together, in one bulk cliff (not a graceful per-scope decay), the instant more than %d distinct scopes have ever been seen — a value that drops is one of these events, not a scrape anomaly.",
			rejectionCounterMapCap,
		)+aggregationNotePerProcess)
	for _, s := range snaps {
		m.sampleInt("llmgateway_rate_limit_rejections_total",
			[]metricLabel{{"scope_kind", s.kind}, {"scope_id", s.id}}, s.count)
	}
}

// writeStoreHealthMetrics emits llmgateway_limit_store_up. During an outage the
// store-backed series are just absent; this gauge says why, without traffic.
// Absent when no store is configured.
func (g *Gateway) writeStoreHealthMetrics(m *metricWriter) {
	configured, _, _ := g.limiter.redisStatus()
	if !configured {
		return
	}
	up := int64(1)
	if g.limiter.configuredStoreDown() {
		up = 0
	}
	m.family("llmgateway_limit_store_up", "gauge",
		"1 when this replica's own connection to the configured limit store (Redis) is currently healthy, 0 when it is latched down after a recent failure (limiter.storeLatched, limits.go). A store-backed family (llmgateway_requests_total and the rest) going silent for one or more scrapes in a row, with this gauge at 0, is the store outage those families' own storeDown skip is deliberately quiet about."+aggregationNoteStoreHealth)
	m.sampleInt("llmgateway_limit_store_up", nil, up)
}

// writeStoreFailureMetrics emits the store failure counters when a store is
// configured.
func (g *Gateway) writeStoreFailureMetrics(m *metricWriter) {
	if configured, _, _ := g.limiter.redisStatus(); !configured || !stateMetricsEnabled(g.cfg) {
		return
	}
	c := g.limiter.storeFailureCounts()
	m.family("llmgateway_limit_fail_open_total", "counter",
		"Requests admitted on this replica's own in-process counters because the limit store failed (redis.failOpen)."+aggregationNotePerProcess)
	m.sampleInt("llmgateway_limit_fail_open_total", nil, c.failOpen)
	m.family("llmgateway_limit_store_errors_total", "counter",
		"Failed limit store operations, by op. Calls skipped while the failure latch is open are not counted."+aggregationNotePerProcess)
	m.sampleInt("llmgateway_limit_store_errors_total", []metricLabel{{"op", storeOpGet}}, c.get)
	m.sampleInt("llmgateway_limit_store_errors_total", []metricLabel{{"op", storeOpIncr}}, c.incr)
	m.sampleInt("llmgateway_limit_store_errors_total", []metricLabel{{"op", storeOpIncrGet}}, c.incrGet)
}

// writeRouterOutcomeMetrics emits the router outcome counter; absent until the
// first observation.
func (g *Gateway) writeRouterOutcomeMetrics(m *metricWriter) {
	if !stateMetricsEnabled(g.cfg) {
		return
	}
	note := aggregationNotePerProcess
	_, outcomes := g.routerStats.extraSnapshot()
	if g.routerSharedEnabled() {
		c, ok := g.readRouterShared(g.limiter.now())
		if !ok {
			return
		}
		outcomes, note = c.outcomes, aggregationNoteStoreBacked
	}
	if len(outcomes) == 0 {
		return
	}
	keys := make([]routerOutcomeKey, 0, len(outcomes))
	for k := range outcomes {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(a, b int) bool {
		x, y := keys[a], keys[b]
		if x.router != y.router {
			return x.router < y.router
		}
		if x.tier != y.tier {
			return x.tier < y.tier
		}
		if x.reason != y.reason {
			return x.reason < y.reason
		}
		return x.outcome < y.outcome
	})
	m.family("llmgateway_router_outcomes_total", "counter",
		"Finished smart router requests by router, first attempted tier, routing reason and outcome (ok, error, escalated, bad, slow)."+note)
	for _, k := range keys {
		m.sampleInt("llmgateway_router_outcomes_total",
			[]metricLabel{{"router", k.router}, {"tier", k.tier}, {"reason", k.reason}, {"outcome", k.outcome}}, outcomes[k])
	}
}

// pruneRejectionsAfterReload drops rejection counts of users that a users-file
// reload removed, so their series stop. ServeHTTP calls it only after a real
// reload (maybeReload).
func (g *Gateway) pruneRejectionsAfterReload() {
	userSummaries, _ := g.auth.snapshot()
	keep := make(map[string]bool, len(userSummaries))
	for _, us := range userSummaries {
		keep[us.name] = true
	}
	g.limiter.pruneRejections(keep)
}
