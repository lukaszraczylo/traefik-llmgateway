import { defineStore } from 'pinia'

import { AdminApiError, adminFetch, isAuthRejection, messageOf } from '@/lib/api'
import { currentMonthDaySpan } from '@/lib/burndown'
import { createVisibilityPoller, type VisibilityPoller } from '@/lib/polling'
import { dayOrMonthWindow, modelDetailSupported, seriesUrl, totalsUrl } from '@/lib/range'
import type { TotalsUrlParams } from '@/lib/range'
import { drilldownLevel, scopeBudgetLimits } from '@/lib/scope'
import { other, stackTopN, sumByProvider, type Series } from '@/lib/series'
import { usdToMicros } from '@/lib/usage-bars'
import { useAuthStore } from '@/stores/auth'
import { useDashboardStore } from '@/stores/dashboard'
import { useFiltersStore } from '@/stores/filters'
import type { AdminSeriesResponse, AdminTotalsResponse, AdminUsageModelsResponse, HistoryMetric, HistoryWindow } from '@/types/api'

/** The `by` page param of the breakdown. */
export const SPEND_BY = ['model', 'provider', 'group'] as const
export type SpendBy = (typeof SPEND_BY)[number]

/** Guard for a hash value. */
export function isSpendBy(value: string): value is SpendBy {
  return (SPEND_BY as readonly string[]).includes(value)
}

/** The `metric` page param. */
export const SPEND_METRICS: HistoryMetric[] = ['cost', 'req', 'tokin', 'tokout']

export const SPEND_METRIC_LABEL: Record<HistoryMetric, string> = {
  cost: 'Cost',
  req: 'Requests',
  tokin: 'Tokens in',
  tokout: 'Tokens out',
}

/** Guard for a hash value. */
export function isSpendMetric(value: string): value is HistoryMetric {
  return (SPEND_METRICS as readonly string[]).includes(value)
}

/** Models with their own series; the rest become "other". */
export const MODEL_BREAKDOWN_TOP_N = 10

/**
 * One ranking of the server's maximum size (100) serves the model breakdown and the reference-model
 * picker.
 */
const MODEL_RANKING_LIMIT = 100

/** The server's cap on `scope` params per series request. */
const MAX_SERIES_SCOPES = 100

/** Slower than the dashboard poll: history buckets move slowly. */
const REFRESH_MS = 60_000

/**
 * Spend data: breakdown series, model rankings, burn-down and drilldown. Actions read the global filters
 * store; call refresh() after a filter or by/metric/drill change. A group or user scope charts only that
 * series. A provider scope sums that provider's model series and has no burn-down, because providers have
 * no budget.
 */
export const useSpendStore = defineStore('spend', {
  state: () => ({
    by: 'model' as SpendBy,
    metric: 'cost' as HistoryMetric,
    /** '' lists groups, 'group:x' its users, 'user:x' its models. */
    drill: '',

    // --- breakdown chart ---
    buckets: [] as string[],
    /** Without the "other" series; see otherPoints. */
    breakdown: [] as Series[],
    /** by=model only: total minus the charted series. */
    otherPoints: null as number[] | null,
    totalPoints: [] as number[],
    /** The same total, shifted back by filters.cmpSpec.offset buckets — null unless filters.cmpSpec.requested. */
    comparisonPoints: null as number[] | null,
    /** Set when a requested comparison could not be built (provider scope), so the page can say why. */
    comparisonUnavailableReason: null as string | null,

    // --- model ranking ---
    modelRanking: [] as AdminUsageModelsResponse['models'],
    /**
     * Always ranked by req: an unpriced model costs 0, so a cost ranking cut at 100 would drop exactly
     * those.
     */
    pricingHealthRanking: [] as AdminUsageModelsResponse['models'],
    /** False when the server refused `detail=1` for this range (400 range too large) and the model ranking fell back to value-only rows, so per-model tokens, cost and free flags are absent. */
    detailAvailable: true,
    /** Same as detailAvailable, for the pricing-health ranking. */
    pricingDetailAvailable: true,

    // --- burn-down ---
    burndownBuckets: [] as string[],
    /** Per-day cost in micro-USD, not cumulative. */
    burndownPoints: [] as number[],
    /** The scope's own configured cost/month budget in micro-USD, or null when none is configured (or the scope has no budget concept — see `burndownAvailable`). */
    burndownBudgetMicros: null as number | null,

    // --- attribution drilldown ---
    drilldownRows: [] as AdminTotalsResponse['rows'],
    drilldownMetrics: [] as string[],
    /** The totals answered 404 for this level (usermodel stats off). */
    drilldownDisabled: false,

    loading: false,
    /** One error field per card, so a success in one never clears another's failure. */
    breakdownError: '',
    /** Separate from breakdownError, which a later breakdown success clears. */
    rankingError: '',
    pricingHealthError: '',
    drilldownError: '',
    burndownError: '',
    /** Own flags: these fetches run in parallel with the breakdown that `loading` covers. */
    pricingHealthLoading: false,
    drilldownLoading: false,
    burndownLoading: false,
    /**
     * True once a fetch settled for the current selection, so an empty table does not flash a skeleton on
     * every poll. Reset on a selection change.
     */
    pricingHealthLoaded: false,
    drilldownLoaded: false,
    pricingHealthWindow: null as HistoryWindow | null,
    pricingHealthSpan: null as number | null,
    drilldownWindow: null as HistoryWindow | null,
    drilldownSpan: null as number | null,
    drilldownDrillFetchedFor: null as string | null,
    /**
     * The selection `buckets` belongs to. A change clears buckets before the fetch, so old series never
     * show under new labels; a poll keeps them.
     */
    breakdownByFetchedFor: null as SpendBy | null,
    breakdownMetricFetchedFor: null as HistoryMetric | null,
    breakdownWindow: null as HistoryWindow | null,
    breakdownSpan: null as number | null,
    breakdownScope: null as string | null,
    /** One counter per concern: these fetches run concurrently. */
    breakdownReqId: 0,
    rankingReqId: 0,
    pricingHealthReqId: 0,
    burndownReqId: 0,
    drilldownReqId: 0,
    /** Only the latest refresh() may clear `loading`. */
    refreshReqId: 0,
    poller: undefined as VisibilityPoller | undefined,
  }),
  getters: {
    /** False only for a provider scope, which has no budget. */
    burndownAvailable: (): boolean => burndownScopeParam(useFiltersStore().scope) !== null,
  },
  actions: {
    /** One atomic change and one refresh(). */
    setSelection(next: { by?: SpendBy; metric?: HistoryMetric; drill?: string }): void {
      let changed = false
      if (next.by !== undefined && next.by !== this.by) {
        this.by = next.by
        changed = true
      }
      if (next.metric !== undefined && next.metric !== this.metric) {
        this.metric = next.metric
        changed = true
      }
      if (next.drill !== undefined && next.drill !== this.drill) {
        this.drill = next.drill
        changed = true
      }
      if (!changed) return
      void this.refresh()
    },
    /**
     * The breakdown runs after the ranking because it reads modelRanking. `loading` covers both, else the
     * chart shows "empty" while the ranking loads.
     */
    async refresh(): Promise<void> {
      const auth = useAuthStore()
      if (!auth.isAuthenticated) return
      const requestId = ++this.refreshReqId
      this.loading = true
      try {
        await Promise.all([
          this.fetchModelRanking().then((applied) => (applied || !this.breakdownNeedsRanking() ? this.fetchBreakdown() : undefined)),
          this.fetchPricingHealthRanking(),
          this.fetchBurndown(),
          this.fetchDrilldown(),
        ])
      } finally {
        if (requestId === this.refreshReqId) this.loading = false
      }
    },
    /** breakdownNeedsRanking is true when the current breakdown is built from the model ranking: model and provider breakdowns, and any provider scope. Group and single group/user scopes do not read it. */
    breakdownNeedsRanking(): boolean {
      const filters = useFiltersStore()
      if (filters.scope === 'all') return this.by !== 'group'
      return !(filters.scope.startsWith('group:') || filters.scope.startsWith('user:'))
    },
    /** Resolves true only when this call's ranking was applied: a failed or superseded fetch resolves false, so refresh() does not build a breakdown from a stale ranking. */
    async fetchModelRanking(): Promise<boolean> {
      const filters = useFiltersStore()
      const requestId = ++this.rankingReqId
      try {
        const { res, detail } = await fetchModelsRanking(this.metric, filters.window, filters.span)
        if (requestId !== this.rankingReqId) return false
        this.modelRanking = res.models
        this.detailAvailable = detail
        this.rankingError = ''
        return true
      } catch (err) {
        if (requestId !== this.rankingReqId) return false
        if (isAuthRejection(err)) return false
        this.rankingError = messageOf(err)
        return false
      }
    },
    async fetchPricingHealthRanking(): Promise<void> {
      const filters = useFiltersStore()
      // Reset only on a window or span change, not on a poll.
      if (this.pricingHealthWindow !== filters.window || this.pricingHealthSpan !== filters.span) {
        this.pricingHealthLoaded = false
      }
      this.pricingHealthWindow = filters.window
      this.pricingHealthSpan = filters.span
      const requestId = ++this.pricingHealthReqId
      this.pricingHealthLoading = true
      try {
        const { res, detail } = await fetchModelsRanking('req', filters.window, filters.span)
        if (requestId !== this.pricingHealthReqId) return
        this.pricingHealthRanking = res.models
        this.pricingDetailAvailable = detail
        this.pricingHealthError = ''
        this.pricingHealthLoaded = true
      } catch (err) {
        if (requestId !== this.pricingHealthReqId) return
        if (isAuthRejection(err)) return
        this.pricingHealthError = messageOf(err)
      } finally {
        if (requestId === this.pricingHealthReqId) this.pricingHealthLoading = false
      }
    },
    async fetchBreakdown(): Promise<void> {
      const filters = useFiltersStore()
      if (
        this.breakdownByFetchedFor !== this.by ||
        this.breakdownMetricFetchedFor !== this.metric ||
        this.breakdownWindow !== filters.window ||
        this.breakdownSpan !== filters.span ||
        this.breakdownScope !== filters.scope
      ) {
        this.buckets = []
      }
      this.breakdownByFetchedFor = this.by
      this.breakdownMetricFetchedFor = this.metric
      this.breakdownWindow = filters.window
      this.breakdownSpan = filters.span
      this.breakdownScope = filters.scope
      const requestId = ++this.breakdownReqId
      try {
        if (filters.scope === 'all') {
          await this.fetchBreakdownFleetWide(filters.window, filters.span, requestId)
        } else if (filters.scope.startsWith('group:') || filters.scope.startsWith('user:')) {
          await this.fetchBreakdownSingleScope(filters.scope, filters.window, filters.span, requestId)
        } else {
          await this.fetchBreakdownProviderScope(filters.scope.slice('provider:'.length), filters.window, filters.span, requestId)
        }
        if (requestId !== this.breakdownReqId) return
        this.breakdownError = ''
        if (filters.cmpSpec.requested) {
          await this.fetchComparison(filters.scope, filters.window, filters.span, filters.cmpSpec.offset, requestId)
        } else {
          this.comparisonPoints = null
          this.comparisonUnavailableReason = null
        }
      } catch (err) {
        if (requestId !== this.breakdownReqId) return
        if (isAuthRejection(err)) return
        this.breakdownError = messageOf(err)
      }
    },
    /** The fleet total has its own request: `by` can need all allowed scopes. */
    async fetchBreakdownFleetWide(window: HistoryWindow, span: number, requestId: number): Promise<void> {
      const totalRes = await this.fetchSeries(['total'], this.metric, window, span, 0)
      if (requestId !== this.breakdownReqId) return
      this.buckets = totalRes.buckets
      const total = totalRes.series.find((s) => s.scope === 'total')?.points ?? new Array<number>(totalRes.buckets.length).fill(0)
      this.totalPoints = total

      if (this.by === 'model') {
        const ids = this.modelRanking.slice(0, MODEL_BREAKDOWN_TOP_N).map((m) => `model:${m.id}`)
        if (ids.length === 0) {
          this.breakdown = []
          this.otherPoints = other(total, [])
          return
        }
        const res = await this.fetchSeries(ids, this.metric, window, span, 0)
        if (requestId !== this.breakdownReqId) return
        const top = stackTopN(res.series, MODEL_BREAKDOWN_TOP_N)
        this.breakdown = top
        this.otherPoints = other(total, top)
        return
      }

      if (this.by === 'provider') {
        const ids = this.modelRanking.slice(0, MAX_SERIES_SCOPES).map((m) => `model:${m.id}`)
        if (ids.length === 0) {
          this.breakdown = []
          this.otherPoints = null
          return
        }
        const res = await this.fetchSeries(ids, this.metric, window, span, 0)
        if (requestId !== this.breakdownReqId) return
        this.breakdown = sumByProvider(res.series)
        this.otherPoints = null
        return
      }

      const groupsRes = await adminFetch<AdminTotalsResponse>(totalsUrl({ kind: 'group', window, span, metrics: [this.metric] }))
      if (requestId !== this.breakdownReqId) return
      const groupIds = groupsRes.rows.slice(0, MAX_SERIES_SCOPES).map((r) => `group:${r.id}`)
      if (groupIds.length === 0) {
        this.breakdown = []
        this.otherPoints = null
        return
      }
      const res = await this.fetchSeries(groupIds, this.metric, window, span, 0)
      if (requestId !== this.breakdownReqId) return
      this.breakdown = res.series
      this.otherPoints = null
    },
    async fetchBreakdownSingleScope(scope: string, window: HistoryWindow, span: number, requestId: number): Promise<void> {
      const res = await this.fetchSeries([scope], this.metric, window, span, 0)
      if (requestId !== this.breakdownReqId) return
      this.buckets = res.buckets
      const points = res.series.find((s) => s.scope === scope)?.points ?? new Array<number>(res.buckets.length).fill(0)
      this.breakdown = [{ scope, points }]
      this.otherPoints = null
      this.totalPoints = points
    },
    async fetchBreakdownProviderScope(providerName: string, window: HistoryWindow, span: number, requestId: number): Promise<void> {
      const ids = this.modelRanking
        .filter((m) => m.id.startsWith(`${providerName}/`))
        .slice(0, MAX_SERIES_SCOPES)
        .map((m) => `model:${m.id}`)
      if (ids.length === 0) {
        this.buckets = []
        this.breakdown = []
        this.otherPoints = null
        this.totalPoints = []
        return
      }
      const res = await this.fetchSeries(ids, this.metric, window, span, 0)
      if (requestId !== this.breakdownReqId) return
      this.buckets = res.buckets
      const [summed] = sumByProvider(res.series)
      const points = summed?.points ?? new Array<number>(res.buckets.length).fill(0)
      this.breakdown = [{ scope: `provider:${providerName}`, points }]
      this.otherPoints = null
      this.totalPoints = points
    },
    async fetchComparison(scope: string, window: HistoryWindow, span: number, offset: number, requestId: number): Promise<void> {
      const totalScope = scope === 'all' ? 'total' : scope.startsWith('provider:') ? null : scope
      if (totalScope === null) {
        // No comparison line for a provider scope: it would double every request. Record why.
        this.comparisonPoints = null
        this.comparisonUnavailableReason = 'Comparison is not available for a single-provider scope.'
        return
      }
      const res = await this.fetchSeries([totalScope], this.metric, window, span, offset)
      if (requestId !== this.breakdownReqId) return
      this.comparisonPoints = res.series.find((s) => s.scope === totalScope)?.points ?? null
      this.comparisonUnavailableReason = null
    },
    async fetchSeries(scope: string[], metric: string, window: HistoryWindow, span: number, offset: number): Promise<AdminSeriesResponse> {
      return adminFetch<AdminSeriesResponse>(seriesUrl({ scope, metric, window, span, offset: offset || undefined }))
    },
    async fetchBurndown(): Promise<void> {
      const filters = useFiltersStore()
      const requestId = ++this.burndownReqId
      const scope = burndownScopeParam(filters.scope)
      if (scope === null) {
        this.burndownBuckets = []
        this.burndownPoints = []
        this.burndownBudgetMicros = null
        // Also reset burndown state: its superseded request cannot clear it.
        this.burndownError = ''
        this.burndownLoading = false
        return
      }
      this.burndownLoading = true
      try {
        const span = currentMonthDaySpan(new Date())
        const res = await this.fetchSeries([scope], 'cost', 'day', span, 0)
        if (requestId !== this.burndownReqId) return
        this.burndownBuckets = res.buckets
        this.burndownPoints = res.series.find((s) => s.scope === scope)?.points ?? new Array<number>(res.buckets.length).fill(0)
        this.burndownBudgetMicros = burndownBudgetMicros(scope)
        this.burndownError = ''
      } catch (err) {
        if (requestId !== this.burndownReqId) return
        if (isAuthRejection(err)) return
        this.burndownError = messageOf(err)
      } finally {
        if (requestId === this.burndownReqId) this.burndownLoading = false
      }
    },
    async fetchDrilldown(): Promise<void> {
      const filters = useFiltersStore()
      if (this.drilldownWindow !== filters.window || this.drilldownSpan !== filters.span || this.drilldownDrillFetchedFor !== this.drill) {
        this.drilldownLoaded = false
      }
      this.drilldownWindow = filters.window
      this.drilldownSpan = filters.span
      this.drilldownDrillFetchedFor = this.drill
      const requestId = ++this.drilldownReqId
      const level = drilldownLevel(this.drill)
      this.drilldownLoading = true
      try {
        // Clamped to day or month: the server checks the window before the feature gate, so an hour range
        // would hide the 404 hint behind a 400.
        const params: TotalsUrlParams =
          level.kind === 'usermodel'
            ? { kind: 'usermodel', ...dayOrMonthWindow(filters.window, filters.span), user: level.user }
            : level.kind === 'user'
              ? { kind: 'user', window: filters.window, span: filters.span, group: level.group, metrics: ['req', 'tokin', 'tokout', 'cost'] }
              : { kind: 'group', window: filters.window, span: filters.span, metrics: ['req', 'tokin', 'tokout', 'cost'] }
        const res = await adminFetch<AdminTotalsResponse>(totalsUrl(params))
        if (requestId !== this.drilldownReqId) return
        this.drilldownRows = res.rows
        this.drilldownMetrics = res.metrics
        this.drilldownDisabled = false
        this.drilldownError = ''
        this.drilldownLoaded = true
      } catch (err) {
        if (requestId !== this.drilldownReqId) return
        if (isAuthRejection(err)) return
        if (err instanceof AdminApiError && err.status === 404) {
          // A 404 means usermodel stats are off: a settled state, not an error.
          this.drilldownRows = []
          this.drilldownMetrics = []
          this.drilldownDisabled = true
          this.drilldownError = ''
          this.drilldownLoaded = true
          return
        }
        this.drilldownError = messageOf(err)
      } finally {
        if (requestId === this.drilldownReqId) this.drilldownLoading = false
      }
    },
    startPolling(): void {
      if (this.poller) return
      this.poller = createVisibilityPoller({ intervalMs: REFRESH_MS, tick: () => void this.refresh() })
      this.poller.start()
    },
    stopPolling(): void {
      this.poller?.stop()
      this.poller = undefined
    },
  },
})

type ModelsRanking = { res: AdminUsageModelsResponse; detail: boolean }

/** The metric each detail row carries a total for, so one detail response can be re-ranked by any of them. */
const DETAIL_VALUE_FIELD = { req: 'requests', tokin: 'tokensIn', tokout: 'tokensOut', cost: 'costMicroUsd' } as const

/** Detail fetches in flight per window/span, so concurrent callers with another metric share one request instead of sending their own. */
const inflightDetailRankings = new Map<string, { metric: string; promise: Promise<ModelsRanking> }>()

/** rerankDetail returns `got` re-ranked by `metric` as the server would rank it, or null when it cannot: a non-detail or truncated response is missing rows the other ranking would include. */
function rerankDetail(got: ModelsRanking, metric: string): ModelsRanking | null {
  const field = DETAIL_VALUE_FIELD[metric as keyof typeof DETAIL_VALUE_FIELD]
  if (!got.detail || !field || got.res.models.length >= MODEL_RANKING_LIMIT) return null
  if (got.res.models.some((m) => m[field] === undefined || m.requests === undefined)) return null
  const models = got.res.models
    .map((m) => ({ ...m, value: m[field]! }))
    .sort((a, b) => b.value - a.value || b.requests! - a.requests! || (a.id < b.id ? -1 : a.id > b.id ? 1 : 0))
  return { res: { ...got.res, metric, models }, detail: true }
}

/** fetchModelsRanking asks for `detail=1` except on ranges the server is known to refuse (48h, 30d); a 400 elsewhere retries once without detail. Reports which form it got. A concurrent call for the same range with another metric re-ranks the in-flight detail response instead of fetching again. */
export async function fetchModelsRanking(metric: string, window: HistoryWindow, span: number): Promise<ModelsRanking> {
  if (!modelDetailSupported(window, span)) return fetchModelsRankingOnce(metric, window, span)
  const key = `${window}|${span}`
  const inflight = inflightDetailRankings.get(key)
  if (inflight) {
    if (inflight.metric === metric) return inflight.promise
    try {
      const derived = rerankDetail(await inflight.promise, metric)
      if (derived) return derived
    } catch {
      // The shared fetch failed; this metric makes its own request below.
    }
    return fetchModelsRankingOnce(metric, window, span)
  }
  const promise = fetchModelsRankingOnce(metric, window, span)
  const entry = { metric, promise }
  inflightDetailRankings.set(key, entry)
  const clear = () => {
    if (inflightDetailRankings.get(key) === entry) inflightDetailRankings.delete(key)
  }
  promise.then(clear, clear)
  return promise
}

async function fetchModelsRankingOnce(metric: string, window: HistoryWindow, span: number): Promise<ModelsRanking> {
  const base = `/admin/api/usage/models?metric=${metric}&window=${window}&span=${span}&limit=${MODEL_RANKING_LIMIT}`
  if (!modelDetailSupported(window, span)) return { res: await adminFetch<AdminUsageModelsResponse>(base), detail: false }
  try {
    return { res: await adminFetch<AdminUsageModelsResponse>(`${base}&detail=1`), detail: true }
  } catch (err) {
    if (!(err instanceof AdminApiError) || err.status !== 400) throw err
    return { res: await adminFetch<AdminUsageModelsResponse>(base), detail: false }
  }
}

/** burndownScopeParam maps the global scope filter to the /usage/series scope this store's burn-down line requests — null for a provider scope, which has no cost series and no budget concept (see useSpendStore's own doc comment). */
function burndownScopeParam(filtersScope: string): string | null {
  if (filtersScope === 'all') return 'total'
  if (filtersScope.startsWith('group:') || filtersScope.startsWith('user:')) return filtersScope
  return null
}

/** The monthly budget in micro-USD for the burn-down scope, from the polled dashboard data. */
function burndownBudgetMicros(scope: string): number | null {
  const dashboard = useDashboardStore()
  const usd = scopeBudgetLimits(scope, dashboard.overview?.groups ?? [], dashboard.usage?.users ?? [])?.costPerMonthUSD
  return usd && usd > 0 ? usdToMicros(usd) : null
}

