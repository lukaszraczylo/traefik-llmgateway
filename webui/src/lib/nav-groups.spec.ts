import { describe, expect, it } from 'vitest'

import { NAV_GROUPS, navAlerts } from './nav-groups'
import { DEFAULT_PAGE, PAGE_IDS } from './pages'

describe('NAV_GROUPS', () => {
  it('every PAGE_ID appears exactly once in NAV_GROUPS', () => {
    const ids = NAV_GROUPS.flatMap((g) => g.items.map((i) => i.id))
    expect([...ids].sort()).toEqual([...PAGE_IDS].sort())
    expect(new Set(ids).size).toBe(ids.length)
  })

  it('groups pages by task and pins Config last', () => {
    expect(NAV_GROUPS.map((g) => [g.label, g.items.map((i) => i.id)])).toEqual([
      [null, ['overview', 'usage']],
      ['Health', ['reliability', 'events']],
      ['Gateway', ['models', 'routers', 'targets']],
      ['Access', ['users']],
      [null, ['config']],
    ])
  })

  it('defaults to overview', () => {
    expect(DEFAULT_PAGE).toBe('overview')
  })
})

describe('navAlerts', () => {
  it('is empty before any data has loaded and when nothing is wrong', () => {
    expect(navAlerts(null, null)).toEqual({})
    expect(navAlerts({ providers: [{ healthState: 'closed' }] }, { mcpServers: [{ health: { state: 'healthy' } }], agents: [{}] })).toEqual({})
  })

  it('counts failing providers and unhealthy targets', () => {
    const alerts = navAlerts(
      { providers: [{ healthState: 'open' }, { healthState: 'closed', lastErr: 'x' }, { healthState: 'closed' }] },
      { mcpServers: [{ health: { state: 'unhealthy' } }], agents: [{ health: { state: 'unknown' } }] },
    )
    expect(alerts).toEqual({ models: 2, targets: 1 })
  })
})
