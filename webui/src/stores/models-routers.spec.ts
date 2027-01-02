import { createPinia, setActivePinia } from 'pinia'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import { useCatalogStore } from '@/stores/catalog'
import { useModelsStore } from '@/stores/models'

vi.mock('@/lib/api', () => ({
  adminFetch: vi.fn().mockRejectedValue(new Error('boom')),
  AdminApiError: class extends Error {},
  isAuthRejection: () => false,
  messageOf: (e: Error) => e.message,
}))

beforeEach(() => setActivePinia(createPinia()))

describe('models store routers', () => {
  it('keeps the routers when ranking and performance fail', async () => {
    const catalog = useCatalogStore()
    catalog.ensureLoaded = async () => {
      catalog.data = { providers: [], routers: [{ name: 'auto' }] } as never
      catalog.fetchedAt = new Date()
    }
    const models = useModelsStore()
    await models.fetch()
    expect(models.error).toBe('')
    expect(models.usageError).toBe('boom')
    expect(models.routers.map((r) => r.name)).toEqual(['auto'])
    expect(models.routersUpdatedAt).not.toBeNull()
  })
})
