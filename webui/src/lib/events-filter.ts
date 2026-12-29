import type { AdminEventKind, AdminEventView } from '@/types/api'

/** EVENT_KIND_LABEL is the Events view's display text for each AdminEventKind — both the kind-filter Select's option labels and each row's Kind badge. */
export const EVENT_KIND_LABEL: Record<AdminEventKind, string> = {
  rate_limit: 'Rate limit',
  budget: 'Budget',
  store_down: 'Store down',
  upstream: 'Upstream error',
  timeout: 'Timeout',
  unpriced: 'Unpriced model',
  capacity: 'Capacity',
  paced: 'Paced',
  router_escalation: 'Router escalation',
  router_timeout_fallback: 'Router timeout fallback',
}

/** Every known AdminEventKind, derived from EVENT_KIND_LABEL. */
export const EVENT_KINDS = Object.keys(EVENT_KIND_LABEL) as AdminEventKind[]
/** Display text of a kind; a kind from a newer server shows as its raw string. */
export function kindLabel(kind: string): string {
  return EVENT_KIND_LABEL[kind as AdminEventKind] ?? kind
}

/**
 * destructive: the request was denied. secondary: infrastructure or upstream failure. outline: unpriced
 * and unknown kinds.
 */
export function eventKindVariant(kind: string): 'destructive' | 'secondary' | 'outline' {
  switch (kind) {
    case 'rate_limit':
    case 'budget':
    case 'capacity':
      return 'destructive'
    case 'store_down':
    case 'upstream':
    case 'timeout':
      return 'secondary'
    default:
      return 'outline'
  }
}

/**
 * `kind` is exact ('' is every kind), `user` matches the user or the group, `provider` is exact, `route`
 * is a substring; text matches ignore case.
 */
export interface EventFilter {
  kind: string
  user: string
  provider?: string
  route?: string
}

/** Filters the newest-first event list; the caller passes `filter.user` normalized. */
export function filterEvents(events: AdminEventView[], filter: EventFilter): AdminEventView[] {
  const kind = filter.kind
  const user = filter.user.trim().toLowerCase()
  const provider = (filter.provider ?? '').trim().toLowerCase()
  const route = (filter.route ?? '').trim().toLowerCase()
  return events.filter((e) => {
    if (kind && e.kind !== kind) return false
    if (provider && (e.provider ?? '').toLowerCase() !== provider) return false
    if (route && !e.route.toLowerCase().includes(route)) return false
    if (!user) return true
    const userMatch = e.user?.toLowerCase().includes(user) ?? false
    const groupMatch = e.group?.toLowerCase().includes(user) ?? false
    return userMatch || groupMatch
  })
}

/** The hash params the Events page reads; each maps to one FilterBar field of the same id. */
export const EVENT_FILTER_FIELDS = ['kind', 'user', 'provider', 'route'] as const
export type EventFilterField = (typeof EVENT_FILTER_FIELDS)[number]

type ParamBag = Record<string, string | undefined>

export function eventFilterFromParams(params: ParamBag): Required<EventFilter> {
  const get = (k: EventFilterField): string => (params[k] ?? '').trim()
  return { kind: get('kind'), user: get('user'), provider: get('provider'), route: get('route') }
}

export interface EventFilterItem {
  id: string
  field: string
  value: string | number | boolean | string[]
}

/** One chip per non-empty filter; the chip id is its field so a re-applied filter replaces the old one. */
export function itemsFromFilter(filter: Partial<EventFilter>): EventFilterItem[] {
  return EVENT_FILTER_FIELDS.flatMap((field) => {
    const value = (filter[field] ?? '').trim()
    return value ? [{ id: field, field, value }] : []
  })
}

/** Back to hash params: one value per field (the last chip wins), unknown fields and empty values dropped. */
export function paramsFromItems(items: EventFilterItem[]): Partial<Record<EventFilterField, string>> {
  const out: Partial<Record<EventFilterField, string>> = {}
  for (const item of items) {
    if (!(EVENT_FILTER_FIELDS as readonly string[]).includes(item.field)) continue
    const value = String(item.value).trim()
    if (value) out[item.field as EventFilterField] = value
  }
  return out
}
