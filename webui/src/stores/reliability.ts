import { defineStore } from 'pinia'

import { adminFetch, isAuthRejection, messageOf } from '@/lib/api'
import { seriesUrl } from '@/lib/range'
import { activeScopes, ratioSeries } from '@/lib/series'
import { useDashboardStore } from '@/stores/dashboard'
import { useFiltersStore } from '@/stores/filters'
import type { AdminPerfResponse, AdminPerfRow, AdminSeriesResponse, HistoryWindow } from '@/types/api'

/** Reliability metrics exist per hour and day only: 'month' falls back to 30 day buckets. */
export function hourOrDayWindow(window: HistoryWindow, span: number): { window: Extract<HistoryWindow, 'hour' | 'day'>; span: number } {
  if (window === 'hour') return { window: 'hour', span }
  if (window === 'day') return { window: 'day', span }
  return { window: 'day', span: 30 }
}

/** One provider's own error-rate series — a 0-1 ratio per bucket, or null where that bucket had zero attempts (never a fabricated 0%, mirroring lib/provider-rate.ts's own providerSuccessRate convention). */
export interface ProviderRatioSeries {
  scope: string
  points: (number | null)[]
}

/** Joins attempt and fail series by scope; a scope without failures counts as 0. */
export function errorRateSeries(attempts: AdminSeriesResponse, fails: AdminSeriesResponse): ProviderRatioSeries[] {
  const failByScope = new Map(fails.series.map((s) => [s.scope, s.points]))
  return attempts.series.map((a) => ({
    scope: a.scope,
    points: ratioSeries(failByScope.get(a.scope) ?? new Array<number>(a.points.length).fill(0), a.points),
  }))
}

/** One plain (non-ratio) metric series, e.g. failovers/timeouts per provider, or the fleet-wide rej/r402 total. */
export interface CountSeries {
  scope: string
  points: number[]
}

/** Reliability series, on demand. Provider names come from the dashboard overview. */
export const useReliabilityStore = defineStore('reliability', {
  state: () => ({
    buckets: [] as string[],
    /** The window after the clamp; bucket labels need this, not filters.window. */
    windowUsed: 'day' as Extract<HistoryWindow, 'hour' | 'day'>,
    /** Per-provider fail/attempt ratio, one entry per configured provider. */
    errorRate: [] as ProviderRatioSeries[],
    /** Per-provider attempt count series (metric `attempt`). */
    attempts: [] as CountSeries[],
    /** Per-provider failure count series (metric `fail`). */
    failures: [] as CountSeries[],
    /** Per-provider timeout count series (metric `timeout`). */
    timeouts: [] as CountSeries[],
    /** Failovers away from this provider. */
    failovers: [] as CountSeries[],
    /** Fleet-wide total rejections/minute-window-denied series (metric `rej`, scope `total`). */
    rejections: [] as number[],
    /** Fleet-wide total 402 unpriced-refusal series (metric `r402`, scope `total`). */
    unpriced: [] as number[],
    loading: false,
    lastUpdated: null as Date | null,
    error: '',
    /** Latest request wins. */
    reqId: 0,

    // --- selected provider performance series ---
    /** Separate from `buckets`: fetchProviderPerf can resolve against another window. */
    providerPerfBuckets: [] as string[],
    providerPerfWindowUsed: 'day' as Extract<HistoryWindow, 'hour' | 'day'>,
    /** One row per bucket; its `id` is the bucket, not the provider. */
    providerPerfPoints: [] as AdminPerfRow[],
    /** As this response reported it, so a config change between fetches is seen. */
    providerPerfLatencyEnabled: false,
    providerPerfLoading: false,
    /** Provider whose perf response last landed successfully; '' until one does, so a miss never reads as an empty success. */
    providerPerfLoadedFor: '',
    providerPerfError: '',
    /** Same latest-request-wins guard as `reqId` above, scoped to fetchProviderPerf's own independent fetch lifecycle. */
    providerPerfReqId: 0,
  }),
  actions: {
    async fetch(): Promise<void> {
      const dashboard = useDashboardStore()
      /**
       * Without the overview the provider list is unknown, not empty: return without marking data loaded.
       * The page fetches again when it arrives.
       */
      const overview = dashboard.overview
      if (overview === null) return

      const requestId = ++this.reqId
      this.loading = true
      try {
        const filters = useFiltersStore()
        const providerNames = overview.providers.map((p) => p.name)

        if (providerNames.length === 0) {
          if (requestId !== this.reqId) return
          this.buckets = []
          this.windowUsed = hourOrDayWindow(filters.window, filters.span).window
          this.errorRate = []
          this.attempts = []
          this.failures = []
          this.timeouts = []
          this.failovers = []
          this.rejections = []
          this.unpriced = []
          this.lastUpdated = new Date()
          this.error = ''
          return
        }

        const { window, span } = hourOrDayWindow(filters.window, filters.span)
        const scopes = providerNames.map((name) => `provider:${name}`)

        const [attemptRes, failRes, timeoutRes, foverRes, rejRes, r402Res] = await Promise.all([
          adminFetch<AdminSeriesResponse>(seriesUrl({ scope: scopes, metric: 'attempt', window, span })),
          adminFetch<AdminSeriesResponse>(seriesUrl({ scope: scopes, metric: 'fail', window, span })),
          adminFetch<AdminSeriesResponse>(seriesUrl({ scope: scopes, metric: 'timeout', window, span })),
          adminFetch<AdminSeriesResponse>(seriesUrl({ scope: scopes, metric: 'fover', window, span })),
          adminFetch<AdminSeriesResponse>(seriesUrl({ scope: ['total'], metric: 'rej', window, span })),
          adminFetch<AdminSeriesResponse>(seriesUrl({ scope: ['total'], metric: 'r402', window, span })),
        ])
        if (requestId !== this.reqId) return

        this.buckets = attemptRes.buckets
        this.windowUsed = window
        // A provider with no attempts in the window is idle, not healthy: keep it out of every legend.
        const active = activeScopes(attemptRes.series)
        this.errorRate = errorRateSeries(attemptRes, failRes).filter((s) => active.has(s.scope))
        this.attempts = attemptRes.series.filter((s) => active.has(s.scope))
        this.failures = failRes.series.filter((s) => active.has(s.scope))
        this.timeouts = timeoutRes.series.filter((s) => active.has(s.scope))
        this.failovers = foverRes.series.filter((s) => active.has(s.scope))
        this.rejections = rejRes.series[0]?.points ?? []
        this.unpriced = r402Res.series[0]?.points ?? []
        this.lastUpdated = new Date()
        this.error = ''
      } catch (err) {
        if (requestId !== this.reqId) return
        if (isAuthRejection(err)) return
        this.error = messageOf(err)
      } finally {
        if (requestId === this.reqId) this.loading = false
      }
    },

    /**
     * p50/p95 and failures per bucket for one provider. Skipped for "All providers" ('') or with latency
     * stats off.
     */
    async fetchProviderPerf(provider: string): Promise<void> {
      const requestId = ++this.providerPerfReqId
      const dashboard = useDashboardStore()
      const latencyStatsEnabled = dashboard.overview?.features.latencyStats ?? false

      if (!provider || !latencyStatsEnabled) {
        if (requestId !== this.providerPerfReqId) return
        this.providerPerfBuckets = []
        this.providerPerfPoints = []
        this.providerPerfLatencyEnabled = false
        this.providerPerfLoadedFor = ''
        this.providerPerfError = ''
        this.providerPerfLoading = false
        return
      }

      this.providerPerfLoading = true
      try {
        const filters = useFiltersStore()
        const { window, span } = hourOrDayWindow(filters.window, filters.span)
        const q = new URLSearchParams({ kind: 'provider', window, span: String(span), series: '1' })
        q.append('id', provider)
        const res = await adminFetch<AdminPerfResponse>(`/admin/api/performance?${q.toString()}`)
        if (requestId !== this.providerPerfReqId) return

        this.providerPerfBuckets = res.buckets ?? []
        this.providerPerfWindowUsed = window
        this.providerPerfPoints = res.points ?? []
        this.providerPerfLatencyEnabled = res.latencyEnabled
        this.providerPerfError = ''
        this.providerPerfLoadedFor = provider
      } catch (err) {
        if (requestId !== this.providerPerfReqId) return
        if (isAuthRejection(err)) return
        this.providerPerfLoadedFor = ''
        this.providerPerfError = messageOf(err)
      } finally {
        if (requestId === this.providerPerfReqId) this.providerPerfLoading = false
      }
    },
  },
})
