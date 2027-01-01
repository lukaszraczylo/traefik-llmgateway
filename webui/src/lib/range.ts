import type { HistoryWindow, TotalsKind } from '@/types/api'

/** The time-range presets; each maps to a (window, span) pair of the usage endpoints. */
export const RANGE_KEYS = ['24h', '48h', '7d', '14d', '30d', '3mo', '6mo', '12mo'] as const

export type RangeKey = (typeof RANGE_KEYS)[number]

export const RANGE_LABEL: Record<RangeKey, string> = {
  '24h': 'Last 24 hours',
  '48h': 'Last 48 hours',
  '7d': 'Last 7 days',
  '14d': 'Last 14 days',
  '30d': 'Last 30 days',
  '3mo': 'Last 3 months',
  '6mo': 'Last 6 months',
  '12mo': 'Last 12 months',
}

export const DEFAULT_RANGE: RangeKey = '7d'

/** One range preset's resolved (window, span) pair. */
export interface RangePreset {
  window: HistoryWindow
  span: number
}

export const RANGE_PRESETS: Record<RangeKey, RangePreset> = {
  '24h': { window: 'hour', span: 24 },
  '48h': { window: 'hour', span: 48 },
  '7d': { window: 'day', span: 7 },
  '14d': { window: 'day', span: 14 },
  '30d': { window: 'day', span: 30 },
  '3mo': { window: 'month', span: 3 },
  '6mo': { window: 'month', span: 6 },
  '12mo': { window: 'month', span: 12 },
}

/** Mirrors the server's historyMaxSpan (admin.go). comparison() needs it before any request. */
export const HISTORY_MAX_SPAN: Record<HistoryWindow, number> = {
  hour: 48,
  day: 35,
  month: 13,
}

export const CMP_MODES = ['none', 'prev'] as const

export type CmpMode = (typeof CMP_MODES)[number]

export const DEFAULT_CMP: CmpMode = 'none'

export interface ComparisonResult {
  /** Whether "vs previous period" can be requested for this range at all. */
  available: boolean
  /** How many buckets back the comparison window starts (span+offset stays within HISTORY_MAX_SPAN when available). */
  offset: number
  /** Set only when `available` is false: why the comparison is disabled. */
  reason?: string
}

/** A comparison needs 2 x span buckets within retention, so 48h, 30d and 12mo have none. */
export function comparison(range: RangeKey): ComparisonResult {
  const { window, span } = RANGE_PRESETS[range]
  const max = HISTORY_MAX_SPAN[window]
  if (2 * span > max) return { available: false, offset: span, reason: 'retention limit' }
  return { available: true, offset: span }
}

/** Spans from which detail=1 is not requested: /usage/models can exceed its key cap there, depending on catalog size. */
const DETAIL_REJECTED_FROM_SPAN: Partial<Record<HistoryWindow, number>> = { hour: 48, day: 30 }

/** Only avoids a doomed request: fetchModelsRanking (stores/spend.ts) also retries without detail on a 400. */
export function modelDetailSupported(window: HistoryWindow, span: number): boolean {
  const limit = DETAIL_REJECTED_FROM_SPAN[window]
  return limit === undefined || span < limit
}

/**
 * Maps a range to day or month, the only windows of the usermodel, modeluser and targetcaller totals:
 * 'hour' becomes a fixed 7-day window.
 */
export function dayOrMonthWindow(window: HistoryWindow, span: number): { window: 'day' | 'month'; span: number } {
  if (window === 'month') return { window: 'month', span }
  if (window === 'day') return { window: 'day', span }
  return { window: 'day', span: 7 }
}

/** The note to show when dayOrMonthWindow replaced an hour range; null otherwise. */
export function dayOrMonthClampNotice(window: HistoryWindow, span: number): string | null {
  if (window !== 'hour') return null
  const clamped = dayOrMonthWindow(window, span)
  return `Showing last ${clamped.span} days — per-hour data is not kept for this view.`
}

/** Guard for untrusted input (hash or typed URL). */
export function isRangeKey(value: string): value is RangeKey {
  return (RANGE_KEYS as readonly string[]).includes(value)
}

export function isCmpMode(value: string): value is CmpMode {
  return (CMP_MODES as readonly string[]).includes(value)
}

export interface SeriesUrlParams {
  /** 1 to 100 scope ids (adminSeriesMaxScopes), sent as repeated `scope` params. */
  scope: string[]
  metric: string
  window: HistoryWindow
  span: number
  /** Buckets back from "now" the window starts — omitted (server default 0) when 0. */
  offset?: number
}

/** The one builder of the /usage/series query string. */
export function seriesUrl(params: SeriesUrlParams): string {
  const q = new URLSearchParams()
  for (const scope of params.scope) q.append('scope', scope)
  q.set('metric', params.metric)
  q.set('window', params.window)
  q.set('span', String(params.span))
  if (params.offset) q.set('offset', String(params.offset))
  return `/admin/api/usage/series?${q.toString()}`
}

export interface TotalsUrlParams {
  kind: TotalsKind
  window?: HistoryWindow
  span?: number
  offset?: number
  /** Sent comma-joined; omitted when empty, and the server then returns every metric the kind allows. */
  metrics?: string[]
  limit?: number
  /** kind 'user' only — narrows to one group's members. */
  group?: string
  /** kind 'usermodel' only — required by the server. */
  user?: string
  /** kind 'modeluser' only — required by the server. */
  model?: string
  /** kind 'targetcaller' only — "mcp/{name}" or "agent/{name}". */
  target?: string
}

/** The builder of the /usage/totals query string. */
export function totalsUrl(params: TotalsUrlParams): string {
  const q = new URLSearchParams()
  q.set('kind', params.kind)
  if (params.window) q.set('window', params.window)
  if (params.span !== undefined) q.set('span', String(params.span))
  if (params.offset) q.set('offset', String(params.offset))
  if (params.metrics && params.metrics.length > 0) q.set('metrics', params.metrics.join(','))
  if (params.limit !== undefined) q.set('limit', String(params.limit))
  if (params.group) q.set('group', params.group)
  if (params.user) q.set('user', params.user)
  if (params.model) q.set('model', params.model)
  if (params.target) q.set('target', params.target)
  return `/admin/api/usage/totals?${q.toString()}`
}
