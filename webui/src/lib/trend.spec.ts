import { describe, expect, it } from 'vitest'

import { formatDelta, trendOf } from './trend'

describe('trendOf', () => {
  it('compares yesterday with the earlier days and ignores the partial today', () => {
    expect(trendOf([10, 10, 20, 999]).delta).toBe(1)
  })

  it('has no delta without a baseline', () => {
    expect(trendOf([0, 0, 5, 1]).delta).toBeNull()
    expect(trendOf([5, 1]).delta).toBeNull()
  })
})

describe('formatDelta', () => {
  it.each([
    [null, '—'],
    [0.04, 'usual'],
    [0.5, '+50%'],
    [-1, '-100%'],
    [40, '>+999%'],
  ])('formats %s', (delta, text) => {
    expect(formatDelta(delta)).toBe(text)
  })
})
