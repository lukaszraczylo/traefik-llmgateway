import { defineStore } from 'pinia'

import { aliasTargetMap } from '@/lib/alias-display'
import { adminFetch, isAuthRejection, messageOf } from '@/lib/api'
import { useAuthStore } from '@/stores/auth'
import type { AdminCatalogModel, AdminCatalogResponse } from '@/types/api'

/**
 * Models and prices change only on a discovery refresh or a config reload, so the catalog stays fresh far
 * longer than the 5s overview. Its router counters do move with traffic; refreshRouters refetches them.
 */
const STALE_MS = 5 * 60 * 1000

/**
 * GET /admin/api/catalog, fetched on demand, indexed by canonical "provider/model" id: the same id as
 * usage rows and `model:` series scopes.
 */
export const useCatalogStore = defineStore('catalog', {
  state: () => ({
    data: null as AdminCatalogResponse | null,
    fetchedAt: null as Date | null,
    loading: false,
    error: '',
    /** Latest request wins. */
    reqId: 0,
  }),
  getters: {
    stale(state): boolean {
      if (!state.fetchedAt) return true
      return Date.now() - state.fetchedAt.getTime() > STALE_MS
    },
    modelsById(state): Map<string, AdminCatalogModel> {
      const map = new Map<string, AdminCatalogModel>()
      for (const provider of state.data?.providers ?? []) {
        for (const model of provider.models) map.set(model.id, model)
      }
      return map
    },
    /** aliasTargets maps each configured alias id to the model it points at, so any view listing a requested model id can mark an alias. */
    aliasTargets(state): Map<string, string> {
      return aliasTargetMap(state.data?.aliases)
    },
  },
  actions: {
    /** Fetches when never loaded or stale; `force` skips the check. */
    async ensureLoaded(force = false): Promise<void> {
      if (!force && this.data && !this.stale) return
      await this.fetch()
    },
    async fetch(): Promise<void> {
      const auth = useAuthStore()
      if (!auth.isAuthenticated) return
      const requestId = ++this.reqId
      this.loading = true
      try {
        const res = await adminFetch<AdminCatalogResponse>('/admin/api/catalog')
        // Stale: a newer fetch() call already superseded this one.
        if (requestId !== this.reqId) return
        this.data = res
        this.fetchedAt = new Date()
        this.error = ''
      } catch (err) {
        if (requestId !== this.reqId) return
        if (isAuthRejection(err)) {
          return
        }
        this.error = messageOf(err)
      } finally {
        if (requestId === this.reqId) this.loading = false
      }
    },
  },
})
