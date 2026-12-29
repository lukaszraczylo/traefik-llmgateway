// Builds the paste-ready config text of the helper forms, and validates it. Group, provider, pricing and
// modelMeta output is YAML; a user's output is JSON for users.json.
import { emitConfigSnippet, emitYamlFlowMap, emitYamlKey, emitYamlScalar, toYamlValue } from '@/lib/yaml-emit'
import type { YamlValue } from '@/lib/yaml-emit'
import type { LimitKey, LimitsConfig } from '@/types/api'

/**
 * Name rule of providers, mcpServers and agents in Go (configNamePattern); also applied to group names
 * here. Not to user names.
 */
export const NAME_PATTERN = /^[a-zA-Z0-9._-]+$/

export function isValidName(name: string): boolean {
  return NAME_PATTERN.test(name)
}
/** Splits a comma list into trimmed, unique, non-empty entries. */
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
 * auth.go only requires a non-empty user name, so names such as "jan@x" must pass. All output goes
 * through JSON.stringify.
 */
export function isValidUserName(name: string): boolean {
  return name.trim() !== ''
}

export function isValidNonNegative(n: number): boolean {
  return Number.isFinite(n) && n >= 0
}

/** For fields that Go decodes as int or int64: json.Unmarshal rejects a fraction. */
export function isValidNonNegativeInt(n: number): boolean {
  return Number.isInteger(n) && n >= 0
}

/**
 * Mirrors auth.go: a user's personal `models` need personal `providers`, else empty would silently grant
 * every provider. User only: a group's empty `providers` legitimately means all. Returns the error, or
 * null.
 */
export function validatePersonalGrant(providers: string[], models: string[]): string | null {
  if (models.length > 0 && providers.length === 0) {
    return 'A personal grant naming models needs at least one provider too — an empty providers list means EVERY configured provider (not none), so this would silently widen access far beyond what was typed (auth.go rejects it).'
  }
  return null
}

/** The field order of every limits snippet. */
const LIMITS_FIELD_ORDER: (LimitKey)[] = [
  'requestsPerMinute',
  'requestsPerDay',
  'tokensPerMinute',
  'tokensPerDay',
  'tokensPerMonth',
  'costPerDayUSD',
  'costPerMonthUSD',
]

/** Only set limits: 0 or omitted means unlimited. */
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

function jsonLimitsObject(limits: LimitsConfig): string {
  const parts = limitsEntries(limits).map(([key, value]) => `${jsonString(key)}: ${value}`)
  return `{${parts.join(', ')}}`
}

/** The `"limits": {...}` field to paste into an existing users.json line. */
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
 * A new group gets all four lists. A running group (`base`) keeps its other keys, and a list it does not
 * set stays absent.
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

/**
 * The `"providers": [...], "models": [...]` fields for an existing users.json line. An empty list is
 * written only when `base` has that list. Call validatePersonalGrant first.
 */
export function userGrantJsonFragment(grant: { providers: string[]; models: string[] }, base?: Entry): string {
  const parts: string[] = []
  for (const key of ['providers', 'models'] as const) {
    if (grant[key].length > 0 || base?.[key] !== undefined) parts.push(`"${key}": ${jsonStringArray(grant[key])}`)
  }
  return parts.join(', ')
}

/**
 * One modelMeta entry. Its cost fields only change the exposed metadata; billing overrides are in
 * `pricing` (pricingSnippet).
 */
export interface ModelMeta {
  contextTokens?: number
  free?: boolean
}

/**
 * One modelMeta line with a quoted id. Keys of `base` without a field are kept; a cleared field goes; an
 * untouched explicit 0 or false stays.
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

/** Mirrors Go ModelPricing; both prices are required. */
export interface ModelPricingOverride {
  inputPerM: number
  outputPerM: number
}

/** One line of the top-level `pricing` map. */
export function pricingSnippet(modelId: string, pricing: ModelPricingOverride, base?: Entry): string {
  const kept = configValue(base ?? {}) as { [key: string]: YamlValue | undefined }
  const flow = emitYamlFlowMap(Object.entries({ ...kept, inputPerM: pricing.inputPerM, outputPerM: pricing.outputPerM }))
  return ['spec:', '  plugin:', '    llmgateway:', '      pricing:', `        ${emitYamlKey(modelId)}: ${flow}`].join('\n')
}

/** A visible placeholder that cannot be mistaken for a real key. */
export const API_KEY_PLACEHOLDER = 'sk-llmgw-REPLACE_ME'

/** 32 random bytes from Web Crypto, base64url. Shown to the operator only, never sent. */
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
  /** One primary group; `groups` is for several. */
  group?: string
  /** Used instead of `group` for more than one group. */
  groups?: string[]
  providers?: string[]
  models?: string[]
  limits?: LimitsConfig
  admin?: boolean
}

/**
 * One users.json line in the style of the production file: fixed key order, a space after each ":" and
 * ",", only set fields, `admin` only when true.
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

/** Mirrors smart_router.go validateSmartRouters. Returns every problem. */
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
