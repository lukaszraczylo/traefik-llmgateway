import { describe, expect, it } from 'vitest'

import {
  breakerRows, isProviderFailing,
  ratePercentSeries,
  dayRateTitle,
  formatErrorRatePercent,
  formatRatePercent,
  isModelDegraded,
  minuteRateTitle,
  PROVIDER_RATE_AMBER_THRESHOLD,
  PROVIDER_RATE_DESTRUCTIVE_THRESHOLD,
  providerErrorRate,
  providerRateStatus,
  providerSuccessRate,
} from './provider-rate'

describe('providerSuccessRate', () => {
  it('computes (attempts-failures)/attempts for a healthy provider', () => {
    expect(providerSuccessRate(100, 1)).toBeCloseTo(0.99)
  })

  it('computes 1 (100%) for zero failures', () => {
    expect(providerSuccessRate(50, 0)).toBe(1)
  })

  it('computes 0 for every attempt failing', () => {
    expect(providerSuccessRate(10, 10)).toBe(0)
  })

  it('returns null for zero attempts (no traffic, not a 0/0 NaN)', () => {
    expect(providerSuccessRate(0, 0)).toBeNull()
  })

  it('returns null for a negative attempts count (defensive edge case)', () => {
    expect(providerSuccessRate(-1, 0)).toBeNull()
  })

  it('returns null for a non-finite attempts count (folded review minor: NaN-guard the badge props)', () => {
    expect(providerSuccessRate(Number.NaN, 0)).toBeNull()
    expect(providerSuccessRate(Number.POSITIVE_INFINITY, 0)).toBeNull()
  })

  it('treats a non-finite failures count as 0 rather than propagating NaN', () => {
    expect(providerSuccessRate(10, Number.NaN)).toBe(1)
  })
})

describe('providerRateStatus', () => {
  it('is no-traffic for a null rate', () => {
    expect(providerRateStatus(null)).toBe('no-traffic')
  })

  it('is healthy at exactly the amber threshold (boundary is inclusive on the healthy side)', () => {
    expect(providerRateStatus(PROVIDER_RATE_AMBER_THRESHOLD)).toBe('healthy')
  })

  it('is healthy at a perfect 100% rate', () => {
    expect(providerRateStatus(1)).toBe('healthy')
  })

  it('is degraded just under the amber threshold', () => {
    expect(providerRateStatus(PROVIDER_RATE_AMBER_THRESHOLD - 0.001)).toBe('degraded')
  })

  it('is degraded at exactly the destructive threshold (boundary is inclusive on the degraded side)', () => {
    expect(providerRateStatus(PROVIDER_RATE_DESTRUCTIVE_THRESHOLD)).toBe('degraded')
  })

  it('is severe just under the destructive threshold', () => {
    expect(providerRateStatus(PROVIDER_RATE_DESTRUCTIVE_THRESHOLD - 0.001)).toBe('severe')
  })

  it('is severe at a rate of 0', () => {
    expect(providerRateStatus(0)).toBe('severe')
  })
})

describe('isModelDegraded', () => {
  it('is false with no traffic (attempts 0)', () => {
    expect(isModelDegraded(0, 0)).toBe(false)
  })

  it('is false for a healthy model (100%)', () => {
    expect(isModelDegraded(20, 0)).toBe(false)
  })

  it('is true for a model below the amber threshold', () => {
    expect(isModelDegraded(100, 5)).toBe(true)
  })

  it('is true for a severely degraded model too (severe is a subset of degraded-or-worse)', () => {
    expect(isModelDegraded(10, 10)).toBe(true)
  })
})

describe('formatRatePercent', () => {
  it('floors rather than rounds, so only a true 100% rate ever shows 100%', () => {
    expect(formatRatePercent(0.994)).toBe('99%')
    // Round would have bumped this to "100%" (99.5 rounds up) — floor
    // correctly keeps it "99%": the rate is not actually a perfect 100%.
    expect(formatRatePercent(0.995)).toBe('99%')
    expect(formatRatePercent(0.999)).toBe('99%')
  })

  it('shows 100% only for an exact rate of 1', () => {
    expect(formatRatePercent(1)).toBe('100%')
  })

  it('floors 0 to "0%"', () => {
    expect(formatRatePercent(0)).toBe('0%')
  })
})

describe('minuteRateTitle', () => {
  it('reports no traffic distinctly when attemptsMinute is 0', () => {
    expect(minuteRateTitle(0, 0)).toBe('no traffic in the last minute')
  })

  it('uses singular attempt/failure wording for a count of exactly 1', () => {
    expect(minuteRateTitle(1, 1)).toBe('1 attempt, 1 failure in the last minute (0%)')
  })

  it('pluralizes attempts independently of a singular failure count, with the floored percent', () => {
    expect(minuteRateTitle(12, 1)).toBe('12 attempts, 1 failure in the last minute (91%)')
  })

  it('omits failures from wording only via the count itself (0 failures still says "0 failures")', () => {
    expect(minuteRateTitle(5, 0)).toBe('5 attempts, 0 failures in the last minute (100%)')
  })
})

describe('dayRateTitle', () => {
  it('reports no traffic distinctly when attemptsDay is 0 (per-model badge fallback, SHOULD-2)', () => {
    expect(dayRateTitle(0, 0)).toBe('no traffic today')
  })

  it('uses singular attempt/failure wording for a count of exactly 1', () => {
    expect(dayRateTitle(1, 1)).toBe('1 attempt, 1 failure today (0%)')
  })

  it('pluralizes independently, with the floored percent', () => {
    expect(dayRateTitle(12, 1)).toBe('12 attempts, 1 failure today (91%)')
  })

  it('says "today" rather than "in the last minute" — the only wording difference from minuteRateTitle', () => {
    expect(dayRateTitle(5, 0)).toBe('5 attempts, 0 failures today (100%)')
  })
})

describe('providerErrorRate', () => {
  it('is 1 minus the success rate', () => {
    expect(providerErrorRate(100, 1)).toBeCloseTo(0.01)
  })

  it('is null for zero attempts (no traffic), never a fabricated 0', () => {
    expect(providerErrorRate(0, 0)).toBeNull()
  })

  it('is 1 when every attempt failed', () => {
    expect(providerErrorRate(10, 10)).toBe(1)
  })
})

describe('formatErrorRatePercent', () => {
  it('ceils rather than floors, so a genuinely non-zero rate never rounds down to "0%"', () => {
    expect(formatErrorRatePercent(0.001)).toBe('1%')
    expect(formatErrorRatePercent(0.011)).toBe('2%')
  })

  it('renders exactly 0 as "0%"', () => {
    expect(formatErrorRatePercent(0)).toBe('0%')
  })

  it('renders null as "no data", never "0%"', () => {
    expect(formatErrorRatePercent(null)).toBe('no data')
  })

  it('does not clamp a rate above 1 (should not occur with real counters, but is not silently capped)', () => {
    expect(formatErrorRatePercent(1.8)).toBe('180%')
  })

  it('renders null as the caller-supplied nullLabel instead of the "no data" default', () => {
    expect(formatErrorRatePercent(null, 'no traffic')).toBe('no traffic')
  })
})

describe('breakerRows', () => {
  const p = (name: string, healthState: 'closed' | 'open' | 'half-open', extra: { openUntil?: string; lastErr?: string } = {}) => ({
    name,
    healthState,
    openUntil: extra.openUntil ?? '0001-01-01T00:00:00Z',
    lastErr: extra.lastErr, attemptsDay: 0, failuresDay: 0,
  })

  it('open and half-open sorted first', () => {
    const rows = breakerRows({
      providers: [p('a-closed', 'closed'), p('b-half', 'half-open'), p('c-closed', 'closed'), p('d-open', 'open', { openUntil: '2026-01-01T00:00:00Z' })],
    })
    expect(rows.map((r) => r.provider)).toEqual(['d-open', 'b-half', 'a-closed', 'c-closed'])
    expect(rows.map((r) => r.state)).toEqual(['open', 'half-open', 'closed', 'closed'])
  })

  it('sorts by name within the same state', () => {
    const rows = breakerRows({ providers: [p('z', 'open'), p('m', 'open')] })
    expect(rows.map((r) => r.provider)).toEqual(['m', 'z'])
  })

  it('carries openUntil and lastErr, blank when unset', () => {
    const [row] = breakerRows({ providers: [p('x', 'open', { openUntil: '2026-01-01T00:00:00Z', lastErr: 'boom' })] })
    expect(row).toEqual({ provider: 'x', state: 'open', openUntil: '2026-01-01T00:00:00Z', lastErr: 'boom', degraded: false })
    expect(breakerRows({ providers: [p('y', 'closed')] })[0]!.lastErr).toBe('')
  })

  it('puts closed-with-error (degraded) after half-open and before healthy', () => {
    const rows = breakerRows({ providers: [p('a-ok', 'closed'), p('b-err', 'closed', { lastErr: 'x' }), p('c-half', 'half-open'), p('d-open', 'open')] })
    expect(rows.map((r) => r.provider)).toEqual(['d-open', 'c-half', 'b-err', 'a-ok'])
    expect(rows.map((r) => r.degraded)).toEqual([false, false, true, false])
  })

  it('returns nothing without an overview', () => {
    expect(breakerRows(null)).toEqual([])
  })

  it('breakerRows marks a closed provider with upstreamErrors as degraded', () => {
    const rows = breakerRows({ providers: [{ ...p('a', 'closed'), upstreamErrors: [{ upstream: 'http://x', error: 'boom' }] }] })
    expect(rows[0]!.degraded).toBe(true)
  })

  it('breakerRows shows the first upstream error when lastErr is empty', () => {
    const errs = [
      { upstream: 'http://x', error: 'boom' },
      { upstream: 'http://y', error: 'bang' },
    ]
    const [one] = breakerRows({ providers: [{ ...p('a', 'closed'), upstreamErrors: errs.slice(0, 1) }] })
    expect(one!.lastErr).toBe('http://x: boom')
    const [two] = breakerRows({ providers: [{ ...p('a', 'closed'), upstreamErrors: errs }] })
    expect(two!.lastErr).toBe('http://x: boom (+1 more)')
    const [own] = breakerRows({ providers: [{ ...p('a', 'closed', { lastErr: 'real' }), upstreamErrors: errs }] })
    expect(own!.lastErr).toBe('real')
  })

  it('breakerRows keeps a closed provider with neither healthy', () => {
    const [row] = breakerRows({ providers: [{ ...p('a', 'closed'), upstreamErrors: [] }] })
    expect(row!.degraded).toBe(false)
    expect(row!.lastErr).toBe('')
  })
})

describe('ratePercentSeries', () => {
  it('computes percent of attempts per bucket', () => {
    expect(ratePercentSeries([1, 5], [100, 10])).toEqual([1, 50])
  })
  it('gives null, never NaN, for a bucket with no attempts', () => {
    expect(ratePercentSeries([0, 3], [0, 0])).toEqual([null, null])
    expect(ratePercentSeries([2], [Number.NaN])).toEqual([null])
  })
  it('treats a missing part as zero', () => {
    expect(ratePercentSeries([], [10])).toEqual([0])
  })
})

describe('isProviderFailing', () => {
  it('needs the minimum sample and more than 1 failure in 10', () => {
    expect(isProviderFailing(19, 19)).toBe(false)
    expect(isProviderFailing(20, 2)).toBe(false)
    expect(isProviderFailing(20, 3)).toBe(true)
  })

  it('marks a closed breaker row degraded', () => {
    const [row] = breakerRows({ providers: [{ name: 'a', healthState: 'closed', openUntil: '', attemptsDay: 50, failuresDay: 50 }] })
    expect(row.degraded).toBe(true)
  })
})
