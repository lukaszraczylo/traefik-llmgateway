import { describe, expect, it } from 'vitest'

import { formatLastSeen } from './last-seen'

const NOW = new Date(Date.UTC(2026, 3, 16, 12, 0, 0))
const NOW_SECONDS = Math.floor(NOW.getTime() / 1000)

describe('formatLastSeen', () => {
  it.each([
    [undefined, 'never'],
    [0, 'never'],
  ])('%s seconds -> "never" (types/api.ts: 0/omitted means never seen or the feature is off)', (seconds, expected) => {
    expect(formatLastSeen(seconds, NOW)).toBe(expected)
  })

  it.each([
    ['under a minute, at the boundary', 59, 'just now'],
    ['in the future (clock skew, clamped to 0)', -500, 'just now'],
    ['exactly one minute', 60, '1m ago'],
    ['minutes', 5 * 60, '5m ago'],
    ['hours', 3 * 3600, '3h ago'],
    ['just short of a day', 86400 - 60, '23h ago'],
    ['days under the month threshold', 10 * 86400, '10d ago'],
    ['months at/beyond the month threshold', 90 * 86400, '3mo ago'],
  ])('%s', (_name, age, expected) => {
    expect(formatLastSeen(NOW_SECONDS - age, NOW)).toBe(expected)
  })

  it('defaults `now` to the real current time when omitted', () => {
    const nowSeconds = Math.floor(Date.now() / 1000)
    expect(formatLastSeen(nowSeconds)).toBe('just now')
  })
})
