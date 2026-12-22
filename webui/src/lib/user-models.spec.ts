import { describe, expect, it } from 'vitest'

import { userModelRows } from './user-models'

describe('userModelRows', () => {
  it('sorts by cost, then requests, and counts a missing value as 0', () => {
    const rows = userModelRows([
      { id: 'cheap-busy', values: { req: 90, cost: 5 } },
      { id: 'dear', values: { req: 1, cost: 900 } },
      { id: 'free-busy', values: { req: 40 } },
      { id: 'free-quiet', values: { req: 2, cost: 0 } },
    ])
    expect(rows.map((r) => [r.id, r.cost, r.req])).toEqual([
      ['dear', 900, 1],
      ['cheap-busy', 5, 90],
      ['free-busy', 0, 40],
      ['free-quiet', 0, 2],
    ])
  })
})
