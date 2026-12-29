import { defineStore } from 'pinia'

import { adminFetch, isAuthRejection, messageOf } from '@/lib/api'
import { createVisibilityPoller, type VisibilityPoller } from '@/lib/polling'
import { useAuthStore } from '@/stores/auth'
import { useToastsStore } from '@/stores/toasts'
import type { AdminOverviewResponse, AdminTargetsResponse, AdminUsageResponse } from '@/types/api'

const POLL_MS = 5000

/** Overview, usage and targets, polled together as the fleet-wide data of every page. */
export const useDashboardStore = defineStore('dashboard', {
  state: () => ({
    overview: null as AdminOverviewResponse | null,
    usage: null as AdminUsageResponse | null,
    targets: null as AdminTargetsResponse | null,
    lastUpdated: null as Date | null,
    error: '',
    poller: undefined as VisibilityPoller | undefined,
    /**
     * In-flight guard: a refresh slower than POLL_MS must not overlap the next one and show older data
     * last.
     */
    refreshing: false,
    /** One toast per failure streak; reset by a fully successful refresh. */
    toastedForFailure: false,
  }),
  actions: {
    async refresh(): Promise<void> {
      const auth = useAuthStore()
      if (!auth.isAuthenticated) return
      if (this.refreshing) return
      this.refreshing = true
      try {
        await this.doRefresh()
      } finally {
        this.refreshing = false
      }
    },
    async doRefresh(): Promise<void> {
      // Read before this tick assigns results: it says whether data was on screen already. A failed fetch
      // never clears it.
      const hadDataBefore = this.overview !== null || this.usage !== null || this.targets !== null

      const [overviewResult, usageResult, targetsResult] = await Promise.allSettled([
        adminFetch<AdminOverviewResponse>('/admin/api/overview'),
        adminFetch<AdminUsageResponse>('/admin/api/usage'),
        adminFetch<AdminTargetsResponse>('/admin/api/targets'),
      ])

      // Each section is assigned on its own: one failing endpoint must not blank the others.
      if (overviewResult.status === 'fulfilled') this.overview = overviewResult.value
      if (usageResult.status === 'fulfilled') this.usage = usageResult.value
      if (targetsResult.status === 'fulfilled') this.targets = targetsResult.value

      const failures: { label: string; reason: unknown }[] = []
      if (overviewResult.status === 'rejected') failures.push({ label: 'overview', reason: overviewResult.reason })
      if (usageResult.status === 'rejected') failures.push({ label: 'usage', reason: usageResult.reason })
      if (targetsResult.status === 'rejected') failures.push({ label: 'targets', reason: targetsResult.reason })

      if (failures.length === 0) {
        this.lastUpdated = new Date()
        this.error = ''
        this.toastedForFailure = false
        return
      }

      // A 401/403 already rejected the key and the AuthGate takes over.
      const authRejected = failures.some(({ reason }) => isAuthRejection(reason))
      if (authRejected) return

      // A partial failure still advances lastUpdated.
      if (failures.length < 3) this.lastUpdated = new Date()
      this.error = failures.map(({ label, reason }) => `${label}: ${messageOf(reason)}`).join('; ')

      // Toast only when data was already shown, once per streak; a first-load failure is an error state
      // instead.
      if (hadDataBefore && !this.toastedForFailure) {
        useToastsStore().push({ kind: 'error', message: `Dashboard refresh failed: ${this.error}` })
      }
      this.toastedForFailure = true
    },
    /** Idempotent and safe before a key exists: refresh() does nothing until then. */
    startPolling(): void {
      if (this.poller) return
      this.poller = createVisibilityPoller({ intervalMs: POLL_MS, tick: () => this.refresh().then(() => this.error !== '') })
      this.poller.start()
    },
  },
})
