import { defineStore } from 'pinia'

import { adminFetch, isAuthRejection, messageOf } from '@/lib/api'
import { createVisibilityPoller, type VisibilityPoller } from '@/lib/polling'
import { useAuthStore } from '@/stores/auth'
import { useToastsStore } from '@/stores/toasts'
import type { AdminEventsResponse, AdminEventView } from '@/types/api'

/** Events poll interval, the same as the dashboard's. */
export const EVENTS_POLL_MS = 5000

/** The server's ring capacity (events.go eventRingCap); a smaller limit would hide events. */
const EVENTS_LIMIT = 200

/** Events from GET /admin/api/events, polled only while a page that shows them is mounted. */
export const useEventsStore = defineStore('events', {
  state: () => ({
    /** Newest first, exactly as the server orders them — see types/api.ts's AdminEventsResponse doc comment. */
    events: [] as AdminEventView[],
    /**
     * 'replica' means this replica's in-memory ring, because Redis is unreachable or unconfigured: the
     * view must say so.
     */
    source: 'replica' as 'redis' | 'replica',
    replica: '',
    /** The ring's fixed capacity (events.go: eventRingCap) — lets the view show "N of capacity" rather than a bare list length. */
    capacity: 0,
    /** Set only when Redis is configured and the read failed. */
    degraded: false,
    lastUpdated: null as Date | null,
    error: '',
    /**
     * The kind and user filters live here so the page can keep them synced with the hash, including Back
     * and Forward. kindFilter '' means every kind.
     */
    kindFilter: '',
    userFilter: '',
    poller: undefined as VisibilityPoller | undefined,
    /** Same in-flight guard as the dashboard store. */
    refreshing: false,
    toastedForFailure: false,
  }),
  actions: {
    async refresh(): Promise<void> {
      const auth = useAuthStore()
      if (!auth.isAuthenticated) return
      if (this.refreshing) return
      this.refreshing = true
      // Read before this result: lastUpdated is null until the first success.
      const hadDataBefore = this.lastUpdated !== null
      try {
        const res = await adminFetch<AdminEventsResponse>(`/admin/api/events?limit=${EVENTS_LIMIT}`)
        this.events = res.events
        this.source = res.source
        this.replica = res.replica
        this.capacity = res.capacity
        this.degraded = res.degraded ?? false
        this.lastUpdated = new Date()
        this.error = ''
        this.toastedForFailure = false
      } catch (err) {
        // A 401/403 already rejected the key.
        if (isAuthRejection(err)) return
        this.error = messageOf(err)
        // Toast only when data was already shown, once per streak.
        if (hadDataBefore && !this.toastedForFailure) {
          useToastsStore().push({ kind: 'error', message: `Events refresh failed: ${this.error}` })
        }
        this.toastedForFailure = true
      } finally {
        this.refreshing = false
      }
    },
    setKindFilter(kind: string): void {
      this.kindFilter = kind
    },
    /** Raw text; the view normalizes it. */
    setUserFilter(user: string): void {
      this.userFilter = user
    },
    startPolling(): void {
      if (this.poller) return
      this.poller = createVisibilityPoller({ intervalMs: EVENTS_POLL_MS, tick: () => void this.refresh() })
      this.poller.start()
    },
    stopPolling(): void {
      this.poller?.stop()
      this.poller = undefined
    },
  },
})
