import { describe, expect, it } from 'vitest'

import { groupModelSections } from '@/lib/group-models'

const groups = [
  { name: 'a', visibleModels: [{ id: 'p/m', kind: 'model' as const, provider: 'p' }, { id: 'fast', kind: 'router' as const }] },
  { name: 'b', visibleModels: [{ id: 'p/m', kind: 'model' as const, provider: 'p' }, { id: 'cheap', kind: 'alias' as const, provider: 'p' }] },
]

describe('groupModelSections', () => {
  it('orders routers, aliases, providers and records which groups hold each name', () => {
    const out = groupModelSections(groups)
    expect(out.map((s) => s.label)).toEqual(['Smart routers', 'Aliases', 'p'])
    expect([...out[2]!.rows[0]!.groups]).toEqual(['a', 'b'])
  })

  it('filters by model name and drops empty sections', () => {
    expect(groupModelSections(groups, 'FAS').map((s) => s.label)).toEqual(['Smart routers'])
  })
})
