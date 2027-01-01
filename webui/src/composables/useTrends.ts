import { shallowRef, watch } from 'vue'

import { adminFetch } from '@/lib/api'
import { seriesUrl } from '@/lib/range'
import { TREND_DAYS, trendOf } from '@/lib/trend'
import type { Trend } from '@/lib/trend'
import type { AdminSeriesResponse } from '@/types/api'

/** The series endpoint's scope limit per request. */
const MAX_SCOPES = 100

/** Request trends for the rows on screen, keyed by scope ("user:a"); a scope that cannot be read has no entry. */
export function useTrends(scopes: () => string[]) {
  const trends = shallowRef(new Map<string, Trend>())
  let latest = 0

  async function load(wanted: string[]): Promise<void> {
    const id = ++latest
    const missing = wanted.filter((s) => !trends.value.has(s))
    const next = new Map(trends.value)
    try {
      for (let i = 0; i < missing.length; i += MAX_SCOPES) {
        const url = seriesUrl({ scope: missing.slice(i, i + MAX_SCOPES), metric: 'req', window: 'day', span: TREND_DAYS })
        const res = await adminFetch<AdminSeriesResponse>(url)
        for (const s of res.series) if (!res.unknown.includes(s.scope)) next.set(s.scope, trendOf(s.points))
      }
    } catch {
      return // the column is a hint: the rows stay usable without it
    }
    if (id === latest) trends.value = next
  }

  watch(() => scopes().join('\n'), () => void load(scopes()), { immediate: true })
  return trends
}
