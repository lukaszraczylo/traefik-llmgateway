import { defineStore } from 'pinia'

import { adminFetch, isAuthRejection, messageOf } from '@/lib/api'
import { useAuthStore } from '@/stores/auth'
import type { AdminConfigResponse } from '@/types/api'

/**
 * The redacted config and its warnings. Fetched on demand, not polled: a running replica's config never
 * changes.
 */
export const useConfigStore = defineStore('config', {
  state: () => ({
    data: null as AdminConfigResponse | null,
    loading: false,
    error: '',
    /** Latest-request-wins guard: only the newest fetch may write state. */
    reqId: 0,
  }),
  actions: {
    async fetchConfig(): Promise<void> {
      const auth = useAuthStore()
      if (!auth.isAuthenticated) return
      const requestId = ++this.reqId
      this.loading = true
      try {
        const res = await adminFetch<AdminConfigResponse>('/admin/api/config')
        if (requestId !== this.reqId) return
        this.data = res
        this.error = ''
      } catch (err) {
        if (requestId !== this.reqId) return
        if (isAuthRejection(err)) return
        this.error = messageOf(err)
      } finally {
        if (requestId === this.reqId) this.loading = false
      }
    },
    async ensureConfig(): Promise<void> {
      if (this.loading || this.data) return
      await this.fetchConfig()
    },
  },
})
