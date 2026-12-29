import { DEFAULT_PAGE, isPageId } from '@/lib/pages'
import type { PageId } from '@/lib/pages'
import { isCmpMode, isRangeKey } from '@/lib/range'
import type { CmpMode, RangeKey } from '@/lib/range'

/**
 * Old hash names mapped to current pages; their old query params are dropped. A current PageId always
 * wins over a legacy name.
 */
const LEGACY_PAGE_MAP: Record<string, PageId> = {
  home: 'overview',
  spend: 'usage',
  consumers: 'users',
  providers: 'models',
  charts: 'usage',
}

export interface HashState {
  page: PageId
  query: URLSearchParams
}

/**
 * Splits "#page?query". A PageId keeps the query, a legacy name maps with an empty query, anything else
 * becomes DEFAULT_PAGE with the query kept. Never throws.
 */
export function parseHashState(hash: string): HashState {
  const raw = hash.startsWith('#') ? hash.slice(1) : hash
  const qIndex = raw.indexOf('?')
  const pagePart = qIndex === -1 ? raw : raw.slice(0, qIndex)
  const queryPart = qIndex === -1 ? '' : raw.slice(qIndex + 1)

  if (isPageId(pagePart)) return { page: pagePart, query: new URLSearchParams(queryPart) }

  const legacy = Object.hasOwn(LEGACY_PAGE_MAP, pagePart) ? LEGACY_PAGE_MAP[pagePart] : undefined
  if (legacy) return { page: legacy, query: new URLSearchParams() }

  return { page: DEFAULT_PAGE, query: new URLSearchParams(queryPart) }
}

/** Builds "#page?query" and drops empty values. The caller omits defaults. */
export function buildHash(page: PageId, params: Record<string, string>): string {
  const entries = Object.entries(params).filter(([, v]) => v !== '')
  if (entries.length === 0) return `#${page}`
  return `#${page}?${new URLSearchParams(entries).toString()}`
}

export interface GlobalHashParams {
  range?: RangeKey
  cmp?: CmpMode
  scope?: string
}

/** "all" or "{group|user|provider}:{id}". Shared with the scope input so both accept the same text. */
export const SCOPE_PATTERN = /^(all|group:.+|user:.+|provider:.+)$/

/** Reads range, cmp and scope. An unknown value is omitted on its own, so the other fields survive. */
export function parseGlobalParams(query: URLSearchParams): GlobalHashParams {
  const result: GlobalHashParams = {}
  const range = query.get('range')
  if (range && isRangeKey(range)) result.range = range
  const cmp = query.get('cmp')
  if (cmp && isCmpMode(cmp)) result.cmp = cmp
  const scope = query.get('scope')
  if (scope && SCOPE_PATTERN.test(scope)) result.scope = scope
  return result
}

const GLOBAL_PARAM_KEYS: ReadonlySet<string> = new Set(['range', 'cmp', 'scope'])

/** Every query param except the three global ones, unvalidated: each page reads its own. */
export function parsePageParams(query: URLSearchParams): Record<string, string> {
  const result: Record<string, string> = {}
  for (const [key, value] of query.entries()) {
    if (GLOBAL_PARAM_KEYS.has(key)) continue
    if (value === '') continue
    result[key] = value
  }
  return result
}
