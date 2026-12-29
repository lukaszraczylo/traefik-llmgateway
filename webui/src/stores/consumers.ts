import { defineStore } from 'pinia'

import { AdminApiError, adminFetch, isAuthRejection, messageOf } from '@/lib/api'
import { dayOrMonthWindow, seriesUrl, totalsUrl } from '@/lib/range'
import { useAuthStore } from '@/stores/auth'
import type { AdminConsumersResponse, AdminSeriesResponse, AdminTotalsResponse, HistoryWindow } from '@/types/api'

/** The consumers response follows the config, not traffic, so it is reused this long. */
const REFRESH_STALE_MS = 60_000

/**
 * One user's detail. Each of the three requests has its own error field, so one failure does not hide the
 * others' data.
 */
export interface UserDetailState {
  loading: boolean
  reqError: string
  costError: string
  /** '' whenever modelTotalsUnavailable is true (a 404 is an expected, named state — modelTotalsUnavailable below, not a generic error) or the fetch was skipped (userModelStatsEnabled false). */
  modelError: string
  reqSeries: AdminSeriesResponse | null
  costSeries: AdminSeriesResponse | null
  /** null while userModelStats is off (no fetch attempted), the 404 case (see modelTotalsUnavailable), or before the first fetch resolves. */
  modelTotals: AdminTotalsResponse | null
  /**
   * The usermodel call answered 404: the feature is off. Tracked apart from the overview flag, which may
   * be stale or not loaded.
   */
  modelTotalsUnavailable: boolean
  fetchedAt: number | null
  /** reqId guards against an out-of-order response overwriting a newer one (latest-request-wins) — two ranges in flight for the same user can otherwise land out of order. */
  reqId: number
  /** The (window, span) of this state's data; a change clears the data before the refetch. */
  window: HistoryWindow | null
  span: number | null
}

/** One user's per-model totals without the two series. */
export interface UserModelsState {
  loading: boolean
  error: string
  totals: AdminTotalsResponse | null
  /** The usermodel call came back 404: the feature is off server-side. */
  unavailable: boolean
  reqId: number
}

/** MAX_CACHED_USER_DETAILS caps how many opened users' detail the store keeps in memory. */
export const MAX_CACHED_USER_DETAILS = 20

/** evictOldestDetails drops the least recently fetched entries beyond the cap, never the kept user and never one still loading. */
export function evictOldestDetails(detail: Record<string, UserDetailState>, keep: string, cap: number): void {
  const ids = Object.keys(detail)
  let excess = ids.length - cap
  if (excess <= 0) return
  const candidates = ids.filter((id) => id !== keep && !detail[id]?.loading).sort((a, b) => (detail[a]?.fetchedAt ?? 0) - (detail[b]?.fetchedAt ?? 0))
  for (const id of candidates) {
    if (excess <= 0) break
    delete detail[id]
    excess--
  }
}

function emptyDetail(): UserDetailState {
  return {
    loading: false,
    reqError: '',
    costError: '',
    modelError: '',
    reqSeries: null,
    costSeries: null,
    modelTotals: null,
    modelTotalsUnavailable: false,
    fetchedAt: null,
    reqId: 0,
    window: null,
    span: null,
  }
}

/** settledError reads one Error message off a rejected PromiseSettledResult, or '' for a fulfilled one. */
function settledError(result: PromiseSettledResult<unknown>): string {
  if (result.status !== 'rejected') return ''
  return messageOf(result.reason)
}

/** Users, groups and access lists on demand, plus per-user detail on first open. */
export const useConsumersStore = defineStore('consumers', {
  state: () => ({
    data: null as AdminConsumersResponse | null,
    loading: false,
    error: '',
    fetchedAt: null as number | null,
    detail: {} as Record<string, UserDetailState>,
    models: {} as Record<string, UserModelsState>,
  }),
  actions: {
    /**
     * The `loading` guard stops a double-clicked retry from sending two requests whose answers can arrive
     * in any order.
     */
    async fetchConsumers(): Promise<void> {
      const auth = useAuthStore()
      if (!auth.isAuthenticated) return
      if (this.loading) return
      this.loading = true
      try {
        this.data = await adminFetch<AdminConsumersResponse>('/admin/api/consumers')
        this.error = ''
        this.fetchedAt = Date.now()
      } catch (err) {
        if (isAuthRejection(err)) return
        this.error = messageOf(err)
      } finally {
        this.loading = false
      }
    },
    /** Fetches only when there is no data or it is older than REFRESH_STALE_MS. */
    async ensureConsumers(): Promise<void> {
      if (this.loading) return
      if (this.data && this.fetchedAt !== null && Date.now() - this.fetchedAt < REFRESH_STALE_MS) return
      await this.fetchConsumers()
    },
    /** fetchUserModels loads only the usermodel totals (latest request wins); a 404 sets `unavailable` instead of an error. */
    async fetchUserModels(userId: string, window: HistoryWindow, span: number): Promise<void> {
      const auth = useAuthStore()
      if (!auth.isAuthenticated) return
      const prev = this.models[userId]
      const reqId = (prev?.reqId ?? 0) + 1
      this.models[userId] = { loading: true, error: '', totals: prev?.totals ?? null, unavailable: false, reqId }
      const clamped = dayOrMonthWindow(window, span)
      try {
        const totals = await adminFetch<AdminTotalsResponse>(
          totalsUrl({ kind: 'usermodel', user: userId, window: clamped.window, span: clamped.span, metrics: ['req', 'cost'] }),
        )
        if (this.models[userId]?.reqId !== reqId) return
        this.models[userId] = { loading: false, error: '', totals, unavailable: false, reqId }
      } catch (err) {
        if (this.models[userId]?.reqId !== reqId || isAuthRejection(err)) return
        const unavailable = err instanceof AdminApiError && err.status === 404
        this.models[userId] = { loading: false, error: unavailable ? '' : messageOf(err), totals: null, unavailable, reqId }
      }
    },
    /**
     * Loads the request and cost series, and the per-model totals when `userModelStatsEnabled`. Always
     * refetches. allSettled, so a failed request keeps the data of the other two. The usermodel window is
     * clamped to day or month, else the server answers 400.
     */
    async fetchUserDetail(userId: string, window: HistoryWindow, span: number, userModelStatsEnabled: boolean): Promise<void> {
      const auth = useAuthStore()
      if (!auth.isAuthenticated) return
      const existing = this.detail[userId] ?? emptyDetail()
      const requestId = existing.reqId + 1
      // A range change clears the old data so a skeleton shows; a same-range refetch keeps it.
      const rangeChanged = existing.window !== null && (existing.window !== window || existing.span !== span)
      this.detail[userId] = {
        ...existing,
        loading: true,
        reqId: requestId,
        reqSeries: rangeChanged ? null : existing.reqSeries,
        costSeries: rangeChanged ? null : existing.costSeries,
        modelTotals: rangeChanged ? null : existing.modelTotals,
        // Also clear the old errors: an error outranks loading in loadState.
        reqError: rangeChanged ? '' : existing.reqError,
        costError: rangeChanged ? '' : existing.costError,
        modelError: rangeChanged ? '' : existing.modelError,
      }
      evictOldestDetails(this.detail, userId, MAX_CACHED_USER_DETAILS)

      const clamped = dayOrMonthWindow(window, span)
      const [reqResult, costResult, modelResult] = await Promise.allSettled([
        adminFetch<AdminSeriesResponse>(seriesUrl({ scope: [`user:${userId}`], metric: 'req', window, span })),
        adminFetch<AdminSeriesResponse>(seriesUrl({ scope: [`user:${userId}`], metric: 'cost', window, span })),
        userModelStatsEnabled
          ? adminFetch<AdminTotalsResponse>(
              totalsUrl({ kind: 'usermodel', user: userId, window: clamped.window, span: clamped.span, metrics: ['req', 'cost'] }),
            )
          : Promise.resolve(null as AdminTotalsResponse | null),
      ])

      // A newer fetch for this user superseded this one.
      if (this.detail[userId]?.reqId !== requestId) return

      const authRejected = [reqResult, costResult, modelResult].some((r) => r.status === 'rejected' && isAuthRejection(r.reason))
      if (authRejected) return

      const modelTotalsUnavailable =
        modelResult.status === 'rejected' && modelResult.reason instanceof AdminApiError && modelResult.reason.status === 404

      const current = this.detail[userId] ?? emptyDetail()
      this.detail[userId] = {
        loading: false,
        // A usermodel 404 is the expected "feature off" state, not an error.
        reqError: settledError(reqResult),
        costError: settledError(costResult),
        modelError: modelTotalsUnavailable ? '' : settledError(modelResult),
        reqSeries: reqResult.status === 'fulfilled' ? reqResult.value : current.reqSeries,
        costSeries: costResult.status === 'fulfilled' ? costResult.value : current.costSeries,
        modelTotals: modelResult.status === 'fulfilled' ? modelResult.value : modelTotalsUnavailable ? null : current.modelTotals,
        modelTotalsUnavailable,
        fetchedAt: Date.now(),
        reqId: requestId,
        window,
        span,
      }
    },
  },
})
