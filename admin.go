package traefikllmgateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The admin routes, matched only when adminEnabled. adminAssetsPathPrefix is a
// prefix: every hashed file of the Vite build (admin_assets_gen.go) is served
// under it.
const (
	adminPagePath         = "/admin"
	adminAssetsPathPrefix = "/admin/assets/"
	adminOverviewPath     = "/admin/api/overview"
	adminUsagePath        = "/admin/api/usage"
	adminUsageHistoryPath = "/admin/api/usage/history"
	adminUsageModelsPath  = "/admin/api/usage/models"
	adminTargetsPath      = "/admin/api/targets"
)

// adminCSP is the Content-Security-Policy of every /admin* response. The built
// page has no inline script or style (vite.config.ts disables the modulepreload
// polyfill for that), so both are 'self'. data: in img-src is for the inlined
// favicon. frame-ancestors, base-uri and form-action stay 'none' because the
// page takes an API key: it must not be framed or have its base URL or form
// retargeted.
const adminCSP = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"

// adminEnabled is the one gate for all /admin* routes. When false they behave
// like any unknown path.
func adminEnabled(cfg *Config) bool {
	return cfg.Admin != nil && cfg.Admin.Enabled
}

// isAdminPath reports whether path is an admin route.
func isAdminPath(path string) bool {
	switch path {
	case adminPagePath, adminOverviewPath, adminUsagePath, adminUsageHistoryPath, adminUsageModelsPath,
		adminUsageSeriesPath, adminUsageTotalsPath, adminPerformancePath,
		adminCatalogPath, adminConsumersPath, adminConfigPath,
		adminTargetsPath, adminEventsPath:
		return true
	}
	return strings.HasPrefix(path, adminAssetsPathPrefix)
}

// handleAdmin serves every /admin* route; the caller has checked adminEnabled.
// The HTML page and the assets need no authentication: a browser cannot send an
// API key header on navigation, and they hold no data. All data comes from
// /admin/api/*, which is gated.
func (g *Gateway) handleAdmin(sw *statusTrackingWriter, r *http.Request) {
	switch {
	case r.URL.Path == adminPagePath:
		g.serveAdminPage(sw)
	case strings.HasPrefix(r.URL.Path, adminAssetsPathPrefix):
		g.serveAdminAsset(sw, strings.TrimPrefix(r.URL.Path, adminAssetsPathPrefix))
	default:
		g.handleAdminAPI(sw, r)
	}
}

// handleAdminAPI gates /admin/api/*: 401 unauthenticated, 403 non-admin. No
// admin route calls checkAndCount: admin traffic must never appear in usage
// statistics. Thus an admin's own request limits do not apply here (accepted:
// cheap, admin-only reads).
func (g *Gateway) handleAdminAPI(sw *statusTrackingWriter, r *http.Request) {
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

	switch r.URL.Path {
	case adminOverviewPath:
		g.serveAdminOverview(sw)
	case adminUsagePath:
		g.serveAdminUsage(sw)
	case adminUsageHistoryPath:
		g.serveAdminUsageHistory(sw, r)
	case adminUsageModelsPath:
		g.serveAdminUsageModels(sw, r)
	case adminUsageSeriesPath:
		g.serveAdminUsageSeries(sw, r)
	case adminUsageTotalsPath:
		g.serveAdminUsageTotals(sw, r)
	case adminPerformancePath:
		g.serveAdminPerformance(sw, r)
	case adminCatalogPath:
		g.serveAdminCatalog(sw)
	case adminConsumersPath:
		g.serveAdminConsumers(sw)
	case adminConfigPath:
		g.serveAdminConfig(sw)
	case adminTargetsPath:
		g.serveAdminTargets(sw)
	case adminEventsPath:
		g.serveAdminEvents(sw, r)
	}
}

// serveAdminPage writes the built index.html without authentication (see
// handleAdmin).
func (g *Gateway) serveAdminPage(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", adminCSP)
	_, _ = w.Write(adminIndexHTML)
}

// serveAdminAsset writes one hashed asset; an unknown name is a 404 in the
// OpenAI error shape. File names are content-hashed, so the cache is immutable.
// CSP applies also here, for a browser that navigates straight to an asset URL.
func (g *Gateway) serveAdminAsset(w http.ResponseWriter, name string) {
	asset, ok := adminAssets[name]
	if !ok {
		writeOAIError(w, http.StatusNotFound, "invalid_request_error", "unknown admin asset")
		return
	}
	w.Header().Set("Content-Type", asset.contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("Content-Security-Policy", adminCSP)
	_, _ = w.Write(asset.body)
}

// setAdminJSONHeaders sets the headers of every admin JSON response. no-store:
// the data is live state.
func setAdminJSONHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", adminCSP)
}

// sanitizeBaseURL strips the userinfo and query of a URL before it is shown.
// The whole userinfo goes, because a bare username is often a token
// (URL.Redacted keeps it). An unparseable value is replaced whole: a parse
// error (unescaped "/" in a password, bad % escape) can hide a credential.
func sanitizeBaseURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return unparseableBaseURLPlaceholder
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// unparseableBaseURLPlaceholder replaces a value that url.Parse rejects.
const unparseableBaseURLPlaceholder = "[unparseable url]"

// sanitizeProviderErr strips rawBaseURL's credentials from an error string,
// which often embeds the request URL. It matches the URL verbatim and in
// net/http's masked form ("user:***@", used whenever the userinfo has a colon,
// also "TOKEN:@"). sanitizeTargetErr delegates here; keep one copy. Best
// effort: a credential in another URL, such as a redirect target, is not
// caught, and the constructor only warns about credentials in a baseUrl.
func sanitizeProviderErr(lastErr, rawBaseURL string) string {
	if lastErr == "" || rawBaseURL == "" {
		return lastErr
	}
	out := replaceURLForm(lastErr, rawBaseURL)
	u, parseErr := url.Parse(rawBaseURL)
	if parseErr != nil {
		// The parse error quotes part of the URL (invalid port ":TOKEN").
		if ue, ok := parseErr.(*url.Error); ok {
			for _, r := range textRenderings(ue.Err.Error()) {
				out = strings.ReplaceAll(out, r, errInvalidURLText)
			}
		}
		return out
	}
	// net/http reports url.URL.String(), which lower-cases the scheme and
	// re-escapes userinfo, so it can differ from the configured text.
	out = replaceURLForm(out, u.String())
	if u.User != nil {
		if _, hasPassword := u.User.Password(); hasPassword {
			// net/http's exact stripPassword output, mirrored call for call.
			masked := strings.Replace(u.String(), u.User.String()+"@", u.User.Username()+":***@", 1)
			out = replaceURLForm(out, masked)
		}
	}
	return scrubSecretComponents(out, u)
}

// errInvalidURLText replaces a configured URL's parse error, which quotes
// part of the URL.
const errInvalidURLText = "invalid url"

// secretMinBytes and commonURLWords keep the component scrub from blanking
// short or ordinary text that a credential happens to equal.
const secretMinBytes = 4

var commonURLWords = map[string]bool{"http": true, "https": true, "true": true, "false": true, "null": true}

// secretRedaction replaces a credential component of the configured URL.
const secretRedaction = "***"

// replaceURLForm replaces every rendering of form in msg with
// sanitizeBaseURL's cleaned form of form itself.
func replaceURLForm(msg, form string) string {
	if form == "" {
		return msg
	}
	clean := sanitizeBaseURL(form)
	for _, r := range textRenderings(form) {
		if strings.Contains(msg, r) {
			msg = strings.ReplaceAll(msg, r, clean)
		}
	}
	return msg
}

// scrubSecretComponents redacts every rendering of u's userinfo and query
// parts. u must be the configured URL: a requested URL carries client
// text, which is neither secret nor cheap to scan.
func scrubSecretComponents(msg string, u *url.URL) string {
	var secrets []string
	if u.User != nil {
		secrets = append(secrets, u.User.Username(), url.User(u.User.Username()).String())
		if pw, ok := u.User.Password(); ok {
			secrets = append(secrets, pw, url.UserPassword("", pw).String()[1:])
		}
	}
	// Query() drops ";"-separated pairs and valueless keys, so split by hand.
	for _, part := range strings.FieldsFunc(u.RawQuery, func(r rune) bool { return r == '&' || r == ';' }) {
		// A name is a secret only when valueless (?TOKEN); otherwise it is a label such as timeout.
		piece := part
		if eq := strings.IndexByte(part, '='); eq >= 0 {
			piece = part[eq+1:]
		}
		secrets = append(secrets, piece)
		if dec, err := url.QueryUnescape(piece); err == nil {
			secrets = append(secrets, dec)
		}
	}
	var forms []string
	for _, secret := range secrets {
		if len(secret) < secretMinBytes || commonURLWords[strings.ToLower(secret)] {
			continue
		}
		forms = append(forms, textRenderings(secret)...)
	}
	sort.Slice(forms, func(a, b int) bool {
		if len(forms[a]) != len(forms[b]) {
			return len(forms[a]) > len(forms[b])
		}
		return forms[a] < forms[b]
	})
	for _, f := range forms {
		msg = strings.ReplaceAll(msg, f, secretRedaction)
	}
	return msg
}

// lowerPercentHex rewrites %XX escapes with lower-case hex digits.
func lowerPercentHex(s string) string {
	b := []byte(s)
	for i := 0; i+2 < len(b); i++ {
		if b[i] == '%' {
			b[i+1] = lowerASCII(b[i+1])
			b[i+2] = lowerASCII(b[i+2])
		}
	}
	return string(b)
}

func lowerASCII(c byte) byte {
	if c >= 'A' && c <= 'F' {
		return c + ('a' - 'A')
	}
	return c
}

// textRenderings lists s as Go's error paths print it: verbatim, as the
// body of a %q verb (*url.Error), and query- or path-escaped. Longest
// first, so a rendering that contains another is replaced whole.
func textRenderings(s string) []string {
	quoted := strconv.Quote(s)
	qe, pe := url.QueryEscape(s), url.PathEscape(s)
	cands := []string{s, quoted[1 : len(quoted)-1], qe, pe, lowerPercentHex(qe), lowerPercentHex(pe)}
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		if c == "" {
			continue
		}
		dup := false
		for _, o := range out {
			if o == c {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		pos := len(out)
		out = append(out, c)
		for pos > 0 && len(out[pos-1]) < len(c) {
			out[pos], out[pos-1] = out[pos-1], out[pos]
			pos--
		}
	}
	return out
}

// adminProviderView is one provider in GET /admin/api/overview. API keys (also
// digests), the redis password and users file contents are never exposed;
// baseUrl passes sanitizeBaseURL. adminUpstreamErrorView is one tolerated
// modelBaseUrls discovery failure.
type adminUpstreamErrorView struct {
	Upstream string `json:"upstream"`
	Error    string `json:"error"`
}

func adminUpstreamErrors(fails []upstreamFailure, rawBaseURL string) []adminUpstreamErrorView {
	if len(fails) == 0 {
		return nil
	}
	out := make([]adminUpstreamErrorView, len(fails))
	for i, f := range fails {
		out[i] = adminUpstreamErrorView{
			Upstream: sanitizeBaseURL(f.Upstream),
			Error:    sanitizeProviderErr(sanitizeProviderErr(f.Err, f.Upstream), rawBaseURL),
		}
	}
	return out
}

type adminProviderView struct {
	LastRefresh time.Time `json:"lastRefresh"`
	// OpenUntil is when the open breaker allows a half-open probe; zero when
	// not open.
	OpenUntil time.Time `json:"openUntil"`
	// ModelMeta has one entry for every id in Models, never nil. Unknown fields
	// of an entry are omitted.
	ModelMeta map[string]adminModelMetaView `json:"modelMeta"`
	// ModelRates has the attempt and failure counters of every id in Models,
	// never nil.
	ModelRates map[string]adminModelRateView `json:"modelRates"`
	// Latency holds averages per stream state ("streaming", "non-streaming"),
	// from the same accumulator as /metrics. No per-model data or histograms:
	// the overview is large and polled every 5s. Omitted without observations
	// or with metrics off. Pointer-shaped fields come first in this struct
	// (fieldalignment).
	Latency map[string]adminLatencyView `json:"latency,omitempty"`
	// Provenance counts "estimated" and "unbilled" usage accounting. Omitted
	// when there is none or metrics are off.
	Provenance map[string]adminProvenanceView `json:"provenance,omitempty"`
	Type       string                         `json:"type"`
	BaseURL    string                         `json:"baseUrl"`
	LastErr    string                         `json:"lastErr,omitempty"`
	// UpstreamErrors lists modelBaseUrls upstreams whose discovery failed while the provider stayed healthy.
	UpstreamErrors []adminUpstreamErrorView `json:"upstreamErrors,omitempty"`
	// HealthState is the discovery circuit breaker: "closed", "open" (no
	// refresh until OpenUntil) or "half-open" (probe in flight). Always
	// "closed" with discovery off.
	HealthState string `json:"healthState"`
	Name        string `json:"name"`
	// Models is the sorted union of explicit and discovered model ids; [] when
	// none, never omitted.
	Models []string `json:"models"`
	// Kinds is the provider's configured display labels (ProviderConfig.
	// Kinds), keyed by model id or endpoint path. Omitted when none are set.
	Kinds map[string]string `json:"kinds,omitempty"`
	// Endpoints is the sorted pathBaseUrls keys: native passthrough paths
	// shown beside Models as display-only rows, never routable as models.
	Endpoints []string `json:"endpoints,omitempty"`
	// Current-window upstream attempts and failures (recordProviderAttempt).
	// Every HTTP attempt counts; only an isTransient outcome is a failure. Both
	// zero means no traffic, which the UI shows as such, not as 100% success.
	AttemptsDay    int64 `json:"attemptsDay"`
	FailuresDay    int64 `json:"failuresDay"`
	AttemptsMinute int64 `json:"attemptsMinute"`
	FailuresMinute int64 `json:"failuresMinute"`
	ModelCount     int   `json:"modelCount"`
	// DiscoveryEnabled tells discovery off apart from a first refresh that has
	// not finished: both have a zero LastRefresh.
	DiscoveryEnabled bool `json:"discoveryEnabled"`
}

// adminModelRateView is one model's attempts and failures in the day window. No
// minute window: it would add a store read per model on every poll.
type adminModelRateView struct {
	AttemptsDay int64 `json:"attemptsDay"`
	FailuresDay int64 `json:"failuresDay"`
}

// adminLatencyView holds averages, not percentiles; full buckets are on
// /metrics. AvgTTFBMs is omitted without a successful read and is never derived
// from AvgDurationMs.
type adminLatencyView struct {
	AvgTTFBMs     float64 `json:"avgTtfbMs,omitempty"`
	AvgDurationMs float64 `json:"avgDurationMs,omitempty"`
	Count         int64   `json:"count,omitempty"`
}

// buildAdminLatencyViews groups snaps by provider and stream state, without the
// per-model entries. A provider without observations is absent.
func buildAdminLatencyViews(snaps []latencySnapshot) map[string]map[string]adminLatencyView {
	out := make(map[string]map[string]adminLatencyView)
	for _, s := range snaps {
		if s.key.model != "" || s.durationCount == 0 {
			continue
		}
		streamKey := "non-streaming"
		if s.key.streaming {
			streamKey = "streaming"
		}
		v := adminLatencyView{
			AvgDurationMs: s.durationSum / float64(s.durationCount) * 1000,
			Count:         s.durationCount,
		}
		if s.ttfbCount > 0 {
			v.AvgTTFBMs = s.ttfbSum / float64(s.ttfbCount) * 1000
		}
		if out[s.key.provider] == nil {
			out[s.key.provider] = make(map[string]adminLatencyView)
		}
		out[s.key.provider][streamKey] = v
	}
	return out
}

// adminProvenanceView is the usage of one non-reported provenance kind.
// "reported" is not listed; /metrics has the full breakdown.
type adminProvenanceView struct {
	Requests int64 `json:"requests"`
	Tokens   int64 `json:"tokens"`
}

// buildAdminProvenanceViews groups snaps by provider and drops "reported". A
// provider without estimated or unbilled usage is absent.
func buildAdminProvenanceViews(snaps []provenanceSnapshot) map[string]map[string]adminProvenanceView {
	out := make(map[string]map[string]adminProvenanceView)
	for _, s := range snaps {
		if s.key.provenance == provenanceReported {
			continue
		}
		if out[s.key.provider] == nil {
			out[s.key.provider] = make(map[string]adminProvenanceView)
		}
		out[s.key.provider][s.key.provenance] = adminProvenanceView{Requests: s.requests, Tokens: s.tokens}
	}
	return out
}

// adminModelMetaView uses pointers so that unknown (omitted) differs from zero:
// a free model has a known cost of 0.
type adminModelMetaView struct {
	ContextTokens    *int     `json:"contextTokens,omitempty"`
	InputPerMTokUSD  *float64 `json:"inputPerMTokUsd,omitempty"`
	OutputPerMTokUSD *float64 `json:"outputPerMTokUsd,omitempty"`
	Vision           *bool    `json:"vision,omitempty"`
}

// buildAdminModelMetaView converts resolved metadata to the pointer form.
func buildAdminModelMetaView(meta resolvedModelMeta) adminModelMetaView {
	var v adminModelMetaView
	v.Vision = meta.Vision
	if meta.ContextKnown {
		ctx := meta.ContextTokens
		v.ContextTokens = &ctx
	}
	if meta.CostKnown {
		in := microUSDPerMTokToUSD(meta.InputCostPerMTokMicroUSD)
		out := microUSDPerMTokToUSD(meta.OutputCostPerMTokMicroUSD)
		v.InputPerMTokUSD = &in
		v.OutputPerMTokUSD = &out
	}
	return v
}

// adminRedisView is the redis status of the overview. LastErrAt has no
// omitempty, which has no effect on a time.Time; the zero time means no error
// yet.
type adminRedisView struct {
	LastErrAt  time.Time `json:"lastErrAt"`
	LastErr    string    `json:"lastErr,omitempty"`
	Configured bool      `json:"configured"`
}

// adminCacheView is the cache config, without hit counters.
type adminCacheView struct {
	TTL     string `json:"ttl,omitempty"`
	Enabled bool   `json:"enabled"`
}

// adminRetryView shows the effective retry settings after newRetryPolicy's
// defaults. Attempts and Backoff are omitted when retry is off.
type adminRetryView struct {
	Backoff  string `json:"backoff,omitempty"`
	Enabled  bool   `json:"enabled"`
	Attempts int    `json:"attempts,omitempty"`
}

// adminGroupView is one group's summary in GET /admin/api/overview.
type adminGroupView struct {
	Limits      *LimitsConfig `json:"limits,omitempty"`
	Name        string        `json:"name"`
	MemberCount int           `json:"memberCount"`
}

// adminAliasView is one configured model alias.
type adminAliasView struct {
	// ModelMeta is inherited from the target unless the alias has its own
	// modelMeta. All unknown while the target resolves to no model.
	ModelMeta adminModelMetaView `json:"modelMeta"`
	Alias     string             `json:"alias"`
	Target    string             `json:"target"`
	// ResolvedTarget is Target's canonical "provider/model" id; omitted
	// while Target resolves to no known model.
	ResolvedTarget string `json:"resolvedTarget,omitempty"`
}

// adminOverviewResponse is the body of GET /admin/api/overview: built fresh per
// request, every slice sorted.
type adminOverviewResponse struct {
	Version   string              `json:"version"`
	Replica   string              `json:"replica"` // os.Hostname, else $HOSTNAME, else "unknown"
	Instance  string              `json:"instance"`
	Warnings  []string            `json:"warnings"` // construction warnings, never nil
	Providers []adminProviderView `json:"providers"`
	Groups    []adminGroupView    `json:"groups"`
	Aliases   []adminAliasView    `json:"aliases"`
	Routers   []adminRouterView   `json:"routers"`
	Redis     adminRedisView      `json:"redis"`
	Cache     adminCacheView      `json:"cache"`
	Retry     adminRetryView      `json:"retry"`
	// Features names the statistics families that this Gateway exposes.
	Features adminFeaturesView `json:"features"`
	// Pricing counts the catalog's models by billing price source.
	Pricing adminPricingSummaryView `json:"pricing"`
	// WarningsDropped counts construction warnings that did not fit within
	// configWarningsCap (logger.go) — omitted (0) means nothing was dropped.
	WarningsDropped int `json:"warningsDropped,omitempty"`
}

// adminFeaturesView gates the UI sections and the stats endpoints; all of them
// use buildAdminFeatures. UserModelStats and LatencyStats are opt-in
// (Config.Admin.Stats). CacheStats needs the response cache. LastSeen and
// Failover are always on with admin.
type adminFeaturesView struct {
	UserModelStats bool `json:"userModelStats"`
	LatencyStats   bool `json:"latencyStats"`
	CacheStats     bool `json:"cacheStats"`
	LastSeen       bool `json:"lastSeen"`
	Failover       bool `json:"failover"`
}

// buildAdminFeatures is nil-safe: without a stats block, both opt-in flags are
// off.
func (g *Gateway) buildAdminFeatures() adminFeaturesView {
	var userModel, latency bool
	if g.cfg.Admin != nil && g.cfg.Admin.Stats != nil {
		userModel = g.cfg.Admin.Stats.UserModel
		latency = g.cfg.Admin.Stats.Latency
	}
	return adminFeaturesView{
		UserModelStats: userModel,
		LatencyStats:   latency,
		CacheStats:     g.cache != nil,
		LastSeen:       true,
		Failover:       true,
	}
}

// adminPricingSummaryView counts catalog models by billingPriceSource; the five
// fields sum to the model count.
type adminPricingSummaryView struct {
	Override int `json:"override"`
	Builtin  int `json:"builtin"`
	Litellm  int `json:"litellm"`
	Free     int `json:"free"`
	Unpriced int `json:"unpriced"`
}

// buildAdminPricingSummary uses billingPriceSource, as the catalog endpoint
// does.
func buildAdminPricingSummary(snaps []providerSnapshot, overrides map[string]*ModelPricing, meta map[string]*ModelMetaConfig) adminPricingSummaryView {
	var summary adminPricingSummaryView
	for _, s := range snaps {
		for _, model := range s.models {
			canonical := providerModelScopeID(s.name, model)
			switch source, _ := billingPriceSource(canonical, model, overrides, meta); source {
			case priceSourceOverride:
				summary.Override++
			case priceSourceBuiltin:
				summary.Builtin++
			case priceSourceLitellm:
				summary.Litellm++
			case priceSourceFree:
				summary.Free++
			default:
				summary.Unpriced++
			}
		}
	}
	return summary
}

// buildAdminOverview assembles the response from read-only snapshots; it
// mutates nothing.
func (g *Gateway) buildAdminOverview() adminOverviewResponse {
	snaps := g.registry.snapshot()

	// One batched read for all attempt counters. providerUsage returns a flat
	// slice: first one entry per provider in snaps order, then one per model,
	// grouped by provider in s.models order. The loop below depends on this.
	scopes := make([]limitScope, 0, len(snaps))
	for _, s := range snaps {
		scopes = append(scopes, limitScope{kind: kindProvider, id: s.name})
	}
	for _, s := range snaps {
		for _, model := range s.models {
			scopes = append(scopes, limitScope{kind: kindProviderModel, id: providerModelScopeID(s.name, model)})
		}
	}
	allCounters := g.limiter.providerUsage(scopes)
	providerLevelCounters := allCounters[:len(snaps)]
	modelCounters := allCounters[len(snaps):]

	// One latency snapshot for the whole response.
	latencyViews := buildAdminLatencyViews(g.latency.snapshot())
	// One provenance snapshot for the whole response.
	provenanceViews := buildAdminProvenanceViews(g.provenance.snapshot())

	providers := make([]adminProviderView, len(snaps))
	mi := 0
	for i, s := range snaps {
		pc := providerLevelCounters[i]
		modelRates := make(map[string]adminModelRateView, len(s.models))
		modelMeta := make(map[string]adminModelMetaView, len(s.models))
		for _, model := range s.models {
			mc := modelCounters[mi]
			mi++
			modelRates[model] = adminModelRateView{
				AttemptsDay: mc.attemptsDay,
				FailuresDay: mc.failuresDay,
			}
			modelMeta[model] = buildAdminModelMetaView(g.registry.resolveMetaFor(s.name, model))
		}
		var kinds map[string]string
		var endpoints []string
		if pc := g.cfg.Providers[s.name]; pc != nil {
			kinds = pc.Kinds
			endpoints = sortedKeys(pc.PathBaseURLs)
		}
		providers[i] = adminProviderView{
			Kinds:            kinds,
			Endpoints:        endpoints,
			Name:             s.name,
			Type:             s.typeName,
			BaseURL:          sanitizeBaseURL(s.baseURL),
			Models:           s.models,
			ModelCount:       s.modelCount,
			LastRefresh:      s.lastRefresh,
			LastErr:          sanitizeProviderErr(s.lastErr, s.baseURL),
			UpstreamErrors:   adminUpstreamErrors(s.upstreamErrs, s.baseURL),
			DiscoveryEnabled: s.discoveryEnabled,
			HealthState:      s.health.String(),
			OpenUntil:        s.openUntil,
			AttemptsDay:      pc.attemptsDay,
			FailuresDay:      pc.failuresDay,
			AttemptsMinute:   pc.attemptsMinute,
			FailuresMinute:   pc.failuresMinute,
			ModelRates:       modelRates,
			ModelMeta:        modelMeta,
			Latency:          latencyViews[s.name],
			Provenance:       provenanceViews[s.name],
		}
	}

	configured, redisLastErr, redisLastErrAt := g.limiter.redisStatus()

	cacheEnabled := g.cache != nil
	var ttl string
	if cacheEnabled {
		ttl = g.cache.ttl.String()
	}

	// newRetryPolicy is pure and already succeeded at construction with this
	// config, so the error is ignored.
	rp, _ := newRetryPolicy(g.cfg.Retry)
	retryView := adminRetryView{Enabled: rp.enabled}
	if rp.enabled {
		retryView.Attempts = rp.attempts
		retryView.Backoff = rp.backoff.String()
	}

	_, groupSummaries := g.auth.snapshot()
	groups := make([]adminGroupView, len(groupSummaries))
	for i, gs := range groupSummaries {
		groups[i] = adminGroupView{Name: gs.name, Limits: gs.limits, MemberCount: gs.memberCount}
	}

	aliases := g.buildAdminAliasViews()

	warnings, warningsDropped := g.configWarningsSnapshot()
	return adminOverviewResponse{
		Providers:       providers,
		Redis:           adminRedisView{Configured: configured, LastErr: redisLastErr, LastErrAt: redisLastErrAt},
		Cache:           adminCacheView{Enabled: cacheEnabled, TTL: ttl},
		Retry:           retryView,
		Groups:          groups,
		Aliases:         aliases,
		Routers:         g.buildAdminRouterViews(),
		Features:        g.buildAdminFeatures(),
		Pricing:         buildAdminPricingSummary(snaps, g.cfg.Pricing, g.cfg.ModelMeta),
		Version:         pluginVersion,
		Replica:         g.replica,
		Instance:        g.name,
		Warnings:        warnings,
		WarningsDropped: warningsDropped,
	}
}

// buildAdminAliasViews is shared by the overview and the catalog.
func (g *Gateway) buildAdminAliasViews() []adminAliasView {
	aliasSnaps := g.registry.aliasSnapshot()
	aliases := make([]adminAliasView, len(aliasSnaps))
	for i, a := range aliasSnaps {
		resolved, _ := g.registry.aliasTargetCanonical(a.Target)
		aliases[i] = adminAliasView{
			Alias:          a.Alias,
			Target:         a.Target,
			ResolvedTarget: resolved,
			ModelMeta:      buildAdminModelMetaView(g.registry.resolveMetaForAliasName(a.Alias)),
		}
	}
	return aliases
}

// serveAdminOverview writes the overview as JSON.
func (g *Gateway) serveAdminOverview(w http.ResponseWriter) {
	setAdminJSONHeaders(w)
	_ = json.NewEncoder(w).Encode(g.buildAdminOverview())
}

// adminUsageEntryView is one user, group or total row of GET /admin/api/usage:
// current counters beside the limits. GroupName and Groups are for users only
// and give no access by themselves. Providers, Models, MCPServers and Agents
// are for groups only, as configured: omitted means all allowed.
type adminUsageEntryView struct {
	Limits *LimitsConfig `json:"limits,omitempty"`
	// LimitSources maps each set limits field of a user to "user" or
	// "memberLimits:<group>"; MemberLimits is a group's per-member default.
	LimitSources map[string]string `json:"limitSources,omitempty"`
	MemberLimits *LimitsConfig     `json:"memberLimits,omitempty"`
	Kind         string            `json:"kind"`
	ID           string            `json:"id"`
	GroupName    string            `json:"groupName,omitempty"`
	// Groups is all groups of a user; GroupName is the first one.
	Groups               []string `json:"groups,omitempty"`
	Providers            []string `json:"providers,omitempty"`
	Models               []string `json:"models,omitempty"`
	MCPServers           []string `json:"mcpServers,omitempty"`
	Agents               []string `json:"agents,omitempty"`
	RequestsPerMinute    int64    `json:"requestsPerMinute"`
	TokensPerMinute      int64    `json:"tokensPerMinute"`
	RequestsPerDay       int64    `json:"requestsPerDay"`
	TokensInPerDay       int64    `json:"tokensInPerDay"`
	TokensOutPerDay      int64    `json:"tokensOutPerDay"`
	TokensInPerMonth     int64    `json:"tokensInPerMonth"`
	TokensOutPerMonth    int64    `json:"tokensOutPerMonth"`
	CostPerDayMicroUSD   int64    `json:"costPerDayMicroUsd"`
	CostPerMonthMicroUSD int64    `json:"costPerMonthMicroUsd"`
	// RejectionsPerDay counts today's fleet-wide checkAndCount rejections of
	// this scope (metricRej).
	RejectionsPerDay int64 `json:"rejectionsPerDay"`
	// ExemptRequestsPerMonth counts this user's limit-exempt requests this
	// month (limitExemptKinds). They are in no limit counter.
	ExemptRequestsPerMonth int64 `json:"exemptRequestsPerMonth"`
	// LastSeen is the last admitted request in unix seconds; 0 means never or
	// unknown (store down).
	LastSeen  int64 `json:"lastSeen,omitempty"`
	StoreDown bool  `json:"storeDown,omitempty"`
}

// adminUsageResponse lists every active user and configured group, sorted, plus
// the total scope, which has no limits.
type adminUsageResponse struct {
	Users  []adminUsageEntryView `json:"users"`
	Groups []adminUsageEntryView `json:"groups"`
	Total  adminUsageEntryView   `json:"total"`
}

// usageEntryView converts one scopeUsage and its limits into the JSON view.
func usageEntryView(su scopeUsage, limits *LimitsConfig) adminUsageEntryView {
	return adminUsageEntryView{
		Kind:                   su.kind,
		ID:                     su.id,
		Limits:                 limits,
		RequestsPerMinute:      su.requestsPerMinute,
		TokensPerMinute:        su.tokensPerMinute,
		RequestsPerDay:         su.requestsPerDay,
		TokensInPerDay:         su.tokensInPerDay,
		TokensOutPerDay:        su.tokensOutPerDay,
		TokensInPerMonth:       su.tokensInPerMonth,
		TokensOutPerMonth:      su.tokensOutPerMonth,
		CostPerDayMicroUSD:     su.costPerDayMicros,
		CostPerMonthMicroUSD:   su.costPerMonthMicros,
		RejectionsPerDay:       su.rejectionsPerDay,
		ExemptRequestsPerMonth: su.exemptPerMonth,
		LastSeen:               su.lastSeen,
		StoreDown:              su.storeDown,
	}
}

// buildAdminUsage reads all users, groups and the total scope, limited or not.
// They form one slice, so it splits back at the same points.
//
// adminUsageChunkScopes bounds one storeGetMulti round trip: the Redis
// connection is shared and mutex-guarded (respClient), so checkAndCount waits
// behind a large pipeline. 123 scopes * usageKeysPerScope (13) = 1,599 keys,
// within usageModelsChunkKeys. A store error marks only its own chunk
// storeDown.
const adminUsageChunkScopes = 123

// chunkedCurrentUsage calls currentUsage in chunks and keeps the order of
// scopes.
func (g *Gateway) chunkedCurrentUsage(scopes []limitScope) []scopeUsage {
	out := make([]scopeUsage, 0, len(scopes))
	for len(scopes) > 0 {
		n := adminUsageChunkScopes
		if n > len(scopes) {
			n = len(scopes)
		}
		out = append(out, g.limiter.currentUsage(scopes[:n])...)
		scopes = scopes[n:]
	}
	return out
}

func (g *Gateway) buildAdminUsage() adminUsageResponse {
	userSummaries, groupSummaries := g.auth.snapshot()

	scopes := make([]limitScope, 0, len(userSummaries)+len(groupSummaries)+1)
	for _, us := range userSummaries {
		scopes = append(scopes, limitScope{kind: "user", id: us.name, limits: us.limits})
	}
	for _, gs := range groupSummaries {
		scopes = append(scopes, limitScope{kind: "group", id: gs.name, limits: gs.limits})
	}
	scopes = append(scopes, limitScope{kind: totalScopeKind, id: totalScopeID, limits: nil})

	allUsage := g.chunkedCurrentUsage(scopes)
	userUsage := allUsage[:len(userSummaries)]
	groupUsage := allUsage[len(userSummaries) : len(userSummaries)+len(groupSummaries)]
	totalUsage := allUsage[len(userSummaries)+len(groupSummaries)]

	users := make([]adminUsageEntryView, len(userUsage))
	for i, su := range userUsage {
		users[i] = usageEntryView(su, userSummaries[i].limits)
		users[i].LimitSources = userSummaries[i].limitSources
		users[i].GroupName = userSummaries[i].groupName
		users[i].Groups = userSummaries[i].groups
	}
	groups := make([]adminUsageEntryView, len(groupUsage))
	for i, su := range groupUsage {
		groups[i] = usageEntryView(su, groupSummaries[i].limits)
		groups[i].MemberLimits = groupSummaries[i].memberLimits
		groups[i].Providers = groupSummaries[i].providers
		groups[i].Models = groupSummaries[i].models
		groups[i].MCPServers = groupSummaries[i].mcpServers
		groups[i].Agents = groupSummaries[i].agents
	}
	total := usageEntryView(totalUsage, nil)

	return adminUsageResponse{Users: users, Groups: groups, Total: total}
}

// serveAdminUsage writes the usage response as JSON.
func (g *Gateway) serveAdminUsage(w http.ResponseWriter) {
	setAdminJSONHeaders(w)
	_ = json.NewEncoder(w).Encode(g.buildAdminUsage())
}

// historyMaxSpan is the default and maximum span per window. It stays within
// the window TTLs in limits.go (48 hours, 35 days, 13 of the 400 days), because
// older buckets are gone. It panics on a window that validHistoryWindow
// rejects.
func historyMaxSpan(window string) int {
	switch window {
	case windowHour:
		return 48
	case windowDay:
		return 35
	case windowMonth:
		return 13
	default:
		panic(fmt.Sprintf("llmgateway: historyMaxSpan: unknown window %q", window))
	}
}

// validHistoryMetric reports whether metric is a history metric.
func validHistoryMetric(metric string) bool {
	switch metric {
	case metricReq, metricTokIn, metricTokOut, metricCost:
		return true
	default:
		return false
	}
}

// validHistoryWindow reports whether window is a history window.
func validHistoryWindow(window string) bool {
	switch window {
	case windowHour, windowDay, windowMonth:
		return true
	default:
		return false
	}
}

// parseHistoryScope parses "user:{id}", "group:{id}",
// "model:{provider}/{model}" or "total". It splits on the first colon only,
// because a model id can contain one (":free").
func parseHistoryScope(raw string) (kind, id string, ok bool) {
	if raw == totalScopeKind {
		return totalScopeKind, totalScopeID, true
	}
	k, i, found := strings.Cut(raw, ":")
	if !found || i == "" {
		return "", "", false
	}
	if k != "user" && k != "group" && k != kindModel {
		return "", "", false
	}
	return k, i, true
}

// parseHistorySpan parses span: empty means the maximum, else 1 to the maximum.
func parseHistorySpan(raw, window string) (span int, ok bool) {
	max := historyMaxSpan(window)
	if raw == "" {
		return max, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > max {
		return 0, false
	}
	return n, true
}

// scopeExists is the 404 check for a user, group or model scope (the total
// scope is not checked). A model must be in the live catalog, the same set that
// the usage-models ranking offers.
func (g *Gateway) scopeExists(kind, id string) bool {
	if kind == kindModel {
		for _, s := range g.registry.snapshot() {
			for _, model := range s.models {
				if providerModelScopeID(s.name, model) == id {
					return true
				}
			}
		}
		return false
	}
	users, groups := g.auth.snapshot()
	switch kind {
	case "user":
		for _, u := range users {
			if u.name == id {
				return true
			}
		}
	case "group":
		for _, gr := range groups {
			if gr.name == id {
				return true
			}
		}
	}
	return false
}

// usageHistoryPointView is one bucket of the history.
type usageHistoryPointView struct {
	Bucket string `json:"bucket"`
	Value  int64  `json:"value"`
}

// usageHistoryResponse is the body of GET /admin/api/usage/history. Points are
// oldest first; the last can be partial.
type usageHistoryResponse struct {
	Scope  string                  `json:"scope"`
	Metric string                  `json:"metric"`
	Window string                  `json:"window"`
	Points []usageHistoryPointView `json:"points"`
}

// serveAdminUsageHistory validates all parameters before it reads the store:
// 400 for a bad one, 404 for an unknown scope. A store failure is 503, never a
// zero series. It does not call checkAndCount.
func (g *Gateway) serveAdminUsageHistory(sw *statusTrackingWriter, r *http.Request) {
	q := r.URL.Query()

	rawScope := q.Get("scope")
	kind, id, ok := parseHistoryScope(rawScope)
	if !ok {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "unknown scope")
		return
	}
	metric := q.Get("metric")
	if !validHistoryMetric(metric) {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "unknown metric")
		return
	}
	window := q.Get("window")
	if !validHistoryWindow(window) {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "unknown window")
		return
	}
	span, ok := parseHistorySpan(q.Get("span"), window)
	if !ok {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid span")
		return
	}
	if kind != totalScopeKind && !g.scopeExists(kind, id) {
		writeOAIError(sw, http.StatusNotFound, "invalid_request_error", "unknown "+kind+" id")
		return
	}

	points, storeOK := g.limiter.history(kind, id, metric, window, g.limiter.now(), span)
	if !storeOK {
		writeOAIError(sw, http.StatusServiceUnavailable, "server_error", "usage history store unavailable")
		return
	}

	view := make([]usageHistoryPointView, len(points))
	for i, p := range points {
		view[i] = usageHistoryPointView{Bucket: p.bucket, Value: p.value}
	}

	setAdminJSONHeaders(sw)
	_ = json.NewEncoder(sw).Encode(usageHistoryResponse{Scope: rawScope, Metric: metric, Window: window, Points: view})
}

// Default and maximum "limit" of GET /admin/api/usage/models.
const (
	usageModelsDefaultLimit = 20
	usageModelsMaxLimit     = 100
)

// parseUsageModelsLimit parses limit: empty means the default, else 1 to the
// maximum.
func parseUsageModelsLimit(raw string) (limit int, ok bool) {
	if raw == "" {
		return usageModelsDefaultLimit, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > usageModelsMaxLimit {
		return 0, false
	}
	return n, true
}

// usageModelsPrefixMaxLen bounds the "prefix" parameter, to reject hostile
// input early.
const usageModelsPrefixMaxLen = 256

// parseUsageModelsPrefix returns prefix unchanged, or false when too long.
// Empty means no filter; no match is an empty 200.
func parseUsageModelsPrefix(raw string) (prefix string, ok bool) {
	if len(raw) > usageModelsPrefixMaxLen {
		return "", false
	}
	return raw, true
}

// parseUsageModelsSpan parses span: empty means 1, else 1 to historyMaxSpan of
// window, which the caller has validated.
func parseUsageModelsSpan(raw, window string) (span int, ok bool) {
	if raw == "" {
		return 1, true
	}
	max := historyMaxSpan(window)
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > max {
		return 0, false
	}
	return n, true
}

// Accepted values of the "detail" parameter; any other is a 400.
const (
	usageModelsDetailOn1    = "1"
	usageModelsDetailOn2    = "true"
	usageModelsDetailOff0   = "0"
	usageModelsDetailOff1   = "false"
	usageModelsDetailOffRaw = ""
)

// parseUsageModelsDetail parses detail.
func parseUsageModelsDetail(raw string) (detail bool, ok bool) {
	switch raw {
	case usageModelsDetailOffRaw, usageModelsDetailOff0, usageModelsDetailOff1:
		return false, true
	case usageModelsDetailOn1, usageModelsDetailOn2:
		return true, true
	default:
		return false, false
	}
}

// catalogModelScopeIDs returns the model scope id of every catalogued model,
// the set that scopeExists accepts.
func (g *Gateway) catalogModelScopeIDs() []string {
	snaps := g.registry.snapshot()
	ids := make([]string, 0, len(snaps))
	for _, s := range snaps {
		for _, model := range s.models {
			ids = append(ids, providerModelScopeID(s.name, model))
		}
	}
	return ids
}

// adminUsageModelEntryView is one ranked model: Value is the total of the
// requested metric over the requested span. The other fields are for detail=1
// only and are omitted otherwise, which keeps the plain response shape
// unchanged.
type adminUsageModelEntryView struct {
	// Set by detail=1 only. Pointers keep a real zero apart from "not
	// requested". These fields come first for fieldalignment.
	Requests     *int64 `json:"requests,omitempty"`
	TokensIn     *int64 `json:"tokensIn,omitempty"`
	TokensOut    *int64 `json:"tokensOut,omitempty"`
	CostMicroUSD *int64 `json:"costMicroUsd,omitempty"`
	// Detail mode only, with features.cacheStats, and not for window="hour": a
	// model's chit and csave have only day buckets.
	CacheHits          *int64 `json:"cacheHits,omitempty"`
	CacheSavedMicroUSD *int64 `json:"cacheSavedMicroUsd,omitempty"`
	// R402 counts requests refused as unpriced under a cost budget (detail
	// mode).
	R402 *int64 `json:"r402,omitempty"`
	// Prompt-cache counters are set in detail mode only, zero included.
	PromptCacheReadTokens    *int64 `json:"promptCacheReadTokens,omitempty"`
	PromptCacheWriteTokens   *int64 `json:"promptCacheWriteTokens,omitempty"`
	PromptCacheSavedMicroUSD *int64 `json:"promptCacheSavedMicroUsd,omitempty"`
	ID                       string `json:"id"`
	// PriceSource is billingPriceSource's result (detail mode).
	PriceSource string `json:"priceSource,omitempty"`
	Value       int64  `json:"value"`
	// Free is set in detail mode only.
	Free bool `json:"free,omitempty"`
}

// adminUsageModelsResponse is the body of GET /admin/api/usage/models. Span and
// Offset echo the resolved values; Detail is omitted unless requested.
type adminUsageModelsResponse struct {
	Metric string                     `json:"metric"`
	Window string                     `json:"window"`
	Models []adminUsageModelEntryView `json:"models"`
	Span   int                        `json:"span"`
	// Offset is how many window steps back from the current bucket the span
	// starts.
	Offset int  `json:"offset"`
	Detail bool `json:"detail,omitempty"`
}

// usageModelsChunkKeys bounds the keys of one storeGetMulti round trip, for the
// reason at adminUsageChunkScopes: models times span can reach thousands.
const usageModelsChunkKeys = 1600

// chunkedModelSpanTotals reads one metric through spanTotalsMulti, which
// chunks. All ids share one now. It fails as a whole: a ranking that silently
// misses models is worse than a 503.
func (g *Gateway) chunkedModelSpanTotals(ids []string, metric, window string, now time.Time, span, offset int) ([]int64, bool) {
	out, ok := g.limiter.spanTotalsMulti(kindModel, ids, []string{metric}, window, now, span, offset)
	if !ok {
		return nil, false
	}
	return out[0], true
}

// chunkedModelSpanTotalsMulti is the same for several metrics.
func (g *Gateway) chunkedModelSpanTotalsMulti(ids, metrics []string, window string, now time.Time, span, offset int) ([][]int64, bool) {
	return g.limiter.spanTotalsMulti(kindModel, ids, metrics, window, now, span, offset)
}

// serveAdminUsageModels ranks models by one metric over a window. All
// parameters are validated before the store is read. Only non-zero models are
// returned (operator requirement). prefix filters the ids before the read and
// before limit. Ties break on id, so polls are stable. A store failure is 503,
// never an empty ranking. Without detail the response shape is the plain one.
func (g *Gateway) serveAdminUsageModels(sw *statusTrackingWriter, r *http.Request) {
	q := r.URL.Query()

	metric := q.Get("metric")
	if !validHistoryMetric(metric) {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "unknown metric")
		return
	}
	window := q.Get("window")
	if !validHistoryWindow(window) {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "unknown window")
		return
	}
	limit, ok := parseUsageModelsLimit(q.Get("limit"))
	if !ok {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid limit")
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
	prefix, ok := parseUsageModelsPrefix(q.Get("prefix"))
	if !ok {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid prefix")
		return
	}
	detail, ok := parseUsageModelsDetail(q.Get("detail"))
	if !ok {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid detail")
		return
	}

	ids := g.catalogModelScopeIDs()
	if prefix != "" {
		filtered := make([]string, 0, len(ids))
		for _, id := range ids {
			if strings.HasPrefix(id, prefix) {
				filtered = append(filtered, id)
			}
		}
		ids = filtered
	}
	// keyMultiplier counts all metric reads per id that detail mode can make.
	// It may overestimate, which only rejects earlier.
	keyMultiplier := 1
	if detail {
		keyMultiplier = len(usageModelsDetailMetrics()) + 1 // +1: r402
		if g.buildAdminFeatures().CacheStats {
			keyMultiplier += 2 // chit, csave
		}
	}
	if len(ids)*span*keyMultiplier > adminMaxKeysPerRequest {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "range too large; narrow span or filter")
		return
	}

	if detail {
		g.serveAdminUsageModelsDetail(sw, ids, metric, window, span, offset, limit)
		return
	}

	now := g.limiter.now()
	ids, storeOK := g.activeModelIDs(ids, []string{metric}, window, now, span, offset)
	if !storeOK {
		writeOAIError(sw, http.StatusServiceUnavailable, "server_error", "usage history store unavailable")
		return
	}
	totals, storeOK := g.chunkedModelSpanTotals(ids, metric, window, now, span, offset)
	if !storeOK {
		writeOAIError(sw, http.StatusServiceUnavailable, "server_error", "usage history store unavailable")
		return
	}

	models := make([]adminUsageModelEntryView, 0, len(ids))
	for i, id := range ids {
		if totals[i] == 0 {
			continue
		}
		models = append(models, adminUsageModelEntryView{ID: id, Value: totals[i]})
	}
	sort.Slice(models, func(i, j int) bool {
		if models[i].Value != models[j].Value {
			return models[i].Value > models[j].Value
		}
		return models[i].ID < models[j].ID
	})
	if len(models) > limit {
		models = models[:limit]
	}

	setAdminJSONHeaders(sw)
	_ = json.NewEncoder(sw).Encode(adminUsageModelsResponse{Metric: metric, Window: window, Span: span, Offset: offset, Models: models})
}

// usageModelsDetailMetrics is the fixed read order of the detail metrics.
func usageModelsDetailMetrics() []string {
	return []string{metricReq, metricTokIn, metricTokOut, metricCost}
}

// usageModelsMetricIndex is the position of metric in usageModelsDetailMetrics.
func usageModelsMetricIndex(metric string) int {
	switch metric {
	case metricReq:
		return 0
	case metricTokIn:
		return 1
	case metricTokOut:
		return 2
	default: // metricCost: the only case validHistoryMetric still allows through
		return 3
	}
}

// adminUsageModelFree reports a model as free when modelMeta marks it free (the
// lookup that billing uses) or its known price is zero for both directions. An
// unknown price is not free.
func adminUsageModelFree(canonical, bare string, overrides map[string]*ModelPricing, meta map[string]*ModelMetaConfig) bool {
	if modelMetaFree(canonical, bare, meta) {
		return true
	}
	price, known := resolveUnifiedPricing(canonical, bare, overrides)
	return known && price.InputPerM == 0 && price.OutputPerM == 0
}

// serveAdminUsageModelsDetail handles detail=1; all parameters are validated. A
// model stays when any of the four metrics is non-zero, so free traffic shows
// in a cost ranking. Sort: value desc, requests desc, id asc.
//
// monthRangeToDayBuckets converts a month span and offset into the day span and
// offset of the same calendar range, for counters without month buckets (r402,
// chit, csave). The span is capped at the day retention
// (historyMaxSpan(windowDay)).
func monthRangeToDayBuckets(now time.Time, span, offset int) (int, int) {
	u := now.UTC()
	today := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
	monthAnchor := time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
	lastMonth := monthAnchor.AddDate(0, -offset, 0)
	firstMonth := lastMonth.AddDate(0, -(span - 1), 0)
	lastDay := today
	if offset > 0 {
		lastDay = lastMonth.AddDate(0, 1, -1) // last calendar day of lastMonth
	}
	dayOffset := int(today.Sub(lastDay).Hours() / 24)
	daySpan := int(lastDay.Sub(firstMonth).Hours()/24) + 1
	if max := historyMaxSpan(windowDay) - dayOffset; daySpan > max {
		if max < 1 {
			max = 1
		}
		daySpan = max
	}
	return daySpan, dayOffset
}

// activeModelIDs keeps the ids with a non-zero month total in any month that
// the span touches. accountWith writes the hour, day and month buckets together
// and the month key lives longest, so a dropped id has zero in the whole span.
// It returns ids unchanged without a store (the in-process month key can expire
// first) and for a month window. It assumes the store does not evict random
// single keys (noeviction, LRU and LFU are safe).
func (g *Gateway) activeModelIDs(ids, metrics []string, window string, now time.Time, span, offset int) ([]string, bool) {
	if g.limiter.store == nil || window == windowMonth || len(ids) == 0 || span < 1 {
		return ids, true
	}
	monthSpan, monthOffset := monthsTouched(window, now, span, offset)
	totals, ok := g.limiter.spanTotalsMulti(kindModel, ids, metrics, windowMonth, now, monthSpan, monthOffset)
	if !ok {
		return nil, false
	}
	active := make([]string, 0, len(ids))
	for i, id := range ids {
		for m := range metrics {
			if totals[m][i] != 0 {
				active = append(active, id)
				break
			}
		}
	}
	return active, true
}

// dropZeroModels drops the ids whose four core totals are all zero and compacts
// totals to match.
func dropZeroModels(ids []string, totals [][]int64) ([]string, [][]int64) {
	keptIDs := make([]string, 0, len(ids))
	kept := make([][]int64, len(totals))
	for m := range kept {
		kept[m] = make([]int64, 0, len(ids))
	}
	for i, id := range ids {
		nonZero := false
		for m := range totals {
			if totals[m][i] != 0 {
				nonZero = true
				break
			}
		}
		if !nonZero {
			continue
		}
		keptIDs = append(keptIDs, id)
		for m := range totals {
			kept[m] = append(kept[m], totals[m][i])
		}
	}
	return keptIDs, kept
}

func (g *Gateway) serveAdminUsageModelsDetail(sw *statusTrackingWriter, ids []string, metric, window string, span, offset, limit int) {
	now := g.limiter.now()
	metrics := usageModelsDetailMetrics()
	ids, storeOK := g.activeModelIDs(ids, metrics, window, now, span, offset)
	if !storeOK {
		writeOAIError(sw, http.StatusServiceUnavailable, "server_error", "usage history store unavailable")
		return
	}
	totalsByMetric, storeOK := g.chunkedModelSpanTotalsMulti(ids, metrics, window, now, span, offset)
	if !storeOK {
		writeOAIError(sw, http.StatusServiceUnavailable, "server_error", "usage history store unavailable")
		return
	}
	if window == windowMonth {
		ids, totalsByMetric = dropZeroModels(ids, totalsByMetric)
	}
	valueIdx := usageModelsMetricIndex(metric)

	// r402 is read with or without the cache. It has hour and day buckets only,
	// so a month window converts to days.
	r402Window, r402Span, r402Offset := window, span, offset
	if window == windowMonth {
		r402Window = windowDay
		r402Span, r402Offset = monthRangeToDayBuckets(now, span, offset)
	}
	r402Multi, storeOK := g.chunkedModelSpanTotalsMulti(ids, []string{metricR402}, r402Window, now, r402Span, r402Offset)
	if !storeOK {
		writeOAIError(sw, http.StatusServiceUnavailable, "server_error", "usage history store unavailable")
		return
	}
	r402ByID := r402Multi[0]

	// A model's chit and csave exist only in day buckets (recordCacheHit). A
	// month converts to days; an hour window leaves both omitted, because no
	// exact value exists.
	cacheEnabled := g.buildAdminFeatures().CacheStats
	var chitByID, csaveByID []int64
	if cacheEnabled && window != windowHour {
		cacheWindow, cacheSpan, cacheOffset := window, span, offset
		if window == windowMonth {
			cacheWindow = windowDay
			cacheSpan, cacheOffset = monthRangeToDayBuckets(now, span, offset)
		}
		var cacheMulti [][]int64
		cacheMulti, storeOK = g.chunkedModelSpanTotalsMulti(ids, []string{metricChit, metricCsave}, cacheWindow, now, cacheSpan, cacheOffset)
		if !storeOK {
			writeOAIError(sw, http.StatusServiceUnavailable, "server_error", "usage history store unavailable")
			return
		}
		chitByID, csaveByID = cacheMulti[0], cacheMulti[1]
	}

	models := make([]adminUsageModelEntryView, 0, len(ids))
	for i, id := range ids {
		req := totalsByMetric[0][i]
		tokIn := totalsByMetric[1][i]
		tokOut := totalsByMetric[2][i]
		cost := totalsByMetric[3][i]
		if req == 0 && tokIn == 0 && tokOut == 0 && cost == 0 {
			continue
		}
		_, bare, _ := strings.Cut(id, "/")
		source, _ := billingPriceSource(id, bare, g.cfg.Pricing, g.cfg.ModelMeta)
		r402 := r402ByID[i]
		entry := adminUsageModelEntryView{
			ID:           id,
			Value:        totalsByMetric[valueIdx][i],
			Requests:     &req,
			TokensIn:     &tokIn,
			TokensOut:    &tokOut,
			CostMicroUSD: &cost,
			Free:         adminUsageModelFree(id, bare, g.cfg.Pricing, g.cfg.ModelMeta),
			PriceSource:  source,
			R402:         &r402,
		}
		if chitByID != nil {
			chit := chitByID[i]
			csave := csaveByID[i]
			entry.CacheHits = &chit
			entry.CacheSavedMicroUSD = &csave
		}
		models = append(models, entry)
	}
	sort.Slice(models, func(i, j int) bool {
		if models[i].Value != models[j].Value {
			return models[i].Value > models[j].Value
		}
		if *models[i].Requests != *models[j].Requests {
			return *models[i].Requests > *models[j].Requests
		}
		return models[i].ID < models[j].ID
	})
	if len(models) > limit {
		models = models[:limit]
	}

	// Read only the returned page: a catalog-wide read can exceed
	// adminMaxKeysPerRequest.
	pageIDs := make([]string, len(models))
	for i := range models {
		pageIDs[i] = models[i].ID
	}
	pcMulti, storeOK := g.chunkedModelSpanTotalsMulti(pageIDs, []string{metricPcRead, metricPcWrite, metricPcSave}, window, now, span, offset)
	if !storeOK {
		writeOAIError(sw, http.StatusServiceUnavailable, "server_error", "usage history store unavailable")
		return
	}
	for i := range models {
		pcRead, pcWrite, pcSave := pcMulti[0][i], pcMulti[1][i], pcMulti[2][i]
		models[i].PromptCacheReadTokens = &pcRead
		models[i].PromptCacheWriteTokens = &pcWrite
		models[i].PromptCacheSavedMicroUSD = &pcSave
	}

	setAdminJSONHeaders(sw)
	_ = json.NewEncoder(sw).Encode(adminUsageModelsResponse{Metric: metric, Window: window, Span: span, Offset: offset, Models: models, Detail: true})
}

// parseEventsLimit parses limit: empty means adminEventsDefaultLimit, else 1 to
// adminEventsMaxLimit.
func parseEventsLimit(raw string) (limit int, ok bool) {
	if raw == "" {
		return adminEventsDefaultLimit, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > adminEventsMaxLimit {
		return 0, false
	}
	return n, true
}

// serveAdminEvents writes the recent gateway events, newest first. It reads the
// shared Redis list, or falls back to this replica's ring (Degraded when Redis
// is configured but failed). It does not call checkAndCount.
func (g *Gateway) serveAdminEvents(sw *statusTrackingWriter, r *http.Request) {
	limit, ok := parseEventsLimit(r.URL.Query().Get("limit"))
	if !ok {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "invalid limit")
		return
	}
	events, source, degraded := g.events.read(limit, g.limiter.storeLatched())
	if events == nil {
		events = []gatewayEvent{}
	}
	setAdminJSONHeaders(sw)
	_ = json.NewEncoder(sw).Encode(adminEventsResponse{
		Events: events, Source: source, Replica: g.replica, Capacity: eventRingCap, Degraded: degraded,
	})
}

// adminTargetCountersView is one target's request counters. Targets have no
// tokens or cost.
type adminTargetCountersView struct {
	RequestsPerMinute int64 `json:"requestsPerMinute"`
	RequestsPerDay    int64 `json:"requestsPerDay"`
	RequestsPerMonth  int64 `json:"requestsPerMonth"`
}

// adminTargetView is one MCP server or agent in GET /admin/api/targets. Access
// uses matchesGlob, as enforcement does. JSON contract: null means every group,
// [] means no group, else the listed groups. Do not add omitempty: it merges
// null and [], and the webui must treat them differently. Health comes first
// for fieldalignment.
type adminTargetView struct {
	Health   adminTargetHealthView   `json:"health"`
	Name     string                  `json:"name"`
	URL      string                  `json:"url"`
	Access   []string                `json:"access"`
	Counters adminTargetCountersView `json:"counters"`
}

// adminTargetHealthView is the health of one target; the webui depends on this
// shape. A never observed target has only State and ConsecutiveFailures. An
// observed target that never succeeded is "unknown" too but has all fields.
// LatencyMs is a pointer so that 0 is kept.
type adminTargetHealthView struct {
	LatencyMs           *int64            `json:"latencyMs,omitempty"`
	State               targetHealthState `json:"state"`
	LastCheck           string            `json:"lastCheck,omitempty"`
	LastError           string            `json:"lastError,omitempty"`
	Source              string            `json:"source,omitempty"`
	ConsecutiveFailures int               `json:"consecutiveFailures"`
}

// targetHealthView omits fields by snap.observed, not by State "unknown".
func targetHealthView(snap targetHealthSnapshot) adminTargetHealthView {
	view := adminTargetHealthView{State: snap.state, ConsecutiveFailures: snap.consecutiveFailures}
	if !snap.observed {
		return view
	}
	view.LastCheck = snap.lastCheck.UTC().Format(time.RFC3339)
	view.LastError = snap.lastError
	view.Source = snap.source
	ms := snap.latency.Milliseconds()
	view.LatencyMs = &ms
	return view
}

// adminTargetsResponse is the body of GET /admin/api/targets, sorted by name.
type adminTargetsResponse struct {
	MCPServers []adminTargetView `json:"mcpServers"`
	Agents     []adminTargetView `json:"agents"`
}

// adminTargetAccess returns the sorted groups whose patterns match name; nil
// when all groups match.
func adminTargetAccess(groupSummaries []groupSummary, patternsOf func(groupSummary) []string, name string) []string {
	matched := make([]string, 0, len(groupSummaries))
	for _, gs := range groupSummaries {
		if matchesGlob(patternsOf(gs), name) {
			matched = append(matched, gs.name)
		}
	}
	if len(matched) == len(groupSummaries) {
		return nil
	}
	return matched
}

// Sorted names of the MCP servers and agents. Two functions, not one generic
// one: the plugin runs under Yaegi, which does not support its own generic
// code.
func sortedMCPServerNames(m map[string]*TargetConfig) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func sortedAgentNames(m map[string]*AgentConfig) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// targetCountersView converts field by field: the source fields are unexported.
func targetCountersView(c targetCounters) adminTargetCountersView {
	return adminTargetCountersView{
		RequestsPerMinute: c.requestsPerMinute,
		RequestsPerDay:    c.requestsPerDay,
		RequestsPerMonth:  c.requestsPerMonth,
	}
}

// buildAdminTargets reads the counters of all targets in one targetUsage round
// trip.
func (g *Gateway) buildAdminTargets() adminTargetsResponse {
	_, groupSummaries := g.auth.snapshot()

	mcpNames := sortedMCPServerNames(g.cfg.MCPServers)
	agentNames := sortedAgentNames(g.cfg.Agents)

	scopes := make([]limitScope, 0, len(mcpNames)+len(agentNames))
	for _, name := range mcpNames {
		scopes = append(scopes, limitScope{kind: targetKindMCP, id: name})
	}
	for _, name := range agentNames {
		scopes = append(scopes, limitScope{kind: scopeKindAgent, id: name})
	}
	counters := g.limiter.targetUsage(scopes)

	mcpServers := make([]adminTargetView, len(mcpNames))
	for i, name := range mcpNames {
		mcpServers[i] = adminTargetView{
			Health:   targetHealthView(g.targetHealth.snapshot(targetKindMCP, name)),
			Name:     name,
			URL:      sanitizeBaseURL(g.cfg.MCPServers[name].URL),
			Access:   adminTargetAccess(groupSummaries, func(gs groupSummary) []string { return gs.mcpServers }, name),
			Counters: targetCountersView(counters[i]),
		}
	}
	agents := make([]adminTargetView, len(agentNames))
	for i, name := range agentNames {
		agents[i] = adminTargetView{
			Health:   targetHealthView(g.targetHealth.snapshot(targetKindAgent, name)),
			Name:     name,
			URL:      sanitizeBaseURL(g.cfg.Agents[name].URL),
			Access:   adminTargetAccess(groupSummaries, func(gs groupSummary) []string { return gs.agents }, name),
			Counters: targetCountersView(counters[len(mcpNames)+i]),
		}
	}

	return adminTargetsResponse{MCPServers: mcpServers, Agents: agents}
}

// serveAdminTargets writes the targets as JSON.
func (g *Gateway) serveAdminTargets(w http.ResponseWriter) {
	g.maybeSweepTargetHealth()
	setAdminJSONHeaders(w)
	_ = json.NewEncoder(w).Encode(g.buildAdminTargets())
}
