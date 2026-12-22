// State of the router snippet form. It keeps the router's own config as `base`, so a key the form has no field for survives.
import { listValue } from '@/lib/snippets'
import type { RouterInput, RouterSelection } from '@/lib/snippets'
import { retarget } from '@/lib/retarget'
import type { Target } from '@/lib/retarget'

export interface RouterTierRow {
  name: string
  minScore: string
  models: string
  original?: string[]
}

export interface RouterRuleRow {
  tier: string
  keywords: string
  original?: string[]
}

export interface RouterFormState {
  base: Record<string, unknown>
  /** A router declared with `models`: one pool, no tiers and no classifier. */
  pool: boolean
  poolModels: string
  poolOriginal?: string[]
  tiers: RouterTierRow[]
  rules: RouterRuleRow[]
  selection: RouterSelection
  maxAttempts: string
  contextEscalation: boolean
  askTextTail: boolean
  toolFailAnchored: boolean
  capCutNeutral: boolean
  firstOutputSignal: boolean
  firstOutputDeadline: boolean
  /** Edited only when the router keeps a session. */
  pinIgnoresMargin: boolean
  /** Percent; blank means off. */
  targetTopShare: string
  /** Blank leaves the gateway default. */
  shadowClassifier: string
}

const NEW_ROUTER_TIERS = 3

export function emptyRouterForm(): RouterFormState {
  return {
    base: {},
    pool: false,
    poolModels: '',
    tiers: Array.from({ length: NEW_ROUTER_TIERS }, (_, i) => ({ name: '', minScore: i === 0 ? '0' : '', models: '' })),
    rules: [{ tier: '', keywords: '' }],
    selection: 'ordered',
    maxAttempts: '',
    contextEscalation: true,
    askTextTail: true,
    toolFailAnchored: true,
    capCutNeutral: true,
    firstOutputSignal: true,
    firstOutputDeadline: false,
    pinIgnoresMargin: true,
    targetTopShare: '',
    shadowClassifier: '',
  }
}

function record(value: unknown): Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value) ? (value as Record<string, unknown>) : {}
}

function records(value: unknown): Record<string, unknown>[] {
  return Array.isArray(value) ? value.map(record) : []
}

function strings(value: unknown): string[] {
  return Array.isArray(value) ? value.filter((v): v is string => typeof v === 'string') : []
}

/** routerFormFromConfig prefills the form from one `smartRouters.<name>` value of GET /admin/api/config. */
export function routerFormFromConfig(config: unknown): RouterFormState {
  const base = record(config)
  const poolOriginal = strings(base.models)
  const pool = poolOriginal.length > 0
  return {
    base,
    pool,
    poolModels: poolOriginal.join(', '),
    poolOriginal,
    tiers: records(base.tiers).map((t) => {
      const original = strings(t.models)
      return { name: String(t.name ?? ''), minScore: String(t.minScore ?? 0), models: original.join(', '), original }
    }),
    rules: records(base.keywordRules).map((r) => {
      const original = strings(r.keywords)
      return { tier: String(r.tier ?? ''), keywords: original.join(', '), original }
    }),
    selection: (base.selection as RouterSelection | undefined) || (pool ? 'balanced' : 'ordered'),
    maxAttempts: base.maxAttempts ? String(base.maxAttempts) : '',
    contextEscalation: base.contextEscalation !== false,
    askTextTail: base.askTextTail !== false,
    toolFailAnchored: base.toolFailAnchored !== false,
    capCutNeutral: base.capCutNeutral !== false,
    firstOutputSignal: base.firstOutputSignal !== false,
    firstOutputDeadline: base.firstOutputDeadline === true,
    pinIgnoresMargin: record(base.session).pinIgnoresMargin !== false,
    targetTopShare: base.targetTopShare ? String(base.targetTopShare) : '',
    shadowClassifier: String(base.shadowClassifier ?? ''),
  }
}

/** keepsSession reports whether the router pins a tier per conversation. */
export function keepsSession(form: RouterFormState): boolean {
  return record(form.base.session).enabled === true
}

// A flag is written only when it differs from what the config already means, so an absent key stays absent.
function editedBase(form: RouterFormState): Record<string, unknown> {
  if (form.pool) return form.base
  const base = { ...form.base }
  if (form.askTextTail !== (base.askTextTail !== false)) base.askTextTail = form.askTextTail
  if (form.toolFailAnchored !== (base.toolFailAnchored !== false)) base.toolFailAnchored = form.toolFailAnchored
  if (form.capCutNeutral !== (base.capCutNeutral !== false)) base.capCutNeutral = form.capCutNeutral
  if (form.firstOutputSignal !== (base.firstOutputSignal !== false)) base.firstOutputSignal = form.firstOutputSignal
  if (form.firstOutputDeadline !== (base.firstOutputDeadline === true)) base.firstOutputDeadline = form.firstOutputDeadline
  const session = record(base.session)
  if (keepsSession(form) && form.pinIgnoresMargin !== (session.pinIgnoresMargin !== false)) {
    base.session = { ...session, pinIgnoresMargin: form.pinIgnoresMargin }
  }
  if (form.targetTopShare.trim() === '') delete base.targetTopShare
  else base.targetTopShare = Number(form.targetTopShare)
  if (form.shadowClassifier === '') delete base.shadowClassifier
  else base.shadowClassifier = form.shadowClassifier
  return base
}

/** routerFormInput turns the form into the snippet input. A fully blank tier or rule row is ignored. */
export function routerFormInput(form: RouterFormState): RouterInput {
  const tiers = form.pool
    ? []
    : form.tiers
        .filter((row, i) => row.name.trim() !== '' || row.models.trim() !== '' || (i > 0 && row.minScore.trim() !== ''))
        .map((row) => ({
          name: row.name.trim(),
          minScore: row.minScore.trim() === '' ? Number.NaN : Number(row.minScore),
          models: listValue(row.models, row.original),
        }))
  return {
    base: editedBase(form),
    models: form.pool ? listValue(form.poolModels, form.poolOriginal) : undefined,
    tiers,
    keywordRules: form.pool
      ? []
      : form.rules
          .filter((row) => row.tier.trim() !== '' || row.keywords.trim() !== '')
          .map((row) => ({ tier: row.tier.trim(), keywords: listValue(row.keywords, row.original) })),
    selection: form.selection,
    maxAttempts: form.maxAttempts.trim() === '' ? 0 : Number(form.maxAttempts),
    contextEscalation: form.contextEscalation,
  }
}

export type RouterTarget = Target<RouterFormState>

/** retargetRouterForm follows the typed name: `current` is that router's config, or undefined for a new name. */
export function retargetRouterForm(target: RouterTarget, current: unknown): RouterTarget {
  return retarget(target, current, routerFormFromConfig)
}
