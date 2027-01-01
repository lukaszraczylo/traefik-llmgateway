import { defineStore } from 'pinia'

import { adminFetch, isAuthRejection, messageOf } from '@/lib/api'
import { createVisibilityPoller } from '@/lib/polling'
import type { VisibilityPoller } from '@/lib/polling'
import { seriesUrl } from '@/lib/range'
import { TOP_USERS_METRICS_BY_MODE, topUsersCapCheckResult, topUsersTotalsUrl } from '@/lib/top-users'
import type { Series } from '@/lib/series'
import { useAuthStore } from '@/stores/auth'
import { useDashboardStore } from '@/stores/dashboard'
import { useFiltersStore } from '@/stores/filters'
import type { AdminSeriesResponse, AdminTotalsResponse, AdminUsageModelsResponse, HistoryMetric, HistoryWindow } from '@/types/api'

const REFRESH_MS = 60_000
const TOP_N = 5
const TOTAL_SCOPE = 'total'
const TOTAL_METRICS = ['req', 'tokin', 'tokout', 'cost'] as const
const COMPARED_METRICS = ['req', 'tokin', 'tokout', 'cost'] as const

type TotalMetric = (typeof TOTAL_METRICS)[number]
type Points = Record<TotalMetric, number[]>

const emptyPoints = (): Points => ({ req: [], tokin: [], tokout: [], cost: [] })
const emptyError = () => ({ traffic: '', users: '' })
/** The server's cap on `scope` params per series request. */
const MAX_SCOPES = 100

/** Upstream failures and gateway rejections over the range; previous is null when there is no comparable period. */
export interface RangeErrors {
  upstream: number
  rejected: number
  previous: number | null
}

export const RANGE_TOO_LARGE = 'Too many configured users to rank for this range. Pick a shorter range.'

export const useOverviewStore = defineStore('overview', {
  state: () => ({
    buckets: [] as string[],
    totals: emptyPoints(),
    previous: null as Points | null,
    /** Null when not loaded, or when the range has no hour or day counters. */
    errors: null as RangeErrors | null,
    topModelSeries: [] as Series[],
    topModels: [] as AdminUsageModelsResponse['models'],
    topUserRows: [] as AdminTotalsResponse['rows'],
    trafficLoaded: false,
    usersLoaded: false,
    error: emptyError(),
    lastUpdated: null as Date | null,
    fetchedFor: '',
    reqId: 0,
    poller: undefined as VisibilityPoller | undefined,
  }),
  actions: {
    async refresh(): Promise<void> {
      if (!useAuthStore().isAuthenticated) return
      const filters = useFiltersStore()
      const key = `${filters.window}:${filters.span}`
      if (key !== this.fetchedFor) this.clearData()
      this.fetchedFor = key
      const id = ++this.reqId
      const { window, span } = filters
      // The tiles always show a baseline, so the previous period is read whenever retention holds it.
      const offset = filters.cmpSpec.available ? filters.cmpSpec.offset : 0
      await Promise.all([this.loadTraffic(id, window, span, offset), this.loadUsers(id, window, span), this.loadErrors(id, window, span, offset)])
      if (id === this.reqId) this.lastUpdated = new Date()
    },
    clearData(): void {
      this.buckets = []
      this.totals = emptyPoints()
      this.previous = null
      this.errors = null
      this.topModelSeries = []
      this.topModels = []
      this.topUserRows = []
      this.trafficLoaded = this.usersLoaded = false
      this.error = emptyError()
    },
    async series(scope: string[], metric: HistoryMetric, window: HistoryWindow, span: number, offset: number): Promise<AdminSeriesResponse> {
      return adminFetch<AdminSeriesResponse>(seriesUrl({ scope, metric, window, span, offset: offset || undefined }))
    },
    async loadTraffic(id: number, window: HistoryWindow, span: number, offset: number): Promise<void> {
      try {
        const totalOf = async (metric: HistoryMetric, off: number) => {
          const res = await this.series([TOTAL_SCOPE], metric, window, span, off)
          return { buckets: res.buckets, points: res.series.find((s) => s.scope === TOTAL_SCOPE)?.points ?? [] }
        }
        // The ranking does not depend on the series, so it runs beside the first batch.
        const rankingRequest = adminFetch<AdminUsageModelsResponse>(`/admin/api/usage/models?metric=req&window=${window}&span=${span}&limit=${TOP_N}`)
        rankingRequest.catch(() => undefined) // a failing series batch never awaits it; the real error surfaces below
        const current = await Promise.all(TOTAL_METRICS.map((m) => totalOf(m, 0)))
        const prior = offset > 0 ? await Promise.all(COMPARED_METRICS.map((m) => totalOf(m, offset))) : null
        const ranking = await rankingRequest
        const scopes = ranking.models.map((m) => `model:${m.id}`)
        const top = scopes.length > 0 ? (await this.series(scopes, 'req', window, span, 0)).series : []
        if (id !== this.reqId) return
        this.buckets = current[0]?.buckets ?? []
        this.totals = { req: current[0]!.points, tokin: current[1]!.points, tokout: current[2]!.points, cost: current[3]!.points }
        this.previous = prior ? { req: prior[0]!.points, tokin: prior[1]!.points, tokout: prior[2]!.points, cost: prior[3]!.points } : null
        this.topModels = ranking.models
        this.topModelSeries = top
        this.trafficLoaded = true
        this.error.traffic = ''
      } catch (err) {
        if (id === this.reqId && !isAuthRejection(err)) this.error.traffic = messageOf(err)
      }
    },
    /** Failures have hour and day counters only; an unreadable count stays null rather than zero. */
    async loadErrors(id: number, window: HistoryWindow, span: number, offset: number): Promise<void> {
      if (window === 'month') {
        this.errors = null
        return
      }
      const providers = (useDashboardStore().overview?.providers ?? []).map((p) => `provider:${p.name}`)
      const sum = async (scope: string[], metric: 'fail' | 'rej', off: number): Promise<number> => {
        const res = await adminFetch<AdminSeriesResponse>(seriesUrl({ scope, metric, window, span, offset: off || undefined }))
        return res.series.reduce((n, s) => n + s.points.reduce((a, b) => a + b, 0), 0)
      }
      const period = async (off: number) => {
        const chunks: string[][] = []
        for (let i = 0; i < providers.length; i += MAX_SCOPES) chunks.push(providers.slice(i, i + MAX_SCOPES))
        const [rejected, ...failed] = await Promise.all([sum(['total'], 'rej', off), ...chunks.map((c) => sum(c, 'fail', off))])
        return { upstream: failed.reduce((a, b) => a + b, 0), rejected: rejected! }
      }
      try {
        const [now, prior] = await Promise.all([period(0), offset > 0 ? period(offset) : null])
        if (id !== this.reqId) return
        this.errors = { ...now, previous: prior ? prior.upstream + prior.rejected : null }
      } catch (err) {
        if (id === this.reqId && !isAuthRejection(err)) this.errors = null
      }
    },
    async loadUsers(id: number, window: HistoryWindow, span: number): Promise<void> {
      const configured = useDashboardStore().usage?.users.length ?? null
      if (topUsersCapCheckResult(configured, TOP_USERS_METRICS_BY_MODE.req.length, span)) {
        this.topUserRows = []
        this.usersLoaded = false
        this.error.users = RANGE_TOO_LARGE
        return
      }
      try {
        const res = await adminFetch<AdminTotalsResponse>(topUsersTotalsUrl(window, span, 'req'))
        if (id !== this.reqId) return
        this.topUserRows = res.rows
        this.usersLoaded = true
        this.error.users = ''
      } catch (err) {
        if (id === this.reqId && !isAuthRejection(err)) this.error.users = messageOf(err)
      }
    },
    startPolling(): void {
      if (this.poller) return
      this.poller = createVisibilityPoller({ intervalMs: REFRESH_MS, tick: () => this.refresh() })
      this.poller.start()
    },
    stopPolling(): void {
      this.poller?.stop()
      this.poller = undefined
    },
  },
})
