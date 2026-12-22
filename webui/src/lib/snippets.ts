// Config page's ChangeHelper (redesign-plan.md section 3.4): every form
// (LimitsForm, GrantForm, PricingForm, ModelMetaForm, UserForm) funnels
// through this module to build the actual paste-ready text — the ONE place
// that knows the production file's exact shapes (home-cluster namespaces/
// traefik/base/llmgateway/middleware.yaml, users-configmap.yaml), so every
// form's snippet output is provably identical in format, not five
// independent guesses. Group/provider/admin snippets are YAML (lib/
// yaml-emit.ts, nested at spec.plugin.llmgateway.<section>); a user's own
// entry lives in users.json instead, so USER-targeted output is a
// single-line JSON object (new user) or a bare JSON field fragment (adding
// limits/a personal grant to an EXISTING user's line) — never YAML.
//
// Validation lives here too, not in each form component, for the same
// "one place, not five copies" reason: NAME_PATTERN/isValidName (provider
// and group names), isValidNonNegative (every limit/price field), and
// validatePersonalGrant (auth.go's own "models without providers" rejection
// — auth.go ~1006, a user/group with a `models` glob but an EMPTY
// `providers` list can never actually reach any of those models, since
// authorizedProviders is computed first and gates model resolution).
import { emitConfigSnippet, emitYamlFlowMap, emitYamlKey, emitYamlScalar, toYamlValue } from '@/lib/yaml-emit'
import type { YamlValue } from '@/lib/yaml-emit'
import type { LimitKey, LimitsConfig } from '@/types/api'

/** NAME_PATTERN is the operator-facing name rule every provider/group id must satisfy — letters, digits, dot, underscore, hyphen, matching every real name in middleware.yaml (anthropic, gx10-embed, macstudio-rerank, friends, ...) and mirroring the plugin's own path.Match glob-safe charset. */
export const NAME_PATTERN = /^[a-zA-Z0-9._-]+$/

/** isValidName reports whether a provider/group name satisfies NAME_PATTERN — GrantForm/LimitsForm's own `targetKind === 'group'` path, and PricingForm/ModelMetaForm's provider-prefixed model ids indirectly (via NAME_PATTERN-shaped provider segments). NOT for a user name — see isValidUserName below. */
export function isValidName(name: string): boolean {
  return NAME_PATTERN.test(name)
}
/**
 * parseList (reuse-audit.md F12) splits a comma-separated form field into
 * trimmed, non-empty, de-duplicated entries — the ONE shared parser
 * GrantForm.vue's and UserForm.vue's own two identical copies (providers/
 * models/mcpServers/agents, extraGroups) each hand-rolled.
 */
export function parseList(raw: string): string[] {
  const seen = new Set<string>()
  for (const part of raw.split(',')) {
    const trimmed = part.trim()
    if (trimmed) seen.add(trimmed)
  }
  return Array.from(seen)
}

/** listValue parses an edited list field. An untouched entry of `original` stays whole, even when it holds a comma. */
export function listValue(text: string, original: string[] | undefined): string[] {
  if (!original) return parseList(text)
  if (text === original.join(', ')) return original
  const known = original.filter(Boolean).sort((a, b) => b.length - a.length)
  const out = new Set<string>()
  let rest = text.replace(/^[\s,]+/, '')
  while (rest) {
    const hit = known.find((k) => rest.startsWith(k) && /^\s*(,|$)/.test(rest.slice(k.length)))
    const taken = hit ?? rest.split(',')[0]
    out.add(hit ?? taken.trim())
    rest = rest.slice(taken.length).replace(/^[\s,]+/, '')
  }
  return Array.from(out)
}

/**
 * isValidUserName mirrors auth.go's own buildEntry check (~955-975,
 * ground truth): a user name only needs to be non-empty. Go deliberately
 * does NOT apply configNamePattern's provider/mcpServers/agents character
 * restriction (providers.go ~497-502, `^[a-zA-Z0-9._-]+$`) to user names
 * — that pattern exists ONLY because those three kinds get embedded
 * verbatim as a URL path segment (passthroughRoute, targetRoute); a user
 * name is never used as a route path segment anywhere, only as a
 * counter-key component and a JSON field (auth.go's own doc comment,
 * word for word: "Restricting the character set beyond 'non-empty' would
 * risk rejecting a real, currently-working operator-chosen name"). P3
 * item 27: GrantForm.vue/LimitsForm.vue/UserForm.vue used to apply
 * isValidName (NAME_PATTERN) to a user name too, so a real user such as
 * "jan@x" could never get a snippet. userJsonLine/userGrantJsonFragment/
 * userLimitsJsonFragment all go through JSON.stringify for every string
 * field, so relaxing this check to match Go carries no injection risk.
 */
export function isValidUserName(name: string): boolean {
  return name.trim() !== ''
}

/** isValidNonNegative reports whether a limit/price field is a finite, non-negative number — every LimitsConfig/pricing field's own domain (a negative or NaN limit/price is meaningless). Fractions ARE valid here: costPerDayUSD/costPerMonthUSD (LimitsConfig) and inputPerM/outputPerM (ModelPricing) are all Go float64 fields. */
export function isValidNonNegative(n: number): boolean {
  return Number.isFinite(n) && n >= 0
}

/**
 * isValidNonNegativeInt reports whether a count/limit field is a finite,
 * non-negative WHOLE number — the domain LimitsForm.vue's
 * requestsPerMinute/requestsPerDay/tokensPerDay/tokensPerMonth
 * (LimitsConfig, all Go `int64`) and ModelMetaForm.vue's contextTokens
 * (ModelMetaConfig.ContextTokens, Go `int`) actually decode into (P2 item
 * 12): `json.Unmarshal` rejects a fractional value like `1.5` against an
 * int64/int target outright, so a snippet built from an unchecked
 * fraction would fail to apply, not just round unexpectedly.
 */
export function isValidNonNegativeInt(n: number): boolean {
  return Number.isInteger(n) && n >= 0
}

/**
 * validatePersonalGrant mirrors auth.go's own buildEntry rejection
 * (~line 1005-1007, ground truth: redesign-plan.md section 0): a USER's
 * personal `models` glob list with an EMPTY `providers` list is rejected
 * outright — `llmgateway: user %q: personal "models" requires personal
 * "providers"`. This is a USER-ONLY rule (GrantForm.vue must call this
 * only when targetKind === 'user'): a GROUP's own `providers: []` means
 * "every configured provider" (matchesGlob's own empty-means-all
 * contract, auth.go ~487-490) and is applied directly with no such check
 * at group-construction time (auth.go ~763) — a group with `providers: []`
 * and a `models` list is valid config today. For a user's PERSONAL grant
 * specifically, that same empty-means-all reading is the problem, not the
 * fix: it would silently widen the grant to reach every configured
 * provider, including ones no member group of that user covers at all
 * (auth.go's own comment, ~995-1000) — so Go rejects it rather than
 * silently granting more than the operator meant to type. Returns an
 * error string when invalid, null when the grant is acceptable.
 */
export function validatePersonalGrant(providers: string[], models: string[]): string | null {
  if (models.length > 0 && providers.length === 0) {
    return 'A personal grant naming models needs at least one provider too — an empty providers list means EVERY configured provider (not none), so this would silently widen access far beyond what was typed (auth.go rejects it).'
  }
  return null
}

/** LIMITS_FIELD_ORDER is LimitsConfig's own field order (types/api.ts) — the single source of truth every limits snippet (YAML block or JSON fragment) below renders in, so the two never drift relative to each other. */
const LIMITS_FIELD_ORDER: (LimitKey)[] = [
  'requestsPerMinute',
  'requestsPerDay',
  'tokensPerMinute',
  'tokensPerDay',
  'tokensPerMonth',
  'costPerDayUSD',
  'costPerMonthUSD',
]

/** limitsEntries reads only the CONFIGURED (truthy) fields off a LimitsConfig, in canonical order — mirrors lib/format.ts's formatLimits/lib/usage-bars.ts's budgetRatios own "0/omitted means unlimited" convention: an unset limit is never emitted as `0`. */
function limitsEntries(limits: LimitsConfig): [string, number][] {
  const out: [string, number][] = []
  for (const key of LIMITS_FIELD_ORDER) {
    const value = limits[key]
    if (value) out.push([key, value])
  }
  return out
}

type Entry = Record<string, unknown>

const isLimitKey = (key: string): boolean => (LIMITS_FIELD_ORDER as string[]).includes(key)

/** limitsToForm is the text a limits form starts with for a running limits block. */
export function limitsToForm(base: Entry | undefined): Record<LimitKey, string> {
  return Object.fromEntries(LIMITS_FIELD_ORDER.map((key) => [key, base?.[key] === undefined ? '' : String(base[key])])) as Record<LimitKey, string>
}

/** limitsFromForm reads the fields back: blank is cleared, and 0 stays only where the running block holds 0. */
export function limitsFromForm(raw: Record<LimitKey, string>, base: Entry | undefined): LimitsConfig {
  const out: LimitsConfig = {}
  for (const key of LIMITS_FIELD_ORDER) {
    const value = Number(raw[key])
    if (String(raw[key]).trim() !== '' && (value > 0 || (value === 0 && base?.[key] === 0))) out[key] = value
  }
  return out
}

// The form's limits, then the keys of the running block that have no field.
function limitsBody(limits: LimitsConfig, base: Entry | undefined): { [key: string]: YamlValue | undefined } {
  const body: { [key: string]: YamlValue | undefined } = {}
  for (const key of LIMITS_FIELD_ORDER) {
    const value = limits[key]
    if (value || (value === 0 && base?.[key] === 0)) body[key] = value
  }
  for (const [key, value] of Object.entries(base ?? {})) if (!isLimitKey(key)) body[key] = configValue(value)
  return body
}

/** groupLimitsSnippet builds a group's YAML limits block, nested at spec.plugin.llmgateway.groups.<name>.limits — LimitsForm's group-target output. `base` is the running block. */
export function groupLimitsSnippet(groupName: string, limits: LimitsConfig, base?: Entry): string {
  return emitConfigSnippet(['groups', groupName], { limits: limitsBody(limits, base) })
}

/** groupMemberLimitsSnippet builds a group's per-member YAML block at spec.plugin.llmgateway.groups.<name>.memberLimits — each member user gets their own counter with these values. */
export function groupMemberLimitsSnippet(groupName: string, limits: LimitsConfig, base?: Entry): string {
  return emitConfigSnippet(['groups', groupName], { memberLimits: limitsBody(limits, base) })
}

function jsonString(s: string): string {
  return JSON.stringify(s)
}

function jsonStringArray(values: string[]): string {
  return `[${values.map(jsonString).join(', ')}]`
}

/** jsonLimitsObject renders a LimitsConfig as a JSON object literal (no surrounding key) — "{\"requestsPerDay\": 1000}" — the SAME field order/omit-when-unset convention limitsEntries applies for the YAML path, just JSON syntax instead. */
function jsonLimitsObject(limits: LimitsConfig): string {
  const parts = limitsEntries(limits).map(([key, value]) => `${jsonString(key)}: ${value}`)
  return `{${parts.join(', ')}}`
}

/** userLimitsJsonFragment builds the bare `"limits": {...}` field to paste into an EXISTING user's users.json line — LimitsForm's user-target output (a user's own limits live inside their JSON object, not a separate YAML block). */
export function userLimitsJsonFragment(limits: LimitsConfig, base?: Entry): string {
  const parts = Object.entries(limitsBody(limits, base)).map(([key, value]) => `${jsonString(key)}: ${JSON.stringify(value)}`)
  return `"limits": {${parts.join(', ')}}`
}

/** GroupGrant is the four access lists GroupConfig carries (llmgateway.go) — GrantForm's group-target input. */
export interface GroupGrant {
  providers: string[]
  models: string[]
  mcpServers: string[]
  agents: string[]
}

export const GRANT_KEYS = ['providers', 'models', 'mcpServers', 'agents'] as const

/** emptiedGrants names the lists that the snippet makes allow everything: blank in a new group, or emptied by the edit. */
export function emptiedGrants(grant: GroupGrant, base: Entry | undefined): string[] {
  return GRANT_KEYS.filter((key) => grant[key].length === 0 && (!base || (Array.isArray(base[key]) && base[key].length > 0)))
}

/**
 * groupGrantSnippet builds a group's YAML entry at spec.plugin.llmgateway.groups.<name>.
 * A new group gets all four lists. A running group (`base`) keeps every other key, and
 * a list it does not set stays absent.
 */
export function groupGrantSnippet(groupName: string, grant: GroupGrant, base?: Entry): string {
  if (!base) return emitConfigSnippet(['groups', groupName], { ...grant })
  const body = configValue(base) as { [key: string]: YamlValue | undefined }
  const emptied = emptiedGrants(grant, base)
  for (const key of GRANT_KEYS) {
    if (grant[key].length > 0 || emptied.includes(key)) body[key] = grant[key]
  }
  return emitConfigSnippet(['groups', groupName], body)
}

/** userGrantJsonFragment builds the bare `"providers": [...], "models": [...]` fields to paste into an EXISTING user's users.json line — GrantForm's user-target (personal grant) output. An empty list is written only when the running user (`base`) has that list — callers MUST reject the grant first via validatePersonalGrant. */
export function userGrantJsonFragment(grant: { providers: string[]; models: string[] }, base?: Entry): string {
  const parts: string[] = []
  for (const key of ['providers', 'models'] as const) {
    if (grant[key].length > 0 || base?.[key] !== undefined) parts.push(`"${key}": ${jsonStringArray(grant[key])}`)
  }
  return parts.join(', ')
}

/**
 * ModelMeta is a model's modelMeta entry — every field independently
 * optional (ModelMetaConfig, llmgateway.go: `contextTokens`,
 * `inputCostPerMTokMicroUsd`, `outputCostPerMTokMicroUsd`, `free`), mirroring
 * AdminModelMetaView/AdminCatalogModel's own "undefined means unset"
 * convention. ModelMetaForm sets only contextTokens/free — the two fields
 * this webui exposes an editor for (its own doc comment). PricingForm
 * does NOT go through this type or modelMetaSnippet below: per-token
 * price overrides that drive BILLING live in the top-level Config.Pricing
 * map (`spec.plugin.llmgateway.pricing`, ModelPricing{InputPerM,
 * OutputPerM} — see pricingSnippet), a config section entirely distinct
 * from modelMeta's own cost fields, which only drive metadata EXPOSURE
 * (GET /v1/models, Config's own ModelMeta doc comment: "distinct from
 * Pricing above, which drives request cost ACCOUNTING").
 */
export interface ModelMeta {
  contextTokens?: number
  free?: boolean
}

/**
 * modelMetaSnippet builds a model's modelMeta YAML entry as a single-line flow map,
 * e.g. `"gx10-embed/x": { contextTokens: 16384, free: true }`. modelId is always
 * quoted, as in production. Keys of `base` without a field are kept; a field the
 * operator cleared goes, and an explicit 0 or false that was not touched stays.
 */
export function modelMetaSnippet(modelId: string, meta: ModelMeta, base?: Entry): string {
  const body = (configValue(base ?? {}) as { [key: string]: YamlValue | undefined })
  if (meta.contextTokens !== undefined) body.contextTokens = meta.contextTokens
  else if (body.contextTokens !== 0) delete body.contextTokens
  if (meta.free !== undefined) body.free = meta.free
  else if (body.free !== false) delete body.free
  const flow = emitYamlFlowMap(Object.entries(body))
  return ['spec:', '  plugin:', '    llmgateway:', '      modelMeta:', `        ${JSON.stringify(modelId)}: ${flow}`].join('\n')
}

/** ModelPricingOverride mirrors ModelPricing exactly (llmgateway.go: `InputPerM float64 json:"inputPerM"`, `OutputPerM float64 json:"outputPerM"`) — the billing-authoritative per-token price override, keyed by canonical model id under the top-level Config.Pricing map. Both fields are required together (PricingForm.vue's own validation): a one-sided override has no billing meaning. */
export interface ModelPricingOverride {
  inputPerM: number
  outputPerM: number
}

/**
 * pricingSnippet builds one model's entry in the top-level `pricing` map
 * (`spec.plugin.llmgateway.pricing.<id>`, Config.Pricing/ModelPricing,
 * llmgateway.go) as a single-line flow map — matching examples/
 * kubernetes.yaml's own real shape exactly: `gpt-5-mini: {inputPerM: 0.25,
 * outputPerM: 2.0}`. Hand-built at `pricing`'s own fixed depth, the same
 * convention modelMetaSnippet above follows for its own sibling top-level
 * map — a flow map is a single line, not a further nested block, so it is
 * not routed through emitConfigSnippet's generic recursive block
 * renderer.
 */
export function pricingSnippet(modelId: string, pricing: ModelPricingOverride, base?: Entry): string {
  const kept = configValue(base ?? {}) as { [key: string]: YamlValue | undefined }
  const flow = emitYamlFlowMap(Object.entries({ ...kept, inputPerM: pricing.inputPerM, outputPerM: pricing.outputPerM }))
  // Conditional (yaml-emit.ts's own emitYamlKey), NOT always-quoted —
  // unlike modelMetaSnippet's own convention above: examples/
  // kubernetes.yaml's real "pricing:" entry (line 146, read this session)
  // is `gpt-5-mini: {inputPerM: 0.25, outputPerM: 2.0}`, a bare id with
  // no quotes, so pricing does NOT share modelMeta's "always quote"
  // production convention — it follows the general rule instead.
  return ['spec:', '  plugin:', '    llmgateway:', '      pricing:', `        ${emitYamlKey(modelId)}: ${flow}`].join('\n')
}

/** API_KEY_PLACEHOLDER is UserForm's default apiKey field value before the operator clicks "Generate" — visibly a placeholder, never mistaken for a real key (Q10, redesign-plan.md DECISIONS: "browser key generation offered, placeholder by default"). */
export const API_KEY_PLACEHOLDER = 'sk-llmgw-REPLACE_ME'

/** generateApiKey produces a real random bearer token client-side: 32 bytes from the Web Crypto CSPRNG, base64url-encoded — the same byte length and character set as the production tokens in users-configmap.yaml (openssl rand -hex 24 there is 24 bytes/48 hex chars; 32 raw bytes here is a comparable-or-stronger entropy budget, base64url rather than hex purely for a shorter pasted string). Never sent anywhere — ChangeHelper only ever displays it for the operator to copy into their own users.json edit. */
export function generateApiKey(): string {
  const bytes = crypto.getRandomValues(new Uint8Array(32))
  let binary = ''
  for (const b of bytes) binary += String.fromCharCode(b)
  const base64 = btoa(binary)
  return `sk-llmgw-${base64.replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')}`
}

/** UserSnippetInput is UserForm's full input shape — mirrors AdminConsumerUser (types/api.ts) plus the two config-only fields (groups plural, limits) that view never carries but users.json itself supports. */
export interface UserSnippetInput {
  name: string
  apiKey: string
  /** Single primary group — production's own convention (users-configmap.yaml: every existing user sets exactly this field). Mutually exclusive with `groups` in practice (userJsonLine emits whichever is set; a caller offering both is a UserForm UI bug, not something this function arbitrates). */
  group?: string
  /** Multi-group membership (newer plugin support, mirrors AdminUsageEntryView.groups' own multi-group doc comment) — used instead of `group` when the operator selects more than one. */
  groups?: string[]
  providers?: string[]
  models?: string[]
  limits?: LimitsConfig
  admin?: boolean
}

/**
 * userJsonLine builds one users.json array entry as a single-line JSON
 * object — GOLDEN-STRING matched against users-configmap.yaml's own real
 * entries, e.g. `{"name": "barteq", "apiKey": "sk-friend-...", "group":
 * "friends", "providers": ["gx10"]}`: key order name, apiKey, group,
 * groups, providers, models, limits, admin (redesign-plan.md section 3.4),
 * `": "` after every key and `", "` between fields (NOT JSON.stringify's
 * own no-space-after-colon default — production's own file has the space),
 * only present/truthy fields emitted, `admin` only ever appears as the
 * literal `true` (an admin:false entry is simply omitted, matching every
 * non-admin user in the production file).
 */
export function userJsonLine(user: UserSnippetInput): string {
  const parts: string[] = [`"name": ${jsonString(user.name)}`, `"apiKey": ${jsonString(user.apiKey)}`]
  if (user.group) parts.push(`"group": ${jsonString(user.group)}`)
  if (user.groups && user.groups.length > 0) parts.push(`"groups": ${jsonStringArray(user.groups)}`)
  if (user.providers && user.providers.length > 0) parts.push(`"providers": ${jsonStringArray(user.providers)}`)
  if (user.models && user.models.length > 0) parts.push(`"models": ${jsonStringArray(user.models)}`)
  if (user.limits && limitsEntries(user.limits).length > 0) parts.push(`"limits": ${jsonLimitsObject(user.limits)}`)
  if (user.admin) parts.push(`"admin": ${emitYamlScalar(true)}`)
  return `{${parts.join(', ')}}`
}

/** ROUTER_MAX_MIN_SCORE mirrors smart_router.go's maxSmartMinScore: tier scores are per-mille. */
export const ROUTER_MAX_MIN_SCORE = 1000
const ROUTER_MAX_TOP_SHARE = 99

export interface RouterTierInput {
  name: string
  minScore: number
  models: string[]
}

export interface RouterKeywordRuleInput {
  tier: string
  keywords: string[]
}

export type RouterSelection = 'ordered' | 'hash' | 'adaptive' | 'balanced'

export interface RouterInput {
  /** The router's current config: every key the form does not edit is copied from it. */
  base?: Record<string, unknown>
  /** Set for a router declared with `models`, which has no tiers. */
  models?: string[]
  tiers: RouterTierInput[]
  keywordRules: RouterKeywordRuleInput[]
  selection: RouterSelection
  /** 0 means the gateway default. */
  maxAttempts: number
  contextEscalation: boolean
}

/**
 * validateRouter mirrors smart_router.go's validateSmartRouters rules: at
 * least one tier, unique tier names, first minScore 0, strictly rising
 * scores, models required and disjoint across tiers, keyword rules naming a
 * real tier. Returns every problem, empty when the router is valid.
 */
export function validateRouter(router: RouterInput): string[] {
  const errors: string[] = []
  if (router.models) {
    if (router.models.length === 0) errors.push('A router with models needs at least one model.')
    if (router.selection === 'hash') errors.push('Selection "hash" needs tiers.')
  } else if (router.tiers.length === 0) errors.push('Add at least one tier.')
  if (router.tiers.some((t) => t.name === '')) errors.push('Every tier with a score or models needs a name.')
  const topShare = router.base?.targetTopShare
  if (topShare !== undefined && topShare !== 0) {
    if (typeof topShare !== 'number' || !Number.isInteger(topShare) || topShare < 1 || topShare > ROUTER_MAX_TOP_SHARE) {
      errors.push(`Target top share must be a whole number from 1 to ${ROUTER_MAX_TOP_SHARE}.`)
    } else if (router.tiers.length < 2 || !['v2', 'v3'].includes(String(router.base?.classifier))) {
      errors.push('Target top share needs at least two tiers and classifier v2 or v3.')
    }
  }
  const names = new Set<string>()
  const modelTier = new Map<string, string>()
  let prev = -1
  router.tiers.forEach((tier, i) => {
    if (names.has(tier.name)) errors.push(`Tier name "${tier.name}" is used twice.`)
    names.add(tier.name)
    if (!Number.isInteger(tier.minScore) || tier.minScore < 0 || tier.minScore > ROUTER_MAX_MIN_SCORE) {
      errors.push(`Tier "${tier.name}" minScore must be a whole number from 0 to ${ROUTER_MAX_MIN_SCORE}.`)
    } else if (i === 0 && tier.minScore !== 0) {
      errors.push(`First tier "${tier.name}" must have minScore 0.`)
    } else if (i > 0 && tier.minScore <= prev) {
      errors.push(`Tier "${tier.name}" minScore must be greater than the previous tier's.`)
    }
    prev = tier.minScore
    if (tier.models.length === 0) errors.push(`Tier "${tier.name}" needs at least one model.`)
    for (const model of tier.models) {
      const other = modelTier.get(model)
      if (other !== undefined) errors.push(`Model "${model}" is in tier "${other}" and tier "${tier.name}"; tiers must be disjoint.`)
      else modelTier.set(model, tier.name)
    }
  })
  for (const rule of router.keywordRules) {
    if (!names.has(rule.tier)) errors.push(`Keyword rule tier "${rule.tier}" is not a tier of this router.`)
    if (rule.keywords.length === 0) errors.push(`Keyword rule for tier "${rule.tier}" needs at least one keyword.`)
  }
  if (router.base?.shadowWeights != null && ['v2', 'v3'].includes(String(router.base.shadowClassifier))) {
    errors.push('Shadow classifier v2 or v3 and shadowWeights cannot both be set.')
  }
  if (!router.models) errors.push(...danglingTierRefs(router.base ?? {}, names))
  if (!Number.isInteger(router.maxAttempts) || router.maxAttempts < 0) errors.push('Max attempts must be a non-negative whole number.')
  return errors
}

// Keys the gateway refuses to start with when they name a tier that is gone.
function danglingTierRefs(base: Record<string, unknown>, tiers: Set<string>): string[] {
  const pins = Object.entries((base.intentTiers ?? {}) as Record<string, unknown>).map(([k, v]) => [`intentTiers.${k}`, v])
  const refs = [['defaultTier', base.defaultTier], ['toolsMinTier', base.toolsMinTier], ...pins]
  const errors = refs
    .filter(([, tier]) => typeof tier === 'string' && tier !== '' && !tiers.has(tier))
    .map(([key, tier]) => `${key} "${tier}" is not a tier of this router.`)
  for (const key of ['saturationDowngrade', 'timeoutFallback']) {
    if (base[key] === true && tiers.size < 2) errors.push(`${key} needs at least two tiers.`)
  }
  return errors
}

// JSON null is Go's unset value; the gateway must not receive it back as a setting.
function configValue(value: unknown): YamlValue | undefined {
  if (value === null) return undefined
  if (Array.isArray(value)) return value.map(toYamlValue)
  if (typeof value !== 'object') return toYamlValue(value)
  return Object.fromEntries(Object.entries(value as Record<string, unknown>).map(([k, v]) => [k, configValue(v)]))
}

/**
 * routerSnippet builds one `smartRouters.<name>` YAML entry
 * (SmartRouterConfig, smart_router.go). Keys of `base` that the form does not
 * edit are kept. An edited key at its default is omitted.
 */
export function routerSnippet(name: string, router: RouterInput): string {
  const {
    tiers: _tiers,
    models: _models,
    keywordRules: _rules,
    selection: _selection,
    maxAttempts: _attempts,
    contextEscalation: _escalation,
    ...kept
  } = router.base ?? {}
  const body: { [key: string]: YamlValue | undefined } = router.models
    ? { models: router.models }
    : { tiers: router.tiers.map((t) => ({ name: t.name, minScore: t.minScore, models: t.models })) }
  if (router.keywordRules.length > 0) body.keywordRules = router.keywordRules.map((r) => ({ tier: r.tier, keywords: r.keywords }))
  if (router.selection !== (router.models ? 'balanced' : 'ordered')) body.selection = router.selection
  if (router.maxAttempts > 0) body.maxAttempts = router.maxAttempts
  if (!router.contextEscalation) body.contextEscalation = false
  Object.assign(body, configValue(kept))
  return emitConfigSnippet(['smartRouters', name], body)
}

export const PROVIDER_TYPES = ['openai', 'anthropic', 'gemini'] as const

export type ProviderType = (typeof PROVIDER_TYPES)[number]

export interface ProviderInput {
  type: ProviderType
  baseUrl: string
  /** An env: or file: reference, never a key value. */
  apiKey: string
  discovery: boolean
  models: string[]
}

// providers.go's reservedConfigNames and dotOnlyConfigNames.
const RESERVED_PROVIDER_NAMES = new Set(['v1', 'mcp', 'a2a', 'admin', '.', '..'])

const SECRET_REF = /^(env:[A-Za-z_]\w*|file:\/.+)$/
const SECRET_REF_DRAFT = /^(env:([A-Za-z_]\w*)?|file:(\/.*)?)$/

export function isSecretRef(value: string): boolean {
  return SECRET_REF.test(value)
}

/** mayBecomeSecretRef is false once the text can no longer turn into a reference, so it is treated as a key value. */
export function mayBecomeSecretRef(value: string): boolean {
  return 'env:'.startsWith(value) || 'file:'.startsWith(value) || SECRET_REF_DRAFT.test(value)
}

// A URL can carry a credential, so the gateway's modelBaseUrls rule applies and no message echoes the value.
function isPlainHttpUrl(value: string): boolean {
  if (!URL.canParse(value)) return false
  const url = new URL(value)
  return (url.protocol === 'http:' || url.protocol === 'https:') && !url.username && !url.password && !url.search && !url.hash
}

/** validateProvider returns every problem with a new `providers.<name>` entry; `existing` names would be replaced by it. */
export function validateProvider(name: string, provider: ProviderInput, existing: string[]): string[] {
  const errors: string[] = []
  if (!isValidName(name) || RESERVED_PROVIDER_NAMES.has(name)) {
    errors.push('Provider name may only use letters, digits, dot, underscore and hyphen, and may not be v1, mcp, a2a or admin.')
  } else if (existing.includes(name)) {
    errors.push(`Provider "${name}" is already configured. A new entry would erase its other settings.`)
  }
  if (provider.baseUrl && !isPlainHttpUrl(provider.baseUrl)) errors.push('Base URL must be an http(s) URL with no user name, password, query or fragment.')
  if (provider.apiKey && !isSecretRef(provider.apiKey)) errors.push('API key must be a reference: env:NAME or file:/path.')
  else if (!provider.apiKey && provider.type !== 'openai') errors.push(`Type ${provider.type} needs an API key reference.`)
  return errors
}

/** providerSnippet builds one `providers.<name>` YAML entry; a value that is not a reference is left out. */
export function providerSnippet(name: string, provider: ProviderInput): string {
  return emitConfigSnippet(['providers', name], {
    type: provider.type,
    baseUrl: provider.baseUrl || undefined,
    apiKey: isSecretRef(provider.apiKey) ? provider.apiKey : undefined,
    discovery: provider.discovery || undefined,
    models: provider.models.length > 0 ? provider.models : undefined,
  })
}
