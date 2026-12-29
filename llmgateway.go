// Package traefikllmgateway implements a Traefik Yaegi middleware plugin: a
// multi-provider LLM gateway with groups, per-user API keys, request/token/
// cost limits, and an MCP/A2A registry and proxy.
package traefikllmgateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	telemetry "github.com/lukaszraczylo/oss-telemetry"
)

// Config is the plugin configuration from Traefik. A zero or empty limit or
// list means unlimited or all. Pointer fields come first (fieldalignment).
type Config struct {
	// LimitExemptKinds lists request kinds (for example "embedding",
	// "reranking") that no rate limit, budget, pacing or token pre-charge
	// applies to. Exempt requests are still counted in usage. Empty (the
	// default) exempts nothing.
	LimitExemptKinds []string     `json:"limitExemptKinds,omitempty"`
	Redis            *RedisConfig `json:"redis,omitempty"`
	// RequestLog controls the request log. Nil means enabled with no headers.
	RequestLog *RequestLogConfig `json:"requestLog,omitempty"`
	// Messages controls the /v1/messages route.
	Messages *MessagesConfig `json:"messages,omitempty"`
	// GeminiKeyHeaders defaults to true.
	GeminiKeyHeaders *bool `json:"geminiKeyHeaders,omitempty"`
	// Admin gates the read-only admin dashboard; nil or disabled registers no
	// /admin* route.
	Admin *AdminConfig `json:"admin,omitempty"`
	// Metrics gates the Prometheus endpoint; nil or disabled registers no
	// route.
	Metrics    *MetricsConfig           `json:"metrics,omitempty"`
	Pricing    map[string]*ModelPricing `json:"pricing,omitempty"`
	MCPServers map[string]*TargetConfig `json:"mcpServers,omitempty"`
	Agents     map[string]*AgentConfig  `json:"agents,omitempty"`
	Users      *UsersConfig             `json:"users,omitempty"`
	// OIDC admits verified OIDC bearer tokens as per-identity virtual users
	// (oidc_config.go). Nil keeps every route key-only.
	OIDC   *OIDCConfig             `json:"oidc,omitempty"`
	Groups map[string]*GroupConfig `json:"groups,omitempty"`
	// ModelAliases maps an alias id to a target model id. An exact alias wins
	// over any other resolution rule; the target resolves normally.
	ModelAliases map[string]string          `json:"modelAliases,omitempty"`
	Providers    map[string]*ProviderConfig `json:"providers,omitempty"`
	// SmartRouters defines virtual models that route each request to a real
	// model by estimated complexity (validateSmartRouters, smart_router.go).
	// nil/omitted adds no routers and changes no resolution.
	SmartRouters map[string]*SmartRouterConfig `json:"smartRouters,omitempty"`
	// ModelMeta overrides context window and cost per model, keyed by
	// "provider/model" or bare id (the exact form first). It wins over
	// discovery and the built-in table. It changes exposed metadata only,
	// except Free: billing also honours Free (cost 0, known), so that the 402
	// guard and billing agree.
	ModelMeta map[string]*ModelMetaConfig `json:"modelMeta,omitempty"`
	// RequestIDHeader names the request id header; "off" disables it.
	RequestIDHeader string `json:"requestIdHeader,omitempty"`
	// MaxTotalDuration bounds one whole request; empty means no deadline.
	MaxTotalDuration string `json:"maxTotalDuration,omitempty"`
	// BodyReadTimeout bounds the request body read; "0" disables it.
	BodyReadTimeout string `json:"bodyReadTimeout,omitempty"`
	// Breaker configures the discovery circuit breaker; zero fields mean
	// defaults. Failover configures cross-provider failover (failover.go).
	// RequestTimeout is the idle-progress upstream timeout for provider and
	// MCP/A2A calls; empty means 5 minutes, and zero or negative is an error,
	// never "no timeout".
	RequestTimeout string         `json:"requestTimeout,omitempty"`
	Failover       FailoverConfig `json:"failover"`
	Breaker        BreakerConfig  `json:"breaker"`
	// Retry has no omitempty: its Enabled field is the switch, and omitempty
	// has no effect on a struct.
	Retry RetryConfig `json:"retry"`
	// Cache: as Retry.
	Cache CacheConfig `json:"cache"`
	// TargetHealth configures the active probe sweep; passive health tracking
	// is always on.
	TargetHealth TargetHealthConfig `json:"targetHealth"`
	// MaxRequestBytes raises the unified body cap above maxUnifiedRequestBytes
	// (4MiB), up to maxExplicitUnifiedRequestBytes; 0 or less keeps the
	// default. Size maxInFlightBodyRequests and pod memory to match: an
	// adversarial body decodes to about 12x live heap.
	MaxRequestBytes int64 `json:"maxRequestBytes,omitempty"`
	// MaxInFlightBodyRequests caps the requests that are in the body read and
	// decode step at the same time, not the total in flight. 0 self-tunes
	// (defaultBodyAdmissionCap); a positive value wins, up to
	// maxExplicitBodyAdmissionCap.
	MaxInFlightBodyRequests int  `json:"maxInFlightBodyRequests,omitempty"`
	PassthroughUnknown      bool `json:"passthroughUnknown,omitempty"`
	// AllowUnpricedWithCostBudget serves an unpriced model to a caller with a
	// cost budget. By default it is refused: unpriced traffic costs 0, so the
	// budget would never fire. Prefer a "pricing" entry.
	AllowUnpricedWithCostBudget bool `json:"allowUnpricedWithCostBudget,omitempty"`
	// StripClientAnthropicBeta stops POST /v1/messages from forwarding the
	// client's anthropic-beta header to the provider, as native passthrough
	// already does. Without it a tenant can enable beta features on the
	// operator's own Anthropic account. Defaults to false.
	StripClientAnthropicBeta bool `json:"stripClientAnthropicBeta,omitempty"`
	// RequireModelPrefix, when true, makes every model addressable only as
	// "provider/model" or as a ModelAliases id: a bare discovered id is not
	// resolved (404 unknown model) and is not listed by GET /v1/models. It
	// removes the sorted-first bare-id collision winner. Defaults to false.
	RequireModelPrefix bool `json:"requireModelPrefix,omitempty"`
	// ConcurrencyAutodetect, when true, learns each provider's concurrency
	// from overload answers (429/503/504/timeout) and advertises
	// min(MaxConcurrency, learned). Defaults to false.
	ConcurrencyAutodetect bool `json:"concurrencyAutodetect,omitempty"`
	// RateLimitHeaders, when true, writes the minute-window rate-limit
	// headers (x-ratelimit-*, anthropic-ratelimit-*, RateLimit,
	// RateLimit-Policy) for users with a per-minute limit. Defaults to false.
	RateLimitHeaders bool `json:"rateLimitHeaders,omitempty"`
	// MaxBodySlotsPerUser caps one user's body-admission slots; 0 means half of the global slots.
	MaxBodySlotsPerUser int `json:"maxBodySlotsPerUser,omitempty"`
	// MaxConcurrency, when > 0, is advertised on every response as a
	// RateLimit-Policy concurrent-requests quota
	// (draft-ietf-httpapi-ratelimit-headers). The gateway does not queue or
	// reject on it. It wins over any learned value. 0 (the default) sends
	// nothing. Negative values are rejected at construction.
	MaxConcurrency int `json:"maxConcurrency,omitempty"`
}

// ProviderConfig describes one upstream LLM provider.
type ProviderConfig struct {
	// Passthrough gates the native passthrough route "/{provider}/{rest...}".
	// nil or true means on. false makes the prefix an unknown route (404 before
	// auth). It does not affect the MCP/A2A proxy. PromptCache opts into
	// prompt-caching body changes; nil leaves bodies unchanged.
	PromptCache       *PromptCacheConfig `json:"promptCache,omitempty"`
	Thinking          *ThinkingConfig    `json:"thinking,omitempty"`
	Passthrough       *bool              `json:"passthrough,omitempty"`
	Type              string             `json:"type"`
	BaseURL           string             `json:"baseUrl,omitempty"`
	APIKey            string             `json:"apiKey"`
	DiscoveryInterval string             `json:"discoveryInterval,omitempty"`
	// RequestTimeout overrides the global requestTimeout; same format and
	// rules.
	RequestTimeout string `json:"requestTimeout,omitempty"`
	// ModelBaseURLs maps a bare model id (the id sent upstream) to the base
	// URL that serves it, overriding BaseURL for that model. Its keys are
	// declared models of the provider, like Models. Static: never polled by
	// discovery. openai-type providers only. Empty keeps single-upstream
	// behavior.
	ModelBaseURLs map[string]string `json:"modelBaseUrls,omitempty"`
	// PathBaseURLs maps a native passthrough path prefix (e.g. "/v1/decide")
	// to a base URL for requests that name no model in ModelBaseURLs. Longest
	// prefix wins; no match uses BaseURL. openai-type providers only.
	PathBaseURLs map[string]string `json:"pathBaseUrls,omitempty"`
	// Kinds labels a model id or a PathBaseURLs key with a free-form kind
	// (for example "reranking", "decision") for the admin catalog, which
	// groups a provider's rows by kind. Routing, auth and billing never
	// read it; only Config.LimitExemptKinds does. Each PathBaseURLs key also appears in the
	// catalog as an endpoint row.
	Kinds map[string]string `json:"kinds,omitempty"`
	// MetadataPath is an extra discovery endpoint with per-model context
	// lengths (for example LM Studio "/api/v0/models"). openai-type providers
	// only. A failed fetch is not fatal.
	MetadataPath string `json:"metadataPath,omitempty"`
	// EmbeddingsDialect selects the upstream embeddings API. Empty (the
	// default) is OpenAI's POST /v1/embeddings. "workers-ai" calls the
	// native Cloudflare Workers AI endpoint, POST {baseUrl}/run/{model},
	// and unwraps its result envelope; use it for a Workers AI model that
	// the OpenAI-compatible endpoint refuses. openai-type providers only.
	EmbeddingsDialect string `json:"embeddingsDialect,omitempty"`
	// RerankDialect selects the upstream rerank API. Empty (the default) is
	// OpenAI's POST /v1/rerank, forwarded verbatim. "workers-ai" calls the
	// native Cloudflare Workers AI endpoint, POST {baseUrl}/run/{model},
	// translating the request to its "query"/"contexts" shape and its
	// scored envelope back to OpenAI's results list. openai-type providers
	// only.
	RerankDialect string   `json:"rerankDialect,omitempty"`
	Models        []string `json:"models,omitempty"`
	Discovery     bool     `json:"discovery,omitempty"`
}

// GroupConfig describes a group's access and limits. Empty/omitted
// Providers, Models, MCPServers, Agents mean all are allowed.
type GroupConfig struct {
	// Limits is one aggregate budget shared by every member of the group.
	Limits *LimitsConfig `json:"limits,omitempty"`
	// MemberLimits gives each member user their own counter with these
	// values. A user's own non-zero limits field wins per field; a user in
	// several groups gets the strictest non-zero value per field.
	MemberLimits *LimitsConfig `json:"memberLimits,omitempty"`
	// MCPTools maps an mcpServers name to tool name globs; an absent server means all tools.
	MCPTools  map[string][]string `json:"mcpTools,omitempty"`
	Providers []string            `json:"providers,omitempty"`
	Models    []string            `json:"models,omitempty"`
	// Cache overrides cache.enabled for the group; nil inherits. true without a
	// global cache block is an error.
	Cache *bool `json:"cache,omitempty"`
	// CacheTTL overrides cache.ttl for entries this group writes; empty
	// inherits. A bad or non-positive value, or use without a global cache
	// block, is a construction error.
	CacheTTL   string   `json:"cacheTTL,omitempty"`
	MCPServers []string `json:"mcpServers,omitempty"`
	Agents     []string `json:"agents,omitempty"`
	// PassthroughPaths restricts the passthrough paths of the group: path.Match
	// globs against the escaped path after the provider name (for example
	// "v1/files"). Empty allows all.
	//
	// Warning: "*" does not cross "/", and there is no "**". ["*"] denies every
	// multi-segment path.
	PassthroughPaths []string `json:"passthroughPaths,omitempty"`
}

// LimitsConfig holds request/token/cost limits. Zero means unlimited.
type LimitsConfig struct {
	// Pacing delays requests as the per-minute usage approaches the limit.
	// Nil (the default) disables it.
	Pacing            *PacingConfig `json:"pacing,omitempty"`
	RequestsPerMinute int64         `json:"requestsPerMinute,omitempty"`
	RequestsPerDay    int64         `json:"requestsPerDay,omitempty"`
	TokensPerMinute   int64         `json:"tokensPerMinute,omitempty"`
	TokensPerDay      int64         `json:"tokensPerDay,omitempty"`
	TokensPerMonth    int64         `json:"tokensPerMonth,omitempty"`
	CostPerDayUSD     float64       `json:"costPerDayUSD,omitempty"`
	CostPerMonthUSD   float64       `json:"costPerMonthUSD,omitempty"`
}

// PacingConfig slows requests before the hard limit. Once the higher of the
// minute request and token usage fractions passes StartPct, each request waits
// a delay that grows linearly from 0 to MaxDelay at 100%.
type PacingConfig struct {
	// MaxDelay is a Go duration string, greater than 0 and at most 60s.
	MaxDelay string `json:"maxDelay"`
	// StartPct is the usage percentage (1-99) where pacing begins.
	StartPct int64 `json:"startPct"`
	maxDelay time.Duration
}

// UsersConfig combines inline users with an optional file-backed source.
type UsersConfig struct {
	File string `json:"file,omitempty"`
	// AnonymousGroup, when set, serves requests that carry no API key as
	// the reserved user "anonymous" in this group. A presented key that
	// matches no user is still rejected, and the admin API always needs a
	// key. Empty (the default) requires a key on every route.
	AnonymousGroup string        `json:"anonymousGroup,omitempty"`
	Inline         []*UserConfig `json:"inline,omitempty"`
	// AnonymousAcceptAnyKey also serves a key that matches no user as
	// "anonymous", for clients that cannot omit the key. Needs AnonymousGroup.
	AnonymousAcceptAnyKey bool `json:"anonymousAcceptAnyKey,omitempty"`
}

// UserConfig describes one API-key holder.
type UserConfig struct {
	Limits *LimitsConfig `json:"limits,omitempty"`
	Name   string        `json:"name"`
	Group  string        `json:"group"`
	// Groups lists further groups; Group comes first, duplicates are dropped,
	// at least one group is needed, and each must exist.
	//
	// Access is the union of the groups, but one single grant must allow
	// provider and model (no cross-grant use). Each group keeps its own limit
	// scope. mcpServers and agents are unioned; one empty list means all.
	// passthroughPaths is not unioned: one grant must cover provider, path and
	// model. Cache is off if any group says false, else on if any says true;
	// cacheTTL is the smallest positive one.
	Groups []string `json:"groups,omitempty"`
	APIKey string   `json:"apiKey"`
	// APIKeys holds further keys, each with an optional expiry, beside APIKey.
	APIKeys []*APIKeyConfig `json:"apiKeys,omitempty"`
	// OIDCIdentity turns this entry into a per-user override for the OIDC
	// virtual user with that identity: only Name and Limits apply, and the
	// token's group mapping decides membership.
	OIDCIdentity string `json:"oidcIdentity,omitempty"`
	// Providers and Models are the user's personal grant, with group glob
	// rules. It exists only when Providers is non-empty; Models without
	// Providers is an error, because empty providers means every provider. It
	// borrows the primary group's passthroughPaths and has no limits of its
	// own.
	Providers []string `json:"providers,omitempty"`
	Models    []string `json:"models,omitempty"`
	// Admin grants the admin dashboard, also to users from the users file
	// (operator-controlled, trusted). Limits and group rules still apply.
	Admin bool `json:"admin,omitempty"`
}

// RedisConfig configures the distributed limit-state backend.
type RedisConfig struct {
	FailOpen *bool `json:"failOpen,omitempty"`
	// SlowAfter bounds the wait for one limit write; empty means 500ms, "0s" waits for the answer.
	SlowAfter string `json:"slowAfter,omitempty"`
	// SharedState shares circuit-breaker and in-flight state across gateway
	// instances through Redis. nil and false both mean off.
	SharedState *bool  `json:"sharedState,omitempty"`
	Address     string `json:"address"`
	Password    string `json:"password,omitempty"`
	DB          int    `json:"db,omitempty"`
	// PoolSize overrides the Redis pool size; 0 self-tunes
	// (defaultRespPoolSize). Negative or above respPoolConfigMax is an error.
	PoolSize int `json:"poolSize,omitempty"`
	// TLS uses TLS to Redis and verifies the certificate against the Address
	// host. Without it the password, keys and cached bodies are plaintext in
	// transit, so leave it off only when the link is already encrypted.
	TLS bool `json:"tls,omitempty"`
}

// RetryConfig configures same-provider retry on connection errors, 429 and 5xx.
// Disabled by default. Attempts and Backoff are validated only when Enabled.
type RetryConfig struct {
	// Backoff is the first wait; it doubles per retry, up to 2s. Default
	// "250ms".
	Backoff string `json:"backoff,omitempty"`
	// Attempts counts retries after the first try, 1 to 3; default 1.
	Attempts int  `json:"attempts,omitempty"`
	Enabled  bool `json:"enabled,omitempty"`
}

// CacheConfig configures the Redis response cache for non-streaming chat,
// messages, embeddings and rerank requests. Without config.Redis it is disabled
// with a warning, because per-replica caches would diverge.
type CacheConfig struct {
	// TTL is the entry lifetime, default defaultCacheTTL.
	TTL string `json:"ttl,omitempty"`
	// MaxBodyBytes is the largest body that is stored; default
	// defaultCacheMaxBodyBytes, at most maxCacheMaxBodyBytes.
	MaxBodyBytes int  `json:"maxBodyBytes,omitempty"`
	Enabled      bool `json:"enabled,omitempty"`
	// AccountHits charges the usage a cached response originally reported
	// to the user and group that receive the hit, so token and cost
	// budgets also bind repeated identical prompts. Defaults to false: a
	// hit then adds only to the request counters.
	AccountHits bool `json:"accountHits,omitempty"`
	// CacheEmbeddings opts /v1/embeddings responses into the cache. Off by
	// default: a vector body is large and rarely repeats, so it fills the
	// shared Redis for little benefit.
	CacheEmbeddings bool `json:"cacheEmbeddings,omitempty"`
}

// BreakerConfig configures the discovery circuit breaker, driven by discovery
// outcomes only, never by request traffic. It has no Enabled flag: zero fields
// mean defaults. Strings come first (fieldalignment).
type BreakerConfig struct {
	// OpenDuration is the first backoff before a half-open probe; it doubles
	// per failed probe.
	OpenDuration string `json:"openDuration,omitempty"`
	// MaxOpenDuration caps the backoff; it must be >= OpenDuration.
	MaxOpenDuration string `json:"maxOpenDuration,omitempty"`
	// FailureThreshold is the consecutive discovery failures that open the
	// breaker; 0 means the default.
	FailureThreshold int `json:"failureThreshold,omitempty"`
	// SingleDiscoveryRetry retries a failed startup discovery once, not until a model is listed.
	SingleDiscoveryRetry bool `json:"singleDiscoveryRetry,omitempty"`
}

// TargetHealthConfig configures the active probe sweep for MCP and A2A targets.
// Passive recording is always on; Enabled gates only the probes. The string
// comes first (fieldalignment).
type TargetHealthConfig struct {
	// ProbeInterval is the minimum time between sweeps, 10s to 1h; default 60s.
	ProbeInterval string `json:"probeInterval,omitempty"`
	// FailureThreshold is the consecutive failures that mark a target
	// unhealthy, 1 to 100; default 3.
	FailureThreshold int `json:"failureThreshold,omitempty"`
	// Enabled opts into the active probe sweep. false (the default)
	// means no MCP server or A2A agent is ever proactively contacted for
	// health purposes — passive recording from real proxied traffic
	// still runs either way.
	Enabled bool `json:"enabled,omitempty"`
}

// AdminConfig configures the read-only admin dashboard, off by default. A nil
// Stats means every stats flag is off.
type AdminConfig struct {
	Stats   *AdminStatsConfig `json:"stats,omitempty"`
	Enabled bool              `json:"enabled,omitempty"`
}

// AdminStatsConfig opts into two counter families with their own cost. Both
// default to off.
type AdminStatsConfig struct {
	// UserModel counts per (user, model); cardinality grows with both.
	UserModel bool `json:"userModel,omitempty"`
	// Latency counts upstream latency buckets in the account batch.
	Latency bool `json:"latency,omitempty"`
}

// ModelPricing overrides the built-in per-model price table.
// CachedInputPerM and CacheWritePerM price cache-read and cache-write
// prompt tokens; nil falls back to InputPerM.
type ModelPricing struct {
	CachedInputPerM *float64 `json:"cachedInputPerM,omitempty"`
	CacheWritePerM  *float64 `json:"cacheWritePerM,omitempty"`
	// CacheWrite1hPerM prices a one-hour cache write.
	CacheWrite1hPerM *float64 `json:"cacheWrite1hPerM,omitempty"`
	InputPerM        float64  `json:"inputPerM"`
	OutputPerM       float64  `json:"outputPerM"`
}

// ModelMetaConfig overrides one model's metadata. A zero context or cost falls
// through to the next layer. Free sets a known zero cost and excludes non-zero
// costs. A nil Vision uses discovery; unknown counts as capable.
type ModelMetaConfig struct {
	Vision                    *bool `json:"vision,omitempty"`
	ContextTokens             int   `json:"contextTokens,omitempty"`
	InputCostPerMTokMicroUSD  int64 `json:"inputCostPerMTokMicroUsd,omitempty"`
	OutputCostPerMTokMicroUSD int64 `json:"outputCostPerMTokMicroUsd,omitempty"`
	Free                      bool  `json:"free,omitempty"`
}

// TargetConfig is a proxied upstream target (MCP server).
type TargetConfig struct {
	// Headers are added to upstream requests; values accept env: and file:.
	Headers map[string]string `json:"headers,omitempty"`
	URL     string            `json:"url"`
}

// AgentConfig is a proxied A2A agent.
type AgentConfig struct {
	URL  string `json:"url"`
	Card string `json:"card,omitempty"`
}

// CreateConfig returns a Config populated with the plugin's defaults.
func CreateConfig() *Config {
	return &Config{}
}

// Clamp of the self-tuned body admission cap. A slot is held only for read and
// decode, not for the upstream call, so the cap does not limit requests in
// flight. Set MaxInFlightBodyRequests to limit memory further.
const (
	minBodyAdmissionCap = 8
	maxBodyAdmissionCap = 64
)

// Measured through the handler, one adversarial 4MiB body costs about 80-108MB;
// 400 concurrent ones peaked at 1.5GB heap at cap 16, 3.4GB at 32, 6.1GB at 64,
// 21.1GB at 256.
//
// The floor of 8 never binds on a real host, because GOMAXPROCS >= 1 gives at
// least 24. A small pod (1 vCPU, cap 24, about 2.4GB worst case by
// interpolation) needs an explicit MaxInFlightBodyRequests, for example 4-6 for
// 512Mi.

// bodyAdmissionCapPerCPU is the GOMAXPROCS multiplier, sized for a short
// CPU-bound decode.
const bodyAdmissionCapPerCPU = 24

// defaultBodyAdmissionCap is GOMAXPROCS * bodyAdmissionCapPerCPU, clamped.
func defaultBodyAdmissionCap() int {
	n := runtime.GOMAXPROCS(0) * bodyAdmissionCapPerCPU
	if n < minBodyAdmissionCap {
		return minBodyAdmissionCap
	}
	if n > maxBodyAdmissionCap {
		return maxBodyAdmissionCap
	}
	return n
}

// maxExplicitBodyAdmissionCap clamps an explicit override, so that a typo
// cannot remove the bound.
const maxExplicitBodyAdmissionCap = 10_000

// Gateway is the Traefik middleware handler. Pointer-shaped fields come first
// (fieldalignment). One exception: targetHealthLastSweepUnixNano must stay
// first, because 64-bit atomics on armv7 and 386 are aligned only for the first
// word of a struct.
//
//nolint:govet
type Gateway struct {
	next                http.Handler
	events              *eventLog
	idleStreams         *idleStreamSet
	bodyAdmission       chan struct{}
	bodyWaiting         chan struct{}
	unifiedRequestBytes int64
	teeBudget           *teeBudget
	fanoutGate          chan struct{}
	failoverHealth      *requestHealthTracker
	concurrency         *concurrencyLearner
	inflight            *inflightTracker
	targetHealth        *targetHealthTracker
	limiter             *limiter
	registry            *modelRegistry
	adapters            map[string]providerAdapter
	mcpSessionKey       []byte
	cfg                 *Config
	auth                *authStore
	cache               *responseCache
	redisClient         *respClient
	latency             *latencyStore
	firstOutput         *latencyStore
	// holdMax bounds how long a response is held back for its first output.
	holdMax                       time.Duration
	targetClient                  *http.Client
	provenance                    *provenanceStore
	routerStats                   *routerStats
	promptCacheStats              promptCacheStats
	countAllowance                countAllowance
	routerSessions                *routerSessions
	routerLearn                   *routerLearner
	sharedState                   *sharedStateLoop
	tokenCalib                    *smartTokenCalibrator
	parseHitUsage                 func([]byte) usage
	requestOut                    io.Writer
	responses                     *responseStore
	userSlots                     *userSlots
	unauthorizedGate              logGate
	forbiddenGate                 logGate
	unknownModelGate              logGate
	userSlotsGate                 logGate
	maxTotalDuration              time.Duration
	bodyReadTimeout               time.Duration
	name                          string
	replica                       string
	failoverLogGate               logGate
	routerEventGate               logGate
	routerFallbackGate            logGate
	metricsNets                   []*net.IPNet
	configWarnings                []string
	targetHealthCfg               targetHealthConfig
	failover                      failoverConfig
	targetTimeout                 time.Duration
	targetHealthLastSweepUnixNano int64
	configWarningsDropped         int
	warnMu                        sync.Mutex
	targetHealthSweeping          int32
	collectingWarnings            bool
}

// replicaID is os.Hostname, else $HOSTNAME, else "unknown". Under hostNetwork
// all pods of a node share it.
func replicaID() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	if h := os.Getenv("HOSTNAME"); h != "" {
		return h
	}
	return "unknown"
}

// telemetryStartupOnce allows one "plugin loaded" ping per process, because
// Traefik calls New once per route.
var telemetryStartupOnce sync.Once

// sendStartupTelemetry sends one anonymous ping with project name, version and
// timestamp only: no identifiers, config, keys or request data. It does not
// block and returns no error. Only release builds send it. DO_NOT_TRACK=1,
// OSS_TELEMETRY_DISABLED=1 or TRAEFIK_LLMGATEWAY_DISABLE_TELEMETRY=1 turn it
// off (also true, yes, on). README.md documents this.
func sendStartupTelemetry() {
	telemetryStartupOnce.Do(func() {
		if !shouldSendTelemetry(pluginVersion) {
			return
		}
		telemetry.Send(telemetryProjectName, pluginVersion)
	})
}

// telemetryProjectName also gives the opt-out variable name
// TRAEFIK_LLMGATEWAY_DISABLE_TELEMETRY.
const telemetryProjectName = "traefik-llmgateway"

// shouldSendTelemetry is true only for a release-stamped version, never for a
// checkout or test.
func shouldSendTelemetry(version string) bool {
	return version != "" && version != devPluginVersion
}

// New creates the middleware. NOTE: no tail call — Yaegi zeroes
// multi-value tail-call returns across the reflect boundary.
func New(ctx context.Context, next http.Handler, config *Config, name string) (http.Handler, error) {
	g, err := newGateway(ctx, next, config, name)
	if err != nil {
		return nil, err
	}
	// Only after construction succeeds: a rejected config is not an install.
	sendStartupTelemetry()
	return g, nil
}

// Close releases the Redis pool. Traefik calls no close hook on a plugin, so
// only tests and other callers use it; an unclosed gateway can leak up to
// respPoolMax connections.
func (g *Gateway) Close() error {
	g.closeRouterLearning()
	g.sharedState.close()
	if g.redisClient == nil {
		return nil
	}
	return g.redisClient.Close()
}

func newGateway(ctx context.Context, next http.Handler, config *Config, name string) (*Gateway, error) {
	if config == nil || len(config.Providers) == 0 {
		return nil, errors.New("llmgateway: at least one provider must be configured")
	}
	if err := validateTargetURLs(config); err != nil {
		return nil, err
	}
	if config.MaxConcurrency < 0 {
		return nil, errors.New("llmgateway: maxConcurrency must not be negative")
	}
	if err := validateLimitExemptKinds(config.LimitExemptKinds); err != nil {
		return nil, err
	}
	// Reject a bad price at construction, else it silently disables cost
	// budgets.
	if _, err := validatePricing(config.Pricing); err != nil {
		return nil, err
	}
	if err := validateWave2Config(config); err != nil {
		return nil, err
	}
	auth, err := newAuthStore(config)
	if err != nil {
		return nil, err
	}
	g := &Gateway{next: next, name: name, cfg: config, auth: auth, idleStreams: newIdleStreamSet()}
	auth.log = g
	auth.reloadState = g.setReloadWarning
	// Set before any warnf: construction warnings are collected for the admin
	// overview.
	g.replica = replicaID()
	g.collectingWarnings = true

	// Validate failover once.
	failoverCfg, err := validateFailoverConfig(config.Failover)
	if err != nil {
		return nil, err
	}
	g.failover = failoverCfg
	g.failoverHealth = newRequestHealthTracker()
	g.failoverHealth.probeLease = failoverCfg.probeLease
	if config.ConcurrencyAutodetect {
		g.concurrency = newConcurrencyLearner(config.MaxConcurrency)
	}

	// Warn once about failover attempts times retries: they multiply.
	if failoverCfg.enabled && config.Retry.Enabled {
		retries := config.Retry.Attempts
		if retries == 0 {
			retries = defaultRetryAttempts
		}
		if worst := failoverCfg.maxAttempts * (retries + 1); worst > warnComposedOutboundCalls {
			// warnf, so that the overview lists it.
			g.warnf("config: failover.maxAttempts (%d) and retry.attempts (%d) compose to as many as %d outbound provider calls for ONE admitted client request; each consumes the provider quota shared by every tenant of this gateway",
				failoverCfg.maxAttempts, retries, worst)
		}
	}

	// Validate target health once.
	targetHealthCfg, err := validateTargetHealthConfig(config.TargetHealth)
	if err != nil {
		return nil, err
	}
	g.targetHealthCfg = targetHealthCfg
	g.targetHealth = newTargetHealthTracker(targetHealthCfg.failureThreshold)

	// Latency stores exist also with metrics off.
	g.latency = newLatencyStore()
	g.firstOutput = newLatencyStore()
	g.holdMax = defaultHoldMax
	// Provenance store exists also with metrics off.
	g.provenance = newProvenanceStore()
	g.routerStats = newRouterStats()
	g.tokenCalib = newSmartTokenCalibrator()
	g.routerLearn = newRouterLearner()

	// A bad AllowedCIDRs entry is a construction error.
	metricsNets, err := parseMetricsCIDRs(config.Metrics)
	if err != nil {
		return nil, err
	}
	g.metricsNets = metricsNets

	// A metrics.path without "/" can never match, so it is an error. A path
	// under a reserved prefix only warns: it works, and an upgrade must not
	// reject a working config.
	if config.Metrics != nil && config.Metrics.Enabled && config.Metrics.Path != "" {
		if !strings.HasPrefix(config.Metrics.Path, "/") {
			return nil, fmt.Errorf("llmgateway: metrics: path must start with \"/\", got %q", config.Metrics.Path)
		}
		// /v1/models and admin GET paths match before metrics; any other path
		// under a reserved prefix is shadowed by metrics.
		switch {
		case config.Metrics.Path == "/v1/models" || (adminEnabled(config) && isAdminPath(config.Metrics.Path)):
			g.warnf("config: metrics.path %q is matched earlier by another GET route; the metrics endpoint is unreachable at this path", config.Metrics.Path)
		case reservedRoutePrefix(config.Metrics.Path):
			g.warnf("config: metrics.path %q sits at or under a reserved route prefix (%s); metrics is served at this exact path instead of the route normally there — confirm it is intentional", config.Metrics.Path, strings.Join(reservedRoutePrefixes, ", "))
		}
	}

	// 0 means self-tune, never a zero cap. An explicit value is clamped.
	bodyAdmissionCap := defaultBodyAdmissionCap()
	if config.MaxInFlightBodyRequests > 0 {
		bodyAdmissionCap = config.MaxInFlightBodyRequests
		if bodyAdmissionCap > maxExplicitBodyAdmissionCap {
			bodyAdmissionCap = maxExplicitBodyAdmissionCap
		}
	}
	g.bodyAdmission = make(chan struct{}, bodyAdmissionCap)
	g.bodyWaiting = make(chan struct{}, maxBodyWaiters)
	g.userSlots = newUserSlots(config.bodySlotsPerUser(bodyAdmissionCap))
	// Both parse: validateWave2Config checked them.
	g.maxTotalDuration, _ = config.maxTotalDuration()
	g.bodyReadTimeout, _ = config.bodyReadTimeout()
	g.responses = newResponseStore()
	g.unifiedRequestBytes = maxUnifiedRequestBytes
	if config.MaxRequestBytes > 0 {
		g.unifiedRequestBytes = config.MaxRequestBytes
		if g.unifiedRequestBytes > maxExplicitUnifiedRequestBytes {
			g.unifiedRequestBytes = maxExplicitUnifiedRequestBytes
		}
	}
	g.teeBudget = newTeeBudget(maxAccountingTeeTotalBytes)
	g.fanoutGate = make(chan struct{}, mcpFederatedFanoutGlobalConcurrency)

	if config.Users != nil && config.Users.File != "" {
		if err = attachUsersFile(auth, config.Users.File, g); err != nil {
			return nil, err
		}
	}

	// One Redis client serves the limiter and the response cache.
	if config.Redis != nil && config.Redis.SharedState != nil && *config.Redis.SharedState && config.Redis.Address == "" {
		return nil, errors.New("llmgateway: redis: sharedState requires redis.address")
	}
	redisClient, err := buildRedisClient(config.Redis)
	if err != nil {
		return nil, err
	}
	g.redisClient = redisClient
	lim := newConfiguredLimiter(config, redisClient)
	lim.logf = g.errorf
	g.limiter = lim
	if sharedStateEnabled(config.Redis) {
		g.sharedState = newSharedStateLoop(lim.store, lim.spawn, g.errorf)
	}
	// The event log shares redisClient and the limiter's bounded spawn, so its
	// writes compete with provider-attempt writes in one pool.
	if redisClient != nil && auth.oidcAuth != nil {
		// spawn reads lim.spawn per call, so a later swap of it applies.
		auth.oidcRegistry = newOIDCRegistry(redisClient, func() time.Time { return auth.nowFn() }, func(f func()) { lim.spawn(f) }, g.errorf, 4*auth.oidc.maxUsers)
	}
	g.events = &eventLog{
		ring:     &eventRing{},
		client:   redisClient,
		replica:  g.replica,
		instance: g.name,
		nowFn:    time.Now,
		spawn:    lim.spawn,
		logf:     g.errorf,
	}

	cache, err := buildResponseCache(config.Cache, redisClient, g.logf, g.warnf, g.errorf)
	if err != nil {
		return nil, err
	}
	g.cache = cache
	var sessionStore routerStateStore
	if redisClient != nil {
		sessionStore = redisClient
	}
	g.routerSessions = newRouterSessions(sessionStore, lim.spawn, lim.now, g.errorf)

	adapters, err := buildAdapters(config)
	if err != nil {
		return nil, err
	}
	g.adapters = adapters
	sessionKey, err := deriveMCPSessionKey(config)
	if err != nil {
		return nil, fmt.Errorf("llmgateway: mcp session key: %w", err)
	}
	g.mcpSessionKey = sessionKey
	if sessionKey == nil && len(config.MCPServers) > 0 {
		g.warnf("mcp session ids are not bound to a user: no provider apiKey or MCP server credential is configured")
	}
	warn := func(msg string) { g.warnf("%s", msg) }
	for _, adapter := range adapters {
		var a *anthropicAdapter
		var ok bool
		a, ok = adapter.(*anthropicAdapter)
		if ok {
			a.warn = warn
		}
		var gem *geminiAdapter
		gem, ok = adapter.(*geminiAdapter)
		if ok {
			gem.warn = warn
		}
	}

	// Warn, do not fail, on a baseUrl that does not parse: existing deployments
	// keep working.
	for name, pc := range config.Providers {
		if pc == nil || pc.BaseURL == "" {
			continue
		}
		// Never include the parse error: it quotes the raw URL with its
		// credential.
		bu, parseErr := url.Parse(pc.BaseURL)
		if parseErr != nil {
			g.warnf("config: provider %q baseUrl does not parse as a URL; the admin dashboard will show it redacted as %q", name, unparseableBaseURLPlaceholder)
			continue
		}
		if bu.User != nil || bu.RawQuery != "" || bu.Fragment != "" {
			g.warnf("config: provider %q baseUrl carries userinfo, a query or a fragment; error text scrubbing is best-effort, so keep credentials in apiKey instead", name)
		}
	}

	// MCP/A2A targets have only the global timeout.
	targetTimeout, err := resolveRequestTimeout(config.RequestTimeout, "requestTimeout")
	if err != nil {
		return nil, err
	}
	g.targetTimeout = targetTimeout
	g.targetClient = newAdapterHTTPClient(targetTimeout)

	registry, err := newModelRegistry(adapters, config, g.errorf)
	if err != nil {
		return nil, err
	}
	// Self-resolving conditions (a model id on two providers) go to warn.
	registry.warn = g.warnf
	// Warm-fill recovery goes to info.
	registry.info = g.logf
	// Do not wrap ctx with one timeout: warmFill gives each provider its own
	// warmFillTimeout, so construction can take N times that.
	registry.warmFill(ctx)
	g.registry = registry
	if routersUseBalancer(registry.routers) {
		g.inflight = newInflightTracker()
	}
	g.wireSharedState(config)
	g.warnRouterSessions()
	g.warnRouterLearning()
	g.warnConfigReferences(ctx)

	// Construction is over; later warnings are not config warnings. Lock
	// warnMu, as noteConfigWarning reads the flag under it.
	g.warnMu.Lock()
	g.collectingWarnings = false
	g.warnMu.Unlock()
	return g, nil
}

// reservedRoutePrefixes are the namespaces that ServeHTTP routes. metrics.path
// under one only warns.
var reservedRoutePrefixes = []string{adminPagePath, "/v1", "/mcp", "/a2a"}

// reservedRoutePrefix reports whether path equals, or sits under, one of
// reservedRoutePrefixes.
func reservedRoutePrefix(path string) bool {
	for _, prefix := range reservedRoutePrefixes {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}

// sharedStateEnabled reports whether redis.sharedState is on.
func sharedStateEnabled(rc *RedisConfig) bool {
	return rc != nil && rc.SharedState != nil && *rc.SharedState && rc.Address != ""
}

func buildRedisClient(rc *RedisConfig) (*respClient, error) {
	if rc == nil {
		return nil, nil
	}
	if rc.Address == "" {
		return nil, errors.New("llmgateway: redis: address must not be empty")
	}
	if rc.DB < 0 {
		return nil, fmt.Errorf("llmgateway: redis: db must not be negative, got %d", rc.DB)
	}
	if rc.PoolSize < 0 {
		return nil, fmt.Errorf("llmgateway: redis: poolSize must not be negative, got %d", rc.PoolSize)
	}
	if rc.PoolSize > respPoolConfigMax {
		return nil, fmt.Errorf("llmgateway: redis: poolSize must not exceed %d, got %d", respPoolConfigMax, rc.PoolSize)
	}

	password, err := resolveSecret(rc.Password)
	if err != nil {
		return nil, fmt.Errorf("llmgateway: redis: %w", err)
	}

	// A zero PoolSize keeps the self-tuned size.
	var client *respClient
	if rc.PoolSize > 0 {
		client = newRESPClientPool(rc.Address, password, rc.DB, rc.PoolSize)
	} else {
		client = newRESPClient(rc.Address, password, rc.DB)
	}
	// Set tls on the client, not through the constructors.
	client.tls = rc.TLS
	return client, nil
}

// newConfiguredLimiter builds the limiter on client, or in memory when nil, and
// sets the stats flags. failOpen defaults to true: a Redis outage must not stop
// the gateway.
func newConfiguredLimiter(config *Config, client *respClient) *limiter {
	var l *limiter
	if client == nil {
		l = newLimiter(nil, true)
	} else {
		failOpen := true
		if config.Redis.FailOpen != nil {
			failOpen = *config.Redis.FailOpen
		}
		l = newLimiter(newRedisStore(client), failOpen)
		// Parses: validateWave2Config checked it.
		l.slowAfter, _ = config.Redis.slowAfter()
	}
	l.statsAdmin = adminEnabled(config)
	if l.statsAdmin && config.Admin.Stats != nil {
		l.statsUserModel = config.Admin.Stats.UserModel
		l.statsLatency = config.Admin.Stats.Latency
	}
	return l
}

// attachUsersFile loads Users.File at construction and enables hot reload. A
// failed load is a construction error.
func attachUsersFile(auth *authStore, path string, log gatewayLogger) error {
	// Stat before load, so that a write between them shows as a change later. A
	// stat error only causes one extra reload.
	info, statErr := os.Stat(path)

	uf := newUsersFile(path)
	initial, err := uf.load()
	if err != nil {
		return fmt.Errorf("llmgateway: cannot load initial users file %q: %w", path, err)
	}
	if err := auth.replaceFileUsers(initial); err != nil {
		return fmt.Errorf("llmgateway: initial users file %q: %w", path, err)
	}

	auth.usersFile = uf
	auth.log = log
	if statErr == nil {
		auth.lastModTime = info.ModTime()
	}
	auth.lastCheck = auth.nowFn()
	return nil
}

// ServeHTTP records and answers one request. finishRequest is deferred first, so that it runs
// after recoverPanic and sees the status of a recovered panic.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	client := r.Context()
	rec, rw, r := g.beginRequest(w, r)
	defer g.finishRequest(rec, client)
	sw := &statusTrackingWriter{ResponseWriter: rw}
	defer recoverPanic(sw, g)
	g.route(sw, r, rec)
	rec.returned = true
}

// route is the internal router.
func (g *Gateway) route(sw *statusTrackingWriter, r *http.Request, rec *requestRecord) {
	if g.cfg.MaxConcurrency > 0 {
		sw.Header().Set(rateLimitPolicyHeader, concurrencyPolicyValue(g.cfg.MaxConcurrency))
	}
	var outerHardening http.Header
	if g.cfg.PassthroughUnknown {
		outerHardening = saveRelayHardeningHeaders(sw.Header())
	}
	if !isAdminPath(r.URL.Path) {
		setRelayHardeningHeaders(sw.Header())
	}
	// Prune only after a real reload, so that removed users stop exporting
	// rejection series.
	if g.auth.maybeReload() {
		g.pruneRejectionsAfterReload()
	}
	// Before any route, so that no handler or log sees a Gemini-style credential.
	r = g.takeGeminiKey(r)
	g.registry.maybeRefresh(r.Context())

	if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
		rec.route = routeModels
		g.handleModels(sw, r)
		return
	}

	if r.Method == http.MethodPost && (r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/v1/embeddings" || r.URL.Path == rerankPath) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			rec.route = routeChatCompletions
		case "/v1/embeddings":
			rec.route = routeEmbeddings
		default:
			rec.route = routeRerank
		}
		u, grp, ok := g.requireAuth(sw, r, false)
		if !ok {
			return
		}
		defer g.guardBody(r, u.name).finish()
		switch r.URL.Path {
		case "/v1/chat/completions":
			g.handleChat(sw, r, u, grp)
		case "/v1/embeddings":
			g.handleEmbeddings(sw, r, u, grp)
		default:
			g.handleRerank(sw, r, u, grp)
		}
		return
	}

	if r.Method == http.MethodPost && r.URL.Path == countTokensPath && g.cfg.Messages.countTokensEnabled() {
		rec.route = routeCountTokens
		u, grp, ok := g.requireAuth(sw, r, true)
		if !ok {
			return
		}
		defer g.guardBody(r, u.name).finish()
		g.handleCountTokens(sw, r, u, grp)
		return
	}

	if r.Method == http.MethodPost && r.URL.Path == messagesPath {
		// Anthropic SDKs send x-api-key, which identify reads too; only the
		// error shape differs.
		rec.route = routeMessages
		u, grp, ok := g.requireAuth(sw, r, true)
		if !ok {
			return
		}
		defer g.guardBody(r, u.name).finish()
		g.handleMessages(sw, r, u, grp)
		return
	}

	if r.Method == http.MethodPost && (r.URL.Path == imagesGenerationsPath || r.URL.Path == audioSpeechPath || r.URL.Path == audioTranscriptionsPath) {
		switch r.URL.Path {
		case imagesGenerationsPath:
			rec.route = routeImages
		case audioSpeechPath:
			rec.route = routeAudioSpeech
		default:
			rec.route = routeAudioTranscriptions
		}
		u, grp, ok := g.requireAuth(sw, r, false)
		if !ok {
			return
		}
		defer g.guardBody(r, u.name).finish()
		switch r.URL.Path {
		case imagesGenerationsPath:
			g.handleImagesGenerations(sw, r, u, grp)
		case audioSpeechPath:
			g.handleAudioSpeech(sw, r, u, grp)
		case audioTranscriptionsPath:
			g.handleAudioTranscriptions(sw, r, u, grp)
		}
		return
	}

	// Admin routes match only when adminEnabled; otherwise they are unknown
	// paths.
	if adminEnabled(g.cfg) && r.Method == http.MethodGet && isAdminPath(r.URL.Path) {
		rec.route = routeAdmin
		g.handleAdmin(sw, r)
		return
	}

	// The metrics route matches only when metricsEnabled.
	if metricsEnabled(g.cfg) && r.Method == http.MethodGet && r.URL.Path == metricsPath(g.cfg) {
		rec.route = routeMetrics
		g.handleMetrics(sw, r)
		return
	}

	if r.Method == http.MethodGet && (r.URL.Path == "/v1/mcp/servers" || r.URL.Path == "/v1/agents") {
		rec.route = routeMCPServers
		if r.URL.Path == "/v1/agents" {
			rec.route = routeAgents
		}
		_, grp, ok := g.requireAuth(sw, r, false)
		if !ok {
			return
		}
		if r.URL.Path == "/v1/mcp/servers" {
			g.handleMCPServers(sw, grp)
		} else {
			g.handleAgents(sw, grp)
		}
		return
	}

	// The federated /mcp is checked before the "/mcp/{name}/..." proxy. A wrong
	// method gets 405 with Allow before auth: the accepted method is not
	// secret.
	if r.URL.Path == federatedMCPPath {
		rec.route = routeMCPFederated
		if r.Method != http.MethodPost {
			sw.Header().Set("Allow", http.MethodPost)
			writeOAIError(sw, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
			return
		}
		u, grp, ok := g.requireAuth(sw, r, false)
		if !ok {
			return
		}
		g.handleMCPFederated(sw, r, u, grp)
		return
	}

	if name, rest, ok := targetRoute(r.URL.EscapedPath(), targetKindMCP); ok {
		rec.route = targetKindMCP
		u, grp, authed := g.requireAuth(sw, r, false)
		if !authed {
			return
		}
		g.handleTargetProxy(sw, r, u, grp, targetKindMCP, name, rest)
		return
	}
	if name, rest, ok := targetRoute(r.URL.EscapedPath(), targetKindAgent); ok {
		rec.route = targetKindAgent
		u, grp, authed := g.requireAuth(sw, r, false)
		if !authed {
			return
		}
		g.handleTargetProxy(sw, r, u, grp, targetKindAgent, name, rest)
		return
	}

	if providerName, rest, ok := passthroughRoute(r.URL.EscapedPath()); ok {
		// A provider with passthrough false falls through to the 404 without
		// auth.
		if _, known := g.adapters[providerName]; known && providerPassthroughEnabled(g.cfg, providerName) {
			rec.route = routePassthrough
			u, grp, ok := g.requireAuth(sw, r, false)
			if !ok {
				return
			}
			g.handlePassthrough(sw, r, u, grp, providerName, rest)
			return
		}
	}

	if g.cfg.PassthroughUnknown {
		// The downstream app owns its own response headers.
		restoreRelayHardeningHeaders(sw.Header(), outerHardening)
		// Not this gateway's request: no log line, no id, no deadline.
		rec.notOurs = true
		rec.releaseResponseID(sw.Header())
		rec.writer.guard.commit()
		g.next.ServeHTTP(sw, r)
		return
	}
	writeOAIError(sw, http.StatusNotFound, "invalid_request_error", "unknown route")
}
