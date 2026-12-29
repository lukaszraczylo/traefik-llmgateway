// Response types of the /admin/api/* routes.

/** Mirrors Go's LimitsConfig (llmgateway.go) — every field is 0/omitted when unlimited. */
export interface LimitsConfig {
  requestsPerMinute?: number
  requestsPerDay?: number
  tokensPerMinute?: number
  tokensPerDay?: number
  tokensPerMonth?: number
  costPerDayUSD?: number
  costPerMonthUSD?: number
  pacing?: PacingConfig
}

/** LimitKey is the numeric LimitsConfig fields — everything except the nested pacing block. */
export type LimitKey = Exclude<keyof LimitsConfig, 'pacing'>

/** Mirrors Go's PacingConfig: requests wait up to maxDelay (a Go duration) as minute usage rises from startPct to 100%. */
export interface PacingConfig {
  startPct: number
  maxDelay: string
}

/** Maps a LimitsConfig field name to where its effective value came from: "user" or "memberLimits:<group>". */
export type LimitSources = Partial<Record<keyof LimitsConfig, string>>

/** One model's day-window attempt and failure counters (no minute window). */
export interface AdminModelRateView {
  attemptsDay: number
  failuresDay: number
}

/** Resolved model metadata. undefined means unknown; a present 0 is a known value. Never test truthiness. */
export interface AdminModelMetaView {
  contextTokens?: number
  inputPerMTokUsd?: number
  outputPerMTokUsd?: number
  /** Explicit modelMeta.vision; absent when unset (unknown). */
  vision?: boolean
}

/**
 * One stream state's average latency from this replica's in-process metrics. undefined means no
 * observation.
 */
export interface AdminLatencyView {
  avgTtfbMs?: number
  avgDurationMs?: number
  count?: number
}

/**
 * Count of one non-reported usage kind. "estimated": a non-streaming response without usage, so prompt
 * tokens are estimated (bytes / 4) and completion billed 0. "unbilled": a stream without usage, billed 0
 * tokens. Present only for a kind that was seen.
 */
export interface AdminProvenanceView {
  requests: number
  tokens: number
}

/** The three discovery circuit-breaker states AdminProviderView.healthState and AdminCatalogProvider.healthState both carry (see AdminProviderView.healthState's own doc comment). Named so both interfaces reference the same union instead of two copies drifting apart. */
export type ProviderHealthState = 'closed' | 'open' | 'half-open'

export interface AdminProviderView {
  name: string
  type: string
  baseUrl: string
  lastRefresh: string
  lastErr?: string
  /** modelBaseUrls upstreams whose discovery failed while the provider stayed healthy (admin.go: adminProviderView.UpstreamErrors). */
  upstreamErrors?: Array<{ upstream: string; error: string }>
  /** Sorted explicit∪discovered model ids (admin.go: adminProviderView.Models) — always an array, never omitted, even when empty. */
  models: string[]
  /** Display labels from the provider's `kinds` config, keyed by model id or endpoint path (admin.go: adminProviderView.Kinds). */
  kinds?: Record<string, string>
  /** pathBaseUrls keys (admin.go: adminProviderView.Endpoints) — display-only rows, not routable models. */
  endpoints?: string[]
  modelCount: number
  modelMeta: Record<string, AdminModelMetaView>
  /** Lets the UI tell "discovery off" from "not refreshed yet"; both have a zero lastRefresh. */
  discoveryEnabled: boolean
  /**
   * The discovery circuit breaker only, not request health: a provider whose model listing fails reads
   * 'open' although completions work.
   */
  healthState: ProviderHealthState
  /** Next half-open probe; zero time unless 'open'. */
  openUntil: string
  attemptsDay: number
  failuresDay: number
  attemptsMinute: number
  failuresMinute: number
  /** Per-model breakdown of the counters above, keyed by upstream model id — always present (possibly empty), never omitted. */
  modelRates: Record<string, AdminModelRateView>
  /**
   * Per replica and in process, not fleet-wide. For non-streaming, avgTtfbMs is about avgDurationMs,
   * which grows with output length: never average the two states or show one unlabeled.
   */
  latency?: Partial<Record<'streaming' | 'non-streaming', AdminLatencyView>>
  /** Per replica; keyed 'estimated' or 'unbilled' only, undefined when neither occurred. */
  provenance?: Partial<Record<'estimated' | 'unbilled', AdminProvenanceView>>
}

export interface AdminRedisView {
  lastErrAt: string
  lastErr?: string
  configured: boolean
}

export interface AdminCacheView {
  ttl?: string
  enabled: boolean
}

export interface AdminRetryView {
  backoff?: string
  enabled: boolean
  attempts?: number
}

export interface AdminGroupView {
  limits?: LimitsConfig
  name: string
  memberCount: number
}

/** One tier of a smart router (admin_routers.go: adminRouterTierView). */
export interface AdminRouterTierView {
  name: string
  models: string[]
  minScore: number
}

/** One keyword rule of a smart router (admin_routers.go: adminRouterRuleView). */
export interface AdminRouterRuleView {
  tier: string
  keywords: string[]
}

/** A named request count (admin_routers.go: adminRouterCountView). */
export interface AdminRouterCountView {
  name: string
  count: number
}

/** One tier-to-tier escalation count (admin_routers.go: adminRouterEscalationView). */
export interface AdminRouterEscalationView {
  from: string
  to: string
  count: number
}

/** One live-tier by shadow-tier matrix cell (admin_routers.go: adminRouterShadowView). */
export interface AdminRouterShadowView {
  live: string
  shadow: string
  count: number
}

/** Finished requests by first attempted tier, routing reason and outcome (admin_routers.go: adminRouterOutcomeView). */
export interface AdminRouterOutcomeView {
  tier: string
  reason: string
  outcome: 'ok' | 'error' | 'escalated' | 'bad' | 'slow'
  count: number
}

/** One heuristic-tier by model-tier decision cell (admin_routers.go: adminRouterDecisionTierView). */
export interface AdminRouterDecisionTierView {
  heuristic: string
  model: string
  count: number
}

/** Decision-model settings of a router (admin_routers.go: adminRouterDecisionView); absent when not configured. */
export interface AdminRouterDecisionView {
  provider: string
  path: string
  mode: 'live' | 'shadow'
  timeout: string
  /** Minimum model probability in per-mille. */
  minProb: number
  /** Score distance from a tier boundary in per-mille that triggers a call. */
  band: number
}

/** Router counters (admin_routers.go: adminRouterStatsView); scope "shared" sums all gateway instances this month, "instance" is this process since start. */
export interface AdminRouterStatsView {
  scope: 'shared' | 'instance'
  requests: number
  tiers: AdminRouterCountView[]
  reasons: AdminRouterCountView[]
  escalations: AdminRouterEscalationView[]
  /** Non-zero cells of the live-by-shadow tier matrix; empty without shadowWeights. */
  shadow: AdminRouterShadowView[]
  /** New asks only, by the tiers of the two scores alone; absent on an older gateway. */
  shadowAsks?: AdminRouterShadowView[]
  outcomes: AdminRouterOutcomeView[]
  /** Non-zero heuristic-by-model cells; empty without a decision block. */
  decision?: AdminRouterDecisionTierView[]
  /** One row per decision outcome, zeros included; empty without a decision block. */
  decisionOutcomes?: AdminRouterCountView[]
}

/** One tier's calibration offset: points its threshold sits below the configured minScore. */
export interface AdminRouterDeltaView {
  tier: string
  delta: number
}

/** Calibration state of one router (admin_routers.go: adminRouterCalibrationView). Shadow offsets are computed, not applied. */
export interface AdminRouterCalibrationView {
  mode: 'off' | 'shadow' | 'live'
  delta: AdminRouterDeltaView[]
  maxLower: number
  maxRaise: number
  freeze: boolean
}

/** Settings of adaptive selection; present only when selection is "adaptive". */
export interface AdminRouterAdaptiveView {
  explorePct: number
  windowHours: number
  latencyWeightPct: number
  loopAffinity: boolean
}

/** One configured smart router, read-only (admin_routers.go: adminRouterView). */
export interface AdminRouterView {
  name: string
  defaultTier: string
  /** Floor tier for requests with tools; absent when unset. */
  toolsMinTier?: string
  /** True when the router has shadowWeights or shadowClassifier, so the matrix is meaningful even when empty. */
  shadowEnabled: boolean
  /** Live classifier: "v1" or "v2". */
  classifier: string
  /** "v2" when the router scores each request with v2 beside a v1 live classifier; absent otherwise. */
  shadowClassifier?: string
  /** True when v2 also scores the end of an ask longer than askTextCap. */
  askTextTail: boolean
  /** True when a tool result counts as failed by is_error or by the shape of its lines. */
  toolFailAnchored: boolean
  /** True when a length cut at the client's own cap is no evidence about the model. */
  capCutNeutral: boolean
  /** True when a stream is timed to its first output, not its first byte. */
  firstOutputSignal: boolean
  firstOutputDeadline: boolean
  /** True when the session pin leaves out the risk margin; absent when the router keeps no session. */
  pinIgnoresMargin?: boolean
  /** Highest percent of asks that reach the top tier by score; absent when off. */
  targetTopShare?: number
  /** v2 risk margin in hundredths of a sigma. */
  riskZ: number
  /** Go duration after which a slow upstream attempt escalates; absent when unset. */
  firstByteTimeout?: string
  selection: string
  adaptive?: AdminRouterAdaptiveView
  calibration: AdminRouterCalibrationView
  /** True when a saturated tier starts score-routed requests one tier lower. */
  saturationDowngrade: boolean
  downgradeBand: number
  /** Requests started one tier lower because their tier was saturated. */
  downgraded: number
  /** True when a router whose every attempt was slow tries one tier below its first attempted tier. */
  timeoutFallback: boolean
  /** Requests that took the extra timeout-fallback attempt. */
  fellBack: number
  tiers: AdminRouterTierView[]
  keywordRules: AdminRouterRuleView[]
  maxAttempts: number
  contextEscalation: boolean
  /** Advertised context window in tokens; absent when no target declares one. */
  contextTokens?: number
  decision?: AdminRouterDecisionView
  stats?: AdminRouterStatsView
}

export interface AdminAliasView {
  alias: string
  target: string
  /** Canonical `provider/model` id the target resolves to; absent while it resolves to no known model. */
  resolvedTarget?: string
  /** Inherited from the target unless the alias has its own modelMeta. */
  modelMeta: AdminModelMetaView
}

/**
 * Opt-in admin stats features. Gate fetches on these: e.g. with userModelStats off, the usermodel totals
 * answer 404.
 */
export interface AdminFeaturesView {
  userModelStats: boolean
  latencyStats: boolean
  cacheStats: boolean
  lastSeen: boolean
  failover: boolean
}

/** Model-count breakdown by billing price source across the catalog (admin.go: adminPricingSummaryView) — the Home page's "N unpriced models" warning reads `unpriced` directly. */
export interface AdminPricingSummary {
  override: number
  builtin: number
  litellm: number
  free: number
  unpriced: number
}

/** GET /admin/api/overview (admin.go: adminOverviewResponse). */
export interface AdminOverviewResponse {
  version: string
  /** The replica that answered. Latency, provenance and discovery health are per replica. */
  replica: string
  /** instance is the gateway's own configured name (g.name), distinct from replica — the deployment's logical identity vs. which pod happened to answer. */
  instance: string
  /** Warnings logged while the middleware was built; never nil. */
  warnings: string[]
  /** Count of warnings beyond configWarningsCap. */
  warningsDropped?: number
  providers: AdminProviderView[]
  groups: AdminGroupView[]
  aliases: AdminAliasView[]
  routers?: AdminRouterView[]
  redis: AdminRedisView
  cache: AdminCacheView
  retry: AdminRetryView
  features: AdminFeaturesView
  pricing: AdminPricingSummary
}

export interface AdminUsageEntryView {
  limits?: LimitsConfig
  /** Users only: each set limits field's origin, "user" or "memberLimits:<group>" (admin.go: adminUsageEntryView.LimitSources). */
  limitSources?: LimitSources
  /** Groups only: the per-member default each member user inherits. */
  memberLimits?: LimitsConfig
  kind: string
  id: string
  groupName?: string
  /**
   * Every group of a user; groupName is only the first. Membership checks must read `groups ??
   * [groupName]`.
   */
  groups?: string[]
  /** Group entries only: the configured globs as written; empty means unrestricted. */
  providers?: string[]
  models?: string[]
  mcpServers?: string[]
  agents?: string[]
  requestsPerMinute: number
  /** Live minute-window tokens (uncached input + output); 0 when the scope has no tokensPerMinute limit. */
  tokensPerMinute?: number
  requestsPerDay: number
  tokensInPerDay: number
  tokensOutPerDay: number
  tokensInPerMonth: number
  tokensOutPerMonth: number
  costPerDayMicroUsd: number
  costPerMonthMicroUsd: number
  /** Fleet-wide count of requests denied by a limit today, from the store, not the Prometheus counter. */
  rejectionsPerDay: number
  /** Limit-exempt requests this month (limitExemptKinds); they count in no limit. */
  exemptRequestsPerMonth?: number
  storeDown?: boolean
  /**
   * Unix seconds, updated at most once per 60s per replica. 0 or omitted means never seen or lastSeen
   * off.
   */
  lastSeen?: number
}

/** GET /admin/api/usage (admin.go: adminUsageResponse). */
export interface AdminUsageResponse {
  users: AdminUsageEntryView[]
  groups: AdminUsageEntryView[]
  total: AdminUsageEntryView
}

/** The four metric values GET /admin/api/usage/history accepts. */
export type HistoryMetric = 'req' | 'tokin' | 'tokout' | 'cost'

/** The three window values GET /admin/api/usage/history accepts. */
export type HistoryWindow = 'hour' | 'day' | 'month'


/**
 * A ranked model: `id` names the provider that served the traffic. The detail fields exist only with
 * `detail=1`. An id with any non-zero total is listed, so `free` tells a free model from one without cost
 * data.
 */
/** The billing rule that priced a model. A ':free' suffix only changes the display. */
export type PriceSource = 'override' | 'builtin' | 'litellm' | 'free' | 'unpriced'

export interface AdminUsageModelEntry {
  id: string
  value: number
  requests?: number
  tokensIn?: number
  tokensOut?: number
  costMicroUsd?: number
  free?: boolean
  /** Cache hits/savings for this model today — present only when `detail=1` AND AdminFeaturesView.cacheStats is on (admin.go). cacheSavedMicroUsd is micro-USD, same unit as costMicroUsd. */
  cacheHits?: number
  cacheSavedMicroUsd?: number
  /** Provider prompt-cache usage — `detail=1` only (admin.go). Read/write are input-token counts; saved is micro-USD vs full input price. */
  promptCacheReadTokens?: number
  promptCacheWriteTokens?: number
  promptCacheSavedMicroUsd?: number
  /** Count of 402 (unpriced-refusal) responses for this model today — `detail=1` only (admin.go). */
  r402?: number
  /** This model's billing price source — `detail=1` only (admin.go). */
  priceSource?: PriceSource
}

/**
 * Only models with non-zero usage are returned: empty means nothing used, not nothing configured. A
 * failed store read is a 503.
 */
export interface AdminUsageModelsResponse {
  metric: string
  window: string
  /** Buckets summed, ending at the offset; always echoed. */
  span: number
  /** True when the request set detail=1. */
  detail?: boolean
  models: AdminUsageModelEntry[]
  /** Buckets the span is shifted back; 0 ends now. */
  offset: number
}

/** One MCP-server or agent target's current-window request counters (admin.go: adminTargetCountersView) — requests only, no tokens or cost. */
export interface AdminTargetCountersView {
  requestsPerMinute: number
  requestsPerDay: number
  requestsPerMonth: number
}

/**
 * Health from real traffic ('traffic') or a lazy probe ('probe'). 'unknown' with lastCheck set means
 * observed but never successful; without it, never observed.
 */
export interface AdminTargetHealthView {
  state: 'healthy' | 'unhealthy' | 'unknown'
  lastCheck?: string
  lastError?: string
  consecutiveFailures: number
  latencyMs?: number
  source?: 'probe' | 'traffic'
}

/** `access`: null or undefined means every group, [] none, else the named groups. */
export interface AdminTargetView {
  name: string
  url: string
  access?: string[] | null
  counters: AdminTargetCountersView
  /** See AdminTargetHealthView's own doc comment (feat/target-health) — always present, unlike access above. */
  health: AdminTargetHealthView
}

/** GET /admin/api/targets (admin.go: adminTargetsResponse). */
export interface AdminTargetsResponse {
  mcpServers: AdminTargetView[]
  agents: AdminTargetView[]
}

/** AdminEventView.kind also accepts other strings: a newer server may add kinds. */
export type AdminEventKind =
  | 'rate_limit'
  | 'budget'
  | 'store_down'
  | 'upstream'
  | 'timeout'
  | 'unpriced'
  | 'capacity'
  | 'paced'
  | 'router_escalation'
  | 'router_timeout_fallback'

/** One event. message is fixed or sanitized text, never a raw body, header or credential. */
export interface AdminEventView {
  time: string
  /** Which replica recorded this event — admin.go's g.replica, same value AdminOverviewResponse.replica carries for this replica's own poll. */
  replica: string
  instance?: string
  user?: string
  group?: string
  model?: string
  provider?: string
  route: string
  kind: AdminEventKind | string
  message: string
  status?: number
  /** The gateway's id of the request behind the event, absent when no single request caused it. */
  requestId?: string
}

/** 'replica' means this replica's ring, not the fleet; `degraded` when Redis is configured but failed. */
export interface AdminEventsResponse {
  /** Newest first, never nil. */
  events: AdminEventView[]
  source: 'redis' | 'replica'
  replica: string
  /** The ring's fixed capacity (events.go: eventRingCap) — lets the view show "showing N of capacity" rather than a bare list length. */
  capacity: number
  degraded?: boolean
}
/** Series aligned on `buckets`. `unknown` lists scope ids that did not resolve. */
export interface AdminSeriesResponse {
  metric: string
  window: HistoryWindow
  span: number
  offset: number
  /** Oldest first — the same chronological order formatBucketLabel (lib/format.ts) already expects. */
  buckets: string[]
  series: { scope: string; points: number[] }[]
  unknown: string[]
}

/** The five aggregation kinds GET /admin/api/usage/totals accepts (admin.go: adminTotalsResponse.Kind). */
export type TotalsKind = 'user' | 'group' | 'usermodel' | 'modeluser' | 'targetcaller'

/** Ranked totals. All-zero rows are dropped; `truncated` means `limit` cut non-zero rows. */
export interface AdminTotalsResponse {
  kind: TotalsKind
  window: HistoryWindow
  span: number
  offset: number
  metrics: string[]
  /** id is a bare user/group/model id for kind 'user'/'group', or a composite id ("targetcaller": "mcp/fetch/alice") for the compound kinds — see admin.go's own id-building for the exact join rule per kind. */
  rows: { id: string; values: Record<string, number> }[]
  truncated?: boolean
}

/** The two `kind` values GET /admin/api/performance accepts, and the two windows it supports — a strict subset of HistoryWindow (no 'month': performance is a live-operations view, not a monthly rollup). */
export type PerfKind = 'provider' | 'model'
export type PerfWindow = Extract<HistoryWindow, 'hour' | 'day'>

/**
 * Percentiles need latency stats and an observation; undefined is not 0. With `overflow` they are lower
 * bounds.
 */
export interface AdminPerfRow {
  id: string
  p50Ms?: number
  p95Ms?: number
  p99Ms?: number
  ttfbP50Ms?: number
  ttfbP95Ms?: number
  count: number
  attempts: number
  failures: number
  timeouts?: number
  failovers?: number
  overflow?: boolean
}

/** `buckets` and `points` come only with series=1 for one id. `rows` is omitted when empty: default to []. */
export interface AdminPerfResponse {
  kind: PerfKind
  window: PerfWindow
  span: number
  offset: number
  rows?: AdminPerfRow[]
  buckets?: string[]
  points?: AdminPerfRow[]
  latencyEnabled: boolean
}

/**
 * inputPerMTokUsd and outputPerMTokUsd are the billed rates of priceSource, undefined for 'free' and
 * 'unpriced'. contextTokens is a separate display value.
 */
export interface AdminCatalogModel {
  id: string
  model: string
  contextTokens?: number
  inputPerMTokUsd?: number
  outputPerMTokUsd?: number
  priceSource: PriceSource
  /** True for a ':free' suffix model (routes_unified.go) — display-only relabeling; billing still follows `priceSource` unchanged. */
  displayFree?: boolean
  /** Operator label from the provider's `kinds` map (for example 'reranking'); absent for an ordinary model. */
  kind?: string
  /** True for a pseudo-model row built from a `pathBaseUrls` key — not a routable model, never priced. */
  endpoint?: boolean
  aliases?: string[]
  /** Smart routers that list this model as a target (admin_catalog.go: adminCatalogModel.Routers). */
  routers?: string[]
}

/** One provider in the catalog. */
export interface AdminCatalogProvider {
  lastRefresh: string
  openUntil: string
  name: string
  type: string
  healthState: ProviderHealthState
  models: AdminCatalogModel[]
  discoveryEnabled: boolean
}

/** GET /admin/api/catalog: on demand, never polled. */
export interface AdminCatalogResponse {
  providers: AdminCatalogProvider[]
  aliases: AdminAliasView[]
  routers?: AdminRouterView[]
}

/**
 * `source`: inline, file (users.file), anonymous (keyless) or oidc. providers and models are the user's
 * own grant.
 */
export interface AdminConsumerUser {
  limits?: LimitsConfig
  limitSources?: LimitSources
  name: string
  source: 'inline' | 'file' | 'anonymous' | 'oidc'
  groups: string[]
  providers?: string[]
  models?: string[]
  admin?: boolean
}

/** How many of a provider's models a group can reach vs. how many that provider has (admin.go: adminModelAccessCount) — the Access Matrix's per-cell "n/m models" reading. */
export interface AdminModelAccessCount {
  allowed: number
  total: number
}

/**
 * One group and its access. `allowedProviders` is never nil (empty means every provider); `modelAccess`
 * is keyed by provider name.
 */
export interface AdminConsumerGroup {
  limits?: LimitsConfig
  memberLimits?: LimitsConfig
  name: string
  providers?: string[]
  models?: string[]
  mcpServers?: string[]
  agents?: string[]
  passthroughPaths?: string[]
  allowedProviders: string[]
  modelAccess: Record<string, AdminModelAccessCount>
  memberCount: number
}

/** GET /admin/api/consumers. `usersFile` is the path only, never the contents. */
export interface AdminConsumersResponse {
  users: AdminConsumerUser[]
  groups: AdminConsumerGroup[]
  usersFile?: string
}

/**
 * The full config with apiKey and password values redacted and URL credentials stripped; safe to render
 * as is.
 */
export interface AdminConfigResponse {
  config: Record<string, unknown>
  warnings: string[]
  features: AdminFeaturesView
  version: string
}

