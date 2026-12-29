import type { AdminTotalsResponse, HistoryWindow } from '@/types/api'

/** The top-users modes; the values are the `top` hash param, and 'cost' is the default. */
export const TOP_USERS_MODES = ['cost', 'req', 'tokens'] as const

export type TopUsersMode = (typeof TOP_USERS_MODES)[number]

export const DEFAULT_TOP_USERS_MODE: TopUsersMode = 'cost'

/** TOP_USERS_MODE_LABEL is each mode's Tabs label and the source for the card's "Top 5 users by …" title. */
export const TOP_USERS_MODE_LABEL: Record<TopUsersMode, string> = {
  cost: 'Cost',
  req: 'Requests',
  tokens: 'Tokens',
}

/**
 * Server cap (stats_read.go adminMaxKeysPerRequest): kind=user totals answer 400 when users x metrics x
 * span exceeds it, counting every configured user.
 */
export const ADMIN_MAX_KEYS_PER_REQUEST = 64000

/**
 * Each mode requests only its own metrics, which keeps the key count under the cap. `limit` does not
 * help: it applies after the cap check.
 */
export const TOP_USERS_METRICS_BY_MODE: Record<TopUsersMode, readonly string[]> = {
  cost: ['cost'],
  req: ['req'],
  tokens: ['tokin', 'tokout'],
}

/** Unknown values fall back to 'cost'. */
export function parseTopUsersMode(raw: string | undefined): TopUsersMode {
  return (TOP_USERS_MODES as readonly string[]).includes(raw ?? '') ? (raw as TopUsersMode) : DEFAULT_TOP_USERS_MODE
}

/**
 * High because in 'tokens' mode the server truncates by tokin alone before the client ranks by tokin +
 * tokout.
 */
export const TOP_USERS_FETCH_LIMIT = 1000

/** TOP_USERS_RANK_LIMIT is how many rows rankTopUsers keeps after ranking — the card's own "top 5". */
export const TOP_USERS_RANK_LIMIT = 5

/** Always writes offset=0, which totalsUrl omits. */
export function topUsersTotalsUrl(window: HistoryWindow, span: number, mode: TopUsersMode, limit: number = TOP_USERS_FETCH_LIMIT): string {
  const q = new URLSearchParams()
  q.set('kind', 'user')
  q.set('window', window)
  q.set('span', String(span))
  q.set('offset', '0')
  q.set('metrics', TOP_USERS_METRICS_BY_MODE[mode].join(','))
  q.set('limit', String(limit))
  return `/admin/api/usage/totals?${q.toString()}`
}

/** The server's cap check, run before the request. */
export function topUsersCapExceeded(userCount: number, metricsCount: number, span: number): boolean {
  return userCount * metricsCount * span > ADMIN_MAX_KEYS_PER_REQUEST
}

/** Skips the check while the user count is unknown (null): the server's 400 still covers it. */
export function topUsersCapCheckResult(configuredUserCount: number | null, metricsCount: number, span: number): boolean {
  if (configuredUserCount === null) return false
  return topUsersCapExceeded(configuredUserCount, metricsCount, span)
}

/** `value` stays numeric: the caller formats it. */
export interface RankedTopUser {
  id: string
  value: number
}

/** A missing metric reads as 0. */
function topUserValue(row: { values: Record<string, number> }, mode: TopUsersMode): number {
  switch (mode) {
    case 'cost':
      return row.values.cost ?? 0
    case 'req':
      return row.values.req ?? 0
    case 'tokens':
      return (row.values.tokin ?? 0) + (row.values.tokout ?? 0)
  }
}

/** Ranks by the mode's value, ties by id; rows with 0 for this mode are dropped. */
export function rankTopUsers(
  rows: AdminTotalsResponse['rows'],
  mode: TopUsersMode,
  limit: number = TOP_USERS_RANK_LIMIT,
): RankedTopUser[] {
  return rows
    .map((row): RankedTopUser => ({ id: row.id, value: topUserValue(row, mode) }))
    .filter((row) => row.value > 0)
    .sort((a, b) => (b.value !== a.value ? b.value - a.value : a.id.localeCompare(b.id)))
    .slice(0, limit)
}
