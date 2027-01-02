import { describe, expect, it } from 'vitest'

import { countOrUnknown, formatCount, isStoreDown } from '@/lib/usage-store'

describe('usage-store', () => {
  it('hides the counter when the store is down', () => {
    expect(countOrUnknown(0, true)).toBeNull()
    expect(countOrUnknown(12, undefined)).toBe(12)
  })

  it('reads a store outage off the usage users', () => {
    expect(isStoreDown({ users: [{}, { storeDown: true }] })).toBe(true)
    expect(isStoreDown({ users: [{}] })).toBe(false)
    expect(isStoreDown(null)).toBe(false)
  })

  it('renders an unknown counter as a dash, never 0', () => {
    expect(formatCount(null)).toBe('—')
    expect(formatCount(0)).toBe('0')
  })
})
