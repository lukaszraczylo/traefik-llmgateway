import { defineStore } from 'pinia'

import { adminFetch, isAuthRejection, messageOf } from '@/lib/api'
import { buildModelCatalogRows } from '@/lib/model-table-columns'
import type { ModelCatalogRow } from '@/lib/model-table-columns'
import { useCatalogStore } from '@/stores/catalog'
import { useFiltersStore } from '@/stores/filters'
import { seriesUrl } from '@/lib/range'
import { hourOrDayWindow } from '@/stores/reliability'
import { fetchModelsRanking } from '@/stores/spend'
import type { AdminPerfResponse, AdminPerfRow, AdminRouterView, AdminSeriesResponse, HistoryWindow } from '@/types/api'

/** The series endpoint accepts at most this many scopes per call. */
const PROVIDER_SERIES_MAX = 100

/**
 * The Models page data, on demand: catalog, usage ranking (detail=1) and performance. Performance has
 * only hour and day windows, so its range is clamped with hourOrDayWindow; the ranking is not.
 */
export const useModelsStore = defineStore('models', {
  state: () => ({
    rows: [] as ModelCatalogRow[],
    /** The configured smart routers from the catalog. */
    routers: [] as AdminRouterView[],
    /** When `routers` was read from the gateway, and why the last read failed. */
    routersUpdatedAt: null as Date | null,
    routersError: '',
    /** /performance?kind=provider rows, keyed by provider name at read time. */
    providerPerf: [] as AdminPerfRow[],
    /** The window and span actually used for performance; differs from the filters after a month clamp. */
    perfWindow: { window: 'day' as Extract<HistoryWindow, 'hour' | 'day'>, span: 0 },
    /** From the performance response (admin.stats.latency); false explains empty p50/p95. */
    latencyEnabled: false,
    /** False when the ranking came without per-model detail, so tokens and prompt-cache figures are absent. */
    detailAvailable: true,
    /** Upstream attempts per provider, from the provider series (not capped like the model ranking); null until loaded or when unavailable. */
    providerRequests: null as Record<string, number> | null,
    /** The hour/day window + span the provider series was actually requested with (provider series have no month bucket). */
    providerRequestsRange: { window: 'day' as Extract<HistoryWindow, 'hour' | 'day'>, span: 0 },
    loading: false,
    lastUpdated: null as Date | null,
    error: '',
    /** Why the usage or performance read failed; the catalogue still loads, with those figures unknown. */
    usageError: '',
    /** Latest request wins, so a range change during a fetch is not dropped. */
    reqId: 0,
    /** Latest-request-wins guard for fetchProviderRequests. */
    providerReqId: 0,
  }),
  actions: {
    /** Sums each provider's `attempt` series (provider scopes have no `req`) over the range clamped to hour/day. A failure leaves null, so the page shows a dash, never a false 0. */
    async fetchProviderRequests(names: string[]): Promise<void> {
      if (names.length === 0) return
      const filters = useFiltersStore()
      const requestId = ++this.providerReqId
      const range = hourOrDayWindow(filters.window, filters.span)
      this.providerRequests = null
      try {
        const res = await adminFetch<AdminSeriesResponse>(
          seriesUrl({ scope: names.slice(0, PROVIDER_SERIES_MAX).map((n) => `provider:${n}`), metric: 'attempt', window: range.window, span: range.span }),
        )
        const totals: Record<string, number> = {}
        for (const s of res.series) totals[s.scope.replace(/^provider:/, '')] = s.points.reduce((a, v) => a + v, 0)
        if (requestId !== this.providerReqId) return
        this.providerRequests = totals
        this.providerRequestsRange = range
      } catch (err) {
        if (requestId === this.providerReqId && !isAuthRejection(err)) this.providerRequests = null
      }
    },
    /** Reads the catalog again for the router counters. Resolves true on failure, so a poller backs off. */
    async refreshRouters(): Promise<boolean> {
      const catalog = useCatalogStore()
      await catalog.fetch()
      if (catalog.error || !catalog.data) {
        this.routersError = catalog.error || 'catalog unavailable'
        return true
      }
      this.routers = catalog.data.routers ?? []
      this.routersUpdatedAt = catalog.fetchedAt
      this.routersError = ''
      return false
    },
    async fetch(): Promise<void> {
      const requestId = ++this.reqId
      this.loading = true
      try {
        const catalog = useCatalogStore()
        const filters = useFiltersStore()
        await catalog.ensureLoaded()
        if (requestId !== this.reqId) return
        if (!catalog.data) {
          this.error = catalog.error || 'catalog unavailable'
          return
        }
        // Set before the other reads, so their failure does not hide the routers.
        this.routers = catalog.data.routers ?? []
        this.routersUpdatedAt = catalog.fetchedAt

        const perfWindow = hourOrDayWindow(filters.window, filters.span)
        const [ranked, perf, providerPerf] = await Promise.allSettled([
          fetchModelsRanking('req', filters.window, filters.span),
          adminFetch<AdminPerfResponse>(`/admin/api/performance?kind=model&window=${perfWindow.window}&span=${perfWindow.span}`),
          adminFetch<AdminPerfResponse>(`/admin/api/performance?kind=provider&window=${perfWindow.window}&span=${perfWindow.span}`),
        ])
        if (requestId !== this.reqId) return
        const failed = [ranked, perf, providerPerf].find((r) => r.status === 'rejected')
        if (failed && isAuthRejection(failed.reason)) return

        // An empty ranking leaves every model unranked, which reads as unknown rather than zero.
        const ranking = ranked.status === 'fulfilled' ? ranked.value : { res: { metric: 'req', models: [] }, detail: false }
        const perfRows = perf.status === 'fulfilled' ? perf.value : undefined
        this.rows = buildModelCatalogRows(catalog.data, ranking.res, perfRows)
        this.detailAvailable = ranking.detail
        this.providerPerf = providerPerf.status === 'fulfilled' ? (providerPerf.value.rows ?? []) : []
        this.perfWindow = perfWindow
        if (perfRows) this.latencyEnabled = perfRows.latencyEnabled
        this.lastUpdated = new Date()
        this.error = ''
        this.usageError = failed ? messageOf(failed.reason) : ''
      } catch (err) {
        if (requestId !== this.reqId) return
        if (isAuthRejection(err)) return
        this.error = messageOf(err)
      } finally {
        if (requestId === this.reqId) this.loading = false
      }
    },
  },
})
