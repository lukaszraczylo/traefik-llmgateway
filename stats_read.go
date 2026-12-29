package traefikllmgateway

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Routes of GET /admin/api/usage/series, /usage/totals and /performance.
const (
	adminUsageSeriesPath = "/admin/api/usage/series"
	adminUsageTotalsPath = "/admin/api/usage/totals"
	adminPerformancePath = "/admin/api/performance"
)

// adminMaxKeysPerRequest caps the store keys one stats request reads; more is a
// 400, so no request builds an unbounded pipeline on the shared store.
const adminMaxKeysPerRequest = 64000

// adminSeriesMaxScopes bounds the repeated "scope" parameter.
const adminSeriesMaxScopes = 100

// parseStatsOffset parses "offset": empty is 0, else 0..historyMaxSpan-span, so
// a request never reaches past what the key TTL keeps.
func parseStatsOffset(raw, window string, span int) (offset int, ok bool) {
	if raw == "" {
		return 0, true
	}
	max := historyMaxSpan(window) - span
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > max {
		return 0, false
	}
	return n, true
}

// readSpanTotals sums each metric over span buckets ending offset steps back,
// per id, through spanTotalsMulti, which chunks the reads. ok is false on a
// read failure or a store outage.
func (g *Gateway) readSpanTotals(kind string, ids, metrics []string, window string, now time.Time, span, offset int) (map[string]map[string]int64, bool) {
	out := make(map[string]map[string]int64, len(ids))
	if len(ids) == 0 || len(metrics) == 0 {
		return out, true
	}
	totalsByMetric, ok := g.limiter.spanTotalsMulti(kind, ids, metrics, window, now, span, offset)
	if !ok {
		return nil, false
	}
	for i, id := range ids {
		m := make(map[string]int64, len(metrics))
		for mi, metric := range metrics {
			m[metric] = totalsByMetric[mi][i]
		}
		out[id] = m
	}
	return out, true
}

// ---------------------------------------------------------------------
// GET /admin/api/usage/series
// ---------------------------------------------------------------------

// adminSeriesView is one requested scope's bucketed series in GET
// /admin/api/usage/series.
type adminSeriesView struct {
	Scope  string  `json:"scope"`
	Points []int64 `json:"points"`
}

// adminSeriesResponse is the full body of GET /admin/api/usage/series.
type adminSeriesResponse struct {
	Metric  string            `json:"metric"`
	Window  string            `json:"window"`
	Buckets []string          `json:"buckets"` // oldest first
	Series  []adminSeriesView `json:"series"`
	Unknown []string          `json:"unknown"` // never nil
	Span    int               `json:"span"`
	Offset  int               `json:"offset"`
}

// parseSeriesScope parses "total", "user:{id}", "group:{id}",
// "model:{canonical}", "provider:{name}" or "provmodel:{canonical}".
func parseSeriesScope(raw string) (kind, id string, ok bool) {
	if raw == totalScopeKind {
		return totalScopeKind, totalScopeID, true
	}
	prefix, rest, found := strings.Cut(raw, ":")
	if !found || rest == "" {
		return "", "", false
	}
	switch prefix {
	case "user", "group":
		return prefix, rest, true
	case "model":
		return kindModel, rest, true
	case "provider":
		return kindProvider, rest, true
	case "provmodel":
		return kindProviderModel, rest, true
	default:
		return "", "", false
	}
}

// seriesScopeExists is scopeExists plus provider and provider-model scopes.
func (g *Gateway) seriesScopeExists(kind, id string) bool {
	switch kind {
	case kindProvider:
		for _, s := range g.registry.snapshot() {
			if s.name == id {
				return true
			}
		}
		return false
	case kindProviderModel:
		return g.scopeExists(kindModel, id)
	default:
		return g.scopeExists(kind, id)
	}
}

// seriesValidMetric reports whether metric can be read for scopeKind at window.
func seriesValidMetric(scopeKind, metric, window string) bool {
	hourOrDay := window == windowHour || window == windowDay
	switch scopeKind {
	case "user", "group", totalScopeKind:
		switch metric {
		case metricReq, metricTokIn, metricTokOut, metricCost:
			return true
		case metricRej:
			return hourOrDay
		}
		if scopeKind == totalScopeKind {
			switch metric {
			case metricChit, metricCmiss, metricCsave, metricR402:
				return hourOrDay
			}
		}
		return false
	case kindModel:
		switch metric {
		case metricReq, metricTokIn, metricTokOut, metricCost:
			return true
		case metricChit, metricCsave, metricR402:
			return window == windowDay
		}
		return false
	case kindProvider:
		switch metric {
		case metricProvAttempt, metricProvFail, metricProvTimeout, metricFover:
			return hourOrDay
		}
		return false
	case kindProviderModel:
		switch metric {
		case metricProvAttempt, metricProvFail:
			return hourOrDay
		}
		return false
	default:
		return false
	}
}

// serveAdminUsageSeries writes bucketed history for one metric over several
// scopes. Everything is validated before the store is read; unknown scope ids
// are listed in Unknown, not an error.
func (g *Gateway) serveAdminUsageSeries(sw *statusTrackingWriter, r *http.Request) {
	q := r.URL.Query()

	rawScopes := q["scope"]
	if len(rawScopes) == 0 {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "at least one scope is required")
		return
	}
	if len(rawScopes) > adminSeriesMaxScopes {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "too many scopes")
		return
	}

	window := q.Get("window")
	if !validHistoryWindow(window) {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "unknown window")
		return
	}
	metric := q.Get("metric")
	if !validHistoryMetric(metric) && !isKnownStatsMetric(metric) {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "unknown metric")
		return
	}
	span, ok := parseHistorySpan(q.Get("span"), window)
	if !ok {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid span")
		return
	}
	offset, ok := parseStatsOffset(q.Get("offset"), window, span)
	if !ok {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid offset")
		return
	}

	type parsedScope struct {
		raw, kind, id string
	}
	parsed := make([]parsedScope, 0, len(rawScopes))
	unknown := []string{}
	for _, raw := range rawScopes {
		kind, id, ok := parseSeriesScope(raw)
		if !ok {
			unknown = append(unknown, raw)
			continue
		}
		if !seriesValidMetric(kind, metric, window) {
			writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "unknown metric for scope kind")
			return
		}
		if kind != totalScopeKind && !g.seriesScopeExists(kind, id) {
			unknown = append(unknown, raw)
			continue
		}
		parsed = append(parsed, parsedScope{raw: raw, kind: kind, id: id})
	}

	if len(parsed)*span > adminMaxKeysPerRequest {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "range too large; narrow span or filter")
		return
	}

	now := g.limiter.now()
	var buckets []string
	series := make([]adminSeriesView, 0, len(parsed))
	allKeys := make([]string, 0, len(parsed)*span)
	for _, p := range parsed {
		keys, bkts := historyBucketKeysAt(p.kind, p.id, metric, window, now, span, offset)
		if buckets == nil {
			buckets = bkts
		}
		allKeys = append(allKeys, keys...)
	}

	// Chunked reads, so many scopes and a long span do not build one large
	// pipeline.
	vals, storeOK := g.limiter.chunkedGetMulti(allKeys, usageModelsChunkKeys)
	if !storeOK || len(vals) != len(allKeys) {
		writeOAIError(sw, http.StatusServiceUnavailable, "server_error", "usage store unavailable")
		return
	}
	for i, p := range parsed {
		points := append([]int64(nil), vals[i*span:i*span+span]...)
		series = append(series, adminSeriesView{Scope: p.raw, Points: points})
	}
	if buckets == nil {
		buckets = []string{}
	}

	setAdminJSONHeaders(sw)
	_ = json.NewEncoder(sw).Encode(adminSeriesResponse{
		Metric: metric, Window: window, Span: span, Offset: offset,
		Buckets: buckets, Series: series, Unknown: unknown,
	})
}

// isKnownStatsMetric covers the newer counter families, which
// validHistoryMetric does not know.
func isKnownStatsMetric(metric string) bool {
	switch metric {
	case metricRej, metricProvAttempt, metricProvFail, metricProvTimeout, metricFover,
		metricR402, metricChit, metricCmiss, metricCsave:
		return true
	default:
		return false
	}
}

// ---------------------------------------------------------------------
// GET /admin/api/usage/totals
// ---------------------------------------------------------------------

// adminTotalsRow is one entity's metric values in GET
// /admin/api/usage/totals. ID's shape depends on Kind: a plain name for
// user/group, a canonical "provider/model" id for usermodel, a user name
// for modeluser, or "mcp/{target}/{caller}"/"agent/{target}/{caller}"
// for targetcaller (targetCallerScopeID's own format, limits.go).
type adminTotalsRow struct {
	Values map[string]int64 `json:"values"`
	ID     string           `json:"id"`
}

// adminTotalsResponse is the full body of GET /admin/api/usage/totals.
type adminTotalsResponse struct {
	Kind      string           `json:"kind"`
	Window    string           `json:"window"`
	Metrics   []string         `json:"metrics"`
	Rows      []adminTotalsRow `json:"rows"`
	Span      int              `json:"span"`
	Offset    int              `json:"offset"`
	Truncated bool             `json:"truncated,omitempty"`
}

const (
	adminTotalsDefaultLimit = 200
	adminTotalsMaxLimit     = 1000
)

// totalsKindMetrics enumerates every metric allowed for kind, in a fixed
// order — the default `metrics` list when a request omits that query
// parameter, and the set a caller's own comma list is validated against
// (plan §1.3(v): "usermodel/modeluser/targetcaller: day/month only;
// req/tokin/tokout/cost (targetcaller req only)").
func totalsKindMetrics(kind string) []string {
	switch kind {
	case "user", "group", "usermodel", "modeluser":
		return []string{metricReq, metricTokIn, metricTokOut, metricCost}
	case "targetcaller":
		return []string{metricReq}
	default:
		return nil
	}
}

// totalsValidWindow: usermodel, modeluser and targetcaller have only day and
// month.
func totalsValidWindow(kind, window string) bool {
	switch kind {
	case "usermodel", "modeluser", "targetcaller":
		return window == windowDay || window == windowMonth
	default:
		return validHistoryWindow(window)
	}
}

// parseTotalsMetrics parses "metrics": empty means all for kind; unknown,
// duplicate or empty entries fail.
func parseTotalsMetrics(raw, kind string) (metrics []string, ok bool) {
	allowed := totalsKindMetrics(kind)
	if raw == "" {
		return allowed, true
	}
	allowedSet := make(map[string]bool, len(allowed))
	for _, m := range allowed {
		allowedSet[m] = true
	}
	parts := strings.Split(raw, ",")
	seen := make(map[string]bool, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if !allowedSet[p] || seen[p] {
			return nil, false
		}
		seen[p] = true
		out = append(out, p)
	}
	return out, true
}

// parseTotalsLimit parses GET /admin/api/usage/totals' optional "limit"
// query parameter: empty means adminTotalsDefaultLimit, otherwise an
// integer between 1 and adminTotalsMaxLimit inclusive.
func parseTotalsLimit(raw string) (limit int, ok bool) {
	if raw == "" {
		return adminTotalsDefaultLimit, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > adminTotalsMaxLimit {
		return 0, false
	}
	return n, true
}

// parseTargetRef parses a "target" query value ("mcp/{name}" or
// "agent/{name}") into its kind ("mcp"|"agent") and name.
func parseTargetRef(raw string) (kind, name string, ok bool) {
	k, n, found := strings.Cut(raw, "/")
	if !found || n == "" {
		return "", "", false
	}
	if k != "mcp" && k != "agent" {
		return "", "", false
	}
	return k, n, true
}

// stringSliceContains reports whether s contains v.
func stringSliceContains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// totalsCandidate is one row-to-be, before the drop-all-zero/sort/limit
// pass buildTotalsRows applies.
type totalsCandidate struct {
	values map[string]int64
	id     string
}

// buildTotalsRows drops all-zero rows, sorts by metrics[0] descending then id,
// and truncates to limit, reporting whether it did.
func buildTotalsRows(candidates []totalsCandidate, metrics []string, limit int) ([]adminTotalsRow, bool) {
	rows := make([]adminTotalsRow, 0, len(candidates))
	for _, c := range candidates {
		allZero := true
		for _, m := range metrics {
			if c.values[m] != 0 {
				allZero = false
				break
			}
		}
		if allZero {
			continue
		}
		rows = append(rows, adminTotalsRow{ID: c.id, Values: c.values})
	}
	first := metrics[0]
	sort.Slice(rows, func(i, j int) bool {
		vi, vj := rows[i].Values[first], rows[j].Values[first]
		if vi != vj {
			return vi > vj
		}
		return rows[i].ID < rows[j].ID
	})
	truncated := len(rows) > limit
	if truncated {
		rows = rows[:limit]
	}
	return rows, truncated
}

// serveAdminUsageTotals writes ranked totals for one of five kinds; usermodel
// and modeluser are 404 with admin.stats.userModel off.
func (g *Gateway) serveAdminUsageTotals(sw *statusTrackingWriter, r *http.Request) {
	q := r.URL.Query()

	kind := q.Get("kind")
	switch kind {
	case "user", "group", "usermodel", "modeluser", "targetcaller":
	default:
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "unknown kind")
		return
	}

	window := q.Get("window")
	if window == "" {
		window = windowDay
	}
	if !totalsValidWindow(kind, window) {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "unknown window")
		return
	}
	span, ok := parseUsageModelsSpan(q.Get("span"), window)
	if !ok {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid span")
		return
	}
	offset, ok := parseStatsOffset(q.Get("offset"), window, span)
	if !ok {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid offset")
		return
	}
	metrics, ok := parseTotalsMetrics(q.Get("metrics"), kind)
	if !ok {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid metrics")
		return
	}
	limit, ok := parseTotalsLimit(q.Get("limit"))
	if !ok {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid limit")
		return
	}

	userParam := q.Get("user")
	if kind == "usermodel" && userParam == "" {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "user is required for kind=usermodel")
		return
	}
	modelParam := q.Get("model")
	if kind == "modeluser" && modelParam == "" {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "model is required for kind=modeluser")
		return
	}
	var targetKind, targetName string
	if raw := q.Get("target"); kind == "targetcaller" && raw != "" {
		targetKind, targetName, ok = parseTargetRef(raw)
		if !ok {
			writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid target")
			return
		}
	}

	// The feature gate is checked after parameter validation, so a bad request
	// is a 400, not a 404.
	if (kind == "usermodel" || kind == "modeluser") && !g.buildAdminFeatures().UserModelStats {
		writeOAIError(sw, http.StatusNotFound, "invalid_request_error", "per-user-model statistics are not enabled (admin.stats.userModel)")
		return
	}

	now := g.limiter.now()
	userSummaries, groupSummaries := g.auth.snapshot()

	var candidates []totalsCandidate
	var storeOK bool

	switch kind {
	case "user":
		ids := make([]string, 0, len(userSummaries))
		for _, us := range userSummaries {
			if grp := q.Get("group"); grp != "" && !stringSliceContains(us.groups, grp) {
				continue
			}
			ids = append(ids, us.name)
		}
		if len(ids)*len(metrics)*span > adminMaxKeysPerRequest {
			writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "range too large; narrow span or filter")
			return
		}
		var raw map[string]map[string]int64
		raw, storeOK = g.readSpanTotals("user", ids, metrics, window, now, span, offset)
		candidates = make([]totalsCandidate, len(ids))
		for i, id := range ids {
			candidates[i] = totalsCandidate{id: id, values: raw[id]}
		}

	case "group":
		ids := make([]string, len(groupSummaries))
		for i, gs := range groupSummaries {
			ids[i] = gs.name
		}
		if len(ids)*len(metrics)*span > adminMaxKeysPerRequest {
			writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "range too large; narrow span or filter")
			return
		}
		var raw map[string]map[string]int64
		raw, storeOK = g.readSpanTotals("group", ids, metrics, window, now, span, offset)
		candidates = make([]totalsCandidate, len(ids))
		for i, id := range ids {
			candidates[i] = totalsCandidate{id: id, values: raw[id]}
		}

	case "usermodel":
		// Narrow the catalog to recently used models first, before reading
		// per-user counters.
		modelIDs := g.catalogModelScopeIDs()
		coverSpan := historyMaxSpan(windowMonth)
		if len(modelIDs)*coverSpan > adminMaxKeysPerRequest {
			writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "range too large; narrow span or filter")
			return
		}
		cheap, cheapOK := g.readSpanTotals(kindModel, modelIDs, []string{metricReq}, windowMonth, now, coverSpan, 0)
		if !cheapOK {
			writeOAIError(sw, http.StatusServiceUnavailable, "server_error", "usage store unavailable")
			return
		}
		var nonzero []string
		for _, id := range modelIDs {
			if cheap[id][metricReq] != 0 {
				nonzero = append(nonzero, id)
			}
		}
		umodelIDs := make([]string, len(nonzero))
		for i, canonical := range nonzero {
			umodelIDs[i] = userModelScopeID(userParam, canonical)
		}
		if len(umodelIDs)*len(metrics)*span > adminMaxKeysPerRequest {
			writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "range too large; narrow span or filter")
			return
		}
		var raw map[string]map[string]int64
		raw, storeOK = g.readSpanTotals(kindUserModel, umodelIDs, metrics, window, now, span, offset)
		candidates = make([]totalsCandidate, len(nonzero))
		for i, canonical := range nonzero {
			candidates[i] = totalsCandidate{id: canonical, values: raw[umodelIDs[i]]}
		}

	case "modeluser":
		umodelIDs := make([]string, len(userSummaries))
		for i, us := range userSummaries {
			umodelIDs[i] = userModelScopeID(us.name, modelParam)
		}
		if len(umodelIDs)*len(metrics)*span > adminMaxKeysPerRequest {
			writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "range too large; narrow span or filter")
			return
		}
		var raw map[string]map[string]int64
		raw, storeOK = g.readSpanTotals(kindUserModel, umodelIDs, metrics, window, now, span, offset)
		candidates = make([]totalsCandidate, len(userSummaries))
		for i, us := range userSummaries {
			candidates[i] = totalsCandidate{id: us.name, values: raw[umodelIDs[i]]}
		}

	case "targetcaller":
		type targetRef struct{ kind, name string }
		var targets []targetRef
		if targetName != "" {
			targets = []targetRef{{targetKind, targetName}}
		} else {
			for _, name := range sortedMCPServerNames(g.cfg.MCPServers) {
				targets = append(targets, targetRef{"mcp", name})
			}
			for _, name := range sortedAgentNames(g.cfg.Agents) {
				targets = append(targets, targetRef{"agent", name})
			}
		}
		ids := make([]string, 0, len(targets)*len(userSummaries))
		for _, t := range targets {
			for _, us := range userSummaries {
				ids = append(ids, targetCallerScopeID(t.kind, t.name, us.name))
			}
		}
		if len(ids)*len(metrics)*span > adminMaxKeysPerRequest {
			writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "range too large; narrow span or filter")
			return
		}
		var raw map[string]map[string]int64
		raw, storeOK = g.readSpanTotals(kindTargetCaller, ids, metrics, window, now, span, offset)
		candidates = make([]totalsCandidate, len(ids))
		for i, id := range ids {
			candidates[i] = totalsCandidate{id: id, values: raw[id]}
		}
	}

	if !storeOK {
		writeOAIError(sw, http.StatusServiceUnavailable, "server_error", "usage store unavailable")
		return
	}

	rows, truncated := buildTotalsRows(candidates, metrics, limit)
	setAdminJSONHeaders(sw)
	_ = json.NewEncoder(sw).Encode(adminTotalsResponse{
		Kind: kind, Window: window, Metrics: metrics, Rows: rows,
		Span: span, Offset: offset, Truncated: truncated,
	})
}

// ---------------------------------------------------------------------
// GET /admin/api/performance
// ---------------------------------------------------------------------

// adminPerfMaxIDs bounds the repeated "id" parameter.
const adminPerfMaxIDs = 50

// adminPerfRow is one provider's or model's availability and latency over the
// span. The latency fields are empty when latency stats are off or nothing was
// observed.
type adminPerfRow struct {
	P50Ms     *float64 `json:"p50Ms,omitempty"`
	P95Ms     *float64 `json:"p95Ms,omitempty"`
	P99Ms     *float64 `json:"p99Ms,omitempty"`
	TTFBP50Ms *float64 `json:"ttfbP50Ms,omitempty"`
	TTFBP95Ms *float64 `json:"ttfbP95Ms,omitempty"`
	ID        string   `json:"id"`
	Count     int64    `json:"count"`
	Attempts  int64    `json:"attempts"`
	Failures  int64    `json:"failures"`
	// Providers only: provider-model scopes have no timeout or failover
	// counters.
	Timeouts  int64 `json:"timeouts,omitempty"`
	Failovers int64 `json:"failovers,omitempty"`
	Overflow  bool  `json:"overflow,omitempty"`
}

// adminPerfResponse: the default mode fills Rows with one row per entity;
// series=1 (one id) fills Buckets and Points instead. Rows is never nil:
// clients iterate it without a null check.
type adminPerfResponse struct {
	Kind           string         `json:"kind"`
	Window         string         `json:"window"`
	Rows           []adminPerfRow `json:"rows"`
	Buckets        []string       `json:"buckets,omitempty"`
	Points         []adminPerfRow `json:"points,omitempty"`
	Span           int            `json:"span"`
	Offset         int            `json:"offset"`
	LatencyEnabled bool           `json:"latencyEnabled"`
}

// No month window: a monthly latency percentile is too smeared to use.
func performanceValidWindow(window string) bool {
	return window == windowHour || window == windowDay
}

// latencyMetricNames returns every latency metric name, the overflow bucket
// included.
func latencyMetricNames() []string {
	n := len(latencyBucketBounds) + 1
	names := make([]string, 0, 2*n)
	for i := 0; i < n; i++ {
		names = append(names, latencyDurationMetric(i))
	}
	for i := 0; i < n; i++ {
		names = append(names, latencyTTFBMetric(i))
	}
	return names
}

// histogramQuantile interpolates the q-quantile of a histogram. bounds are in
// seconds; counts has one more entry for overflow. It returns milliseconds;
// overflow means the value is at least the largest bound. ok is false with no
// observations.
func histogramQuantile(bounds []float64, counts []int64, q float64) (ms float64, overflow bool) {
	var total int64
	for _, c := range counts {
		total += c
	}
	if total == 0 {
		return 0, false
	}
	target := q * float64(total)
	var cum float64
	lower := 0.0
	for i, bound := range bounds {
		c := float64(counts[i])
		if cum+c >= target {
			if c <= 0 {
				return bound * 1000, false
			}
			frac := (target - cum) / c
			return (lower + frac*(bound-lower)) * 1000, false
		}
		cum += c
		lower = bound
	}
	return bounds[len(bounds)-1] * 1000, true
}

// perfScopeKinds: a provider reads counters and latency under kindProvider; a
// model reads attempt/fail under kindProviderModel and latency under kindModel.
func perfScopeKinds(kind string) (coreKind, latencyKind string) {
	if kind == "model" {
		return kindProviderModel, kindModel
	}
	return kindProvider, kindProvider
}

// buildPerfRow assembles one adminPerfRow from its already-read core
// counters (core, never nil) and latency bucket counts (lat, nil when
// latency stats are disabled or unread).
func buildPerfRow(id, coreKind string, core, lat map[string]int64, latencyEnabled bool) adminPerfRow {
	row := adminPerfRow{
		ID:       id,
		Attempts: core[metricProvAttempt],
		Failures: core[metricProvFail],
	}
	if coreKind == kindProvider {
		row.Timeouts = core[metricProvTimeout]
		row.Failovers = core[metricFover]
	}
	if !latencyEnabled || lat == nil {
		return row
	}

	n := len(latencyBucketBounds) + 1
	durationCounts := make([]int64, n)
	ttfbCounts := make([]int64, n)
	var durTotal, ttfbTotal int64
	for i := 0; i < n; i++ {
		durationCounts[i] = lat[latencyDurationMetric(i)]
		ttfbCounts[i] = lat[latencyTTFBMetric(i)]
		durTotal += durationCounts[i]
		ttfbTotal += ttfbCounts[i]
	}
	row.Count = durTotal

	var overflow bool
	if durTotal > 0 {
		p50, of := histogramQuantile(latencyBucketBounds, durationCounts, 0.5)
		row.P50Ms = &p50
		overflow = overflow || of
		p95, of := histogramQuantile(latencyBucketBounds, durationCounts, 0.95)
		row.P95Ms = &p95
		overflow = overflow || of
		p99, of := histogramQuantile(latencyBucketBounds, durationCounts, 0.99)
		row.P99Ms = &p99
		overflow = overflow || of
	}
	if ttfbTotal > 0 {
		t50, of := histogramQuantile(latencyBucketBounds, ttfbCounts, 0.5)
		row.TTFBP50Ms = &t50
		overflow = overflow || of
		t95, of := histogramQuantile(latencyBucketBounds, ttfbCounts, 0.95)
		row.TTFBP95Ms = &t95
		overflow = overflow || of
	}
	row.Overflow = overflow
	return row
}

// serveAdminPerformance writes availability and optional latency percentiles,
// summed over the span, or per bucket with series=1 and one id.
func (g *Gateway) serveAdminPerformance(sw *statusTrackingWriter, r *http.Request) {
	q := r.URL.Query()

	kind := q.Get("kind")
	if kind != "provider" && kind != "model" {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "unknown kind")
		return
	}
	window := q.Get("window")
	if !performanceValidWindow(window) {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "unknown window")
		return
	}
	span, ok := parseUsageModelsSpan(q.Get("span"), window)
	if !ok {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid span")
		return
	}
	offset, ok := parseStatsOffset(q.Get("offset"), window, span)
	if !ok {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid offset")
		return
	}
	rawIDs := q["id"]
	if len(rawIDs) > adminPerfMaxIDs {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "too many ids")
		return
	}
	seriesRaw := q.Get("series")
	var series bool
	switch seriesRaw {
	case "", "0":
		series = false
	case "1":
		series = true
	default:
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid series")
		return
	}
	if series && len(rawIDs) != 1 {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "series requires exactly one id")
		return
	}

	now := g.limiter.now()
	coreKind, latencyKind := perfScopeKinds(kind)
	latencyEnabled := g.buildAdminFeatures().LatencyStats

	var ids []string
	if len(rawIDs) > 0 {
		for _, id := range rawIDs {
			if kind == "provider" && g.seriesScopeExists(kindProvider, id) {
				ids = append(ids, id)
			} else if kind == "model" && g.scopeExists(kindModel, id) {
				ids = append(ids, id)
			}
		}
	} else if kind == "provider" {
		for _, s := range g.registry.snapshot() {
			ids = append(ids, s.name)
		}
	} else {
		// Default: top models by request count.
		catalog := g.catalogModelScopeIDs()
		// The key count is len(catalog)*span, so cap the product, not the
		// catalog.
		if len(catalog)*span > adminMaxKeysPerRequest {
			writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "range too large; narrow span or filter")
			return
		}
		totals, storeOK := g.chunkedModelSpanTotals(catalog, metricReq, window, now, span, offset)
		if !storeOK {
			writeOAIError(sw, http.StatusServiceUnavailable, "server_error", "usage store unavailable")
			return
		}
		type ranked struct {
			id  string
			req int64
		}
		var nonzero []ranked
		for i, id := range catalog {
			if totals[i] > 0 {
				nonzero = append(nonzero, ranked{id: id, req: totals[i]})
			}
		}
		sort.Slice(nonzero, func(i, j int) bool {
			if nonzero[i].req != nonzero[j].req {
				return nonzero[i].req > nonzero[j].req
			}
			return nonzero[i].id < nonzero[j].id
		})
		if len(nonzero) > 50 {
			nonzero = nonzero[:50]
		}
		for _, rk := range nonzero {
			ids = append(ids, rk.id)
		}
	}

	// Check the resolved ids, not the parameters sent: an unknown id resolves
	// to none and ids[0] would panic.
	if series && len(ids) != 1 {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "series requires exactly one id")
		return
	}

	if series {
		buckets, points, storeOK := g.perfSeries(coreKind, latencyKind, ids[0], window, now, span, offset, latencyEnabled)
		if !storeOK {
			writeOAIError(sw, http.StatusServiceUnavailable, "server_error", "usage store unavailable")
			return
		}
		setAdminJSONHeaders(sw)
		_ = json.NewEncoder(sw).Encode(adminPerfResponse{
			Kind: kind, Window: window, Span: span, Offset: offset,
			// Rows stays non-nil.
			Rows: []adminPerfRow{}, Buckets: buckets, Points: points, LatencyEnabled: latencyEnabled,
		})
		return
	}

	coreMetrics := []string{metricProvAttempt, metricProvFail}
	if coreKind == kindProvider {
		coreMetrics = append(coreMetrics, metricProvTimeout, metricFover)
	}
	estimateKeys := len(ids) * len(coreMetrics) * span
	if latencyEnabled {
		estimateKeys += len(ids) * len(latencyMetricNames()) * span
	}
	if estimateKeys > adminMaxKeysPerRequest {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "range too large; narrow span or filter")
		return
	}

	coreVals, storeOK := g.readSpanTotals(coreKind, ids, coreMetrics, window, now, span, offset)
	if !storeOK {
		writeOAIError(sw, http.StatusServiceUnavailable, "server_error", "usage store unavailable")
		return
	}
	var latVals map[string]map[string]int64
	if latencyEnabled {
		latVals, storeOK = g.readSpanTotals(latencyKind, ids, latencyMetricNames(), window, now, span, offset)
		if !storeOK {
			writeOAIError(sw, http.StatusServiceUnavailable, "server_error", "usage store unavailable")
			return
		}
	}

	rows := make([]adminPerfRow, len(ids))
	for i, id := range ids {
		rows[i] = buildPerfRow(id, coreKind, coreVals[id], latVals[id], latencyEnabled)
	}

	setAdminJSONHeaders(sw)
	_ = json.NewEncoder(sw).Encode(adminPerfResponse{
		Kind: kind, Window: window, Span: span, Offset: offset,
		Rows: rows, LatencyEnabled: latencyEnabled,
	})
}

// perfSeries reads one entity bucket by bucket.
func (g *Gateway) perfSeries(coreKind, latencyKind, id, window string, now time.Time, span, offset int, latencyEnabled bool) (buckets []string, points []adminPerfRow, ok bool) {
	coreMetrics := []string{metricProvAttempt, metricProvFail}
	if coreKind == kindProvider {
		coreMetrics = append(coreMetrics, metricProvTimeout, metricFover)
	}
	var latMetrics []string
	if latencyEnabled {
		latMetrics = latencyMetricNames()
	}

	// All metrics are read in one chunked batch, not one round trip each. Every
	// metric has the same bucket labels.
	allKeys := make([]string, 0, (len(coreMetrics)+len(latMetrics))*span)
	for _, m := range coreMetrics {
		keys, bkts := historyBucketKeysAt(coreKind, id, m, window, now, span, offset)
		if buckets == nil {
			buckets = bkts
		}
		allKeys = append(allKeys, keys...)
	}
	for _, m := range latMetrics {
		keys, _ := historyBucketKeysAt(latencyKind, id, m, window, now, span, offset)
		allKeys = append(allKeys, keys...)
	}

	vals, storeOK := g.limiter.chunkedGetMulti(allKeys, usageModelsChunkKeys)
	if !storeOK || len(vals) != len(allKeys) {
		return nil, nil, false
	}

	coreVals := make(map[string][]int64, len(coreMetrics))
	idx := 0
	for _, m := range coreMetrics {
		coreVals[m] = vals[idx : idx+span]
		idx += span
	}
	latVals := make(map[string][]int64, len(latMetrics))
	for _, m := range latMetrics {
		latVals[m] = vals[idx : idx+span]
		idx += span
	}

	points = make([]adminPerfRow, span)
	for b := 0; b < span; b++ {
		core := make(map[string]int64, len(coreMetrics))
		for _, m := range coreMetrics {
			core[m] = coreVals[m][b]
		}
		var lat map[string]int64
		if latencyEnabled {
			lat = make(map[string]int64, len(latMetrics))
			for _, m := range latMetrics {
				lat[m] = latVals[m][b]
			}
		}
		row := buildPerfRow(buckets[b], coreKind, core, lat, latencyEnabled)
		points[b] = row
	}
	return buckets, points, true
}
