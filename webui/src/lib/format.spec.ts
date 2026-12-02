import { describe, expect, it } from 'vitest'

import { formatBucketLabel, formatCompactCount, formatContextWindow, formatCostAxis, formatCostDisplay, formatElapsedAgo, formatLimits, formatLatencyMs, formatModelCostHover, formatPercentAxis, formatPercentValue, formatUntil, refreshDetailLabel, refreshLabel, userSourceLabel, ZERO_TIME } from './format'

describe('refreshLabel', () => {
  it('reads "discovery off" when discovery is disabled, regardless of lastRefresh', () => {
    expect(refreshLabel(false, ZERO_TIME)).toBe('discovery off')
    expect(refreshLabel(false, new Date().toISOString())).toBe('discovery off')
    expect(refreshLabel(false, undefined)).toBe('discovery off')
  })

  it('reads "pending" when discovery is enabled but lastRefresh is still the unset sentinel', () => {
    expect(refreshLabel(true, ZERO_TIME)).toBe('pending')
  })

  it('reads "pending" when discovery is enabled and lastRefresh is undefined (edge case)', () => {
    expect(refreshLabel(true, undefined)).toBe('pending')
  })

  it('reads the relative-time "refreshed (Ns ago)" text once discovery has completed a refresh', () => {
    const oneMinuteAgo = new Date(Date.now() - 60_000).toISOString()
    expect(refreshLabel(true, oneMinuteAgo)).toMatch(/^refreshed \(\d+s ago\)$/)
  })
})

// TestAdminOverview_ProviderLastErrAfterFailedRefresh's webui counterpart:
// the accordion DETAIL row (folded review minor, v0.22 review round) must
// share refreshLabel's own three-state logic instead of calling
// formatTimestamp directly — the bug this closes was a discovery-off
// provider's expanded row still reading the raw "never" right next to a
// trigger row that correctly said "discovery off".
describe('refreshDetailLabel', () => {
  it('reads "discovery off" when discovery is disabled, regardless of lastRefresh', () => {
    expect(refreshDetailLabel(false, ZERO_TIME)).toBe('discovery off')
    expect(refreshDetailLabel(false, undefined)).toBe('discovery off')
  })

  it('reads "pending" when discovery is enabled but lastRefresh is still the unset sentinel', () => {
    expect(refreshDetailLabel(true, ZERO_TIME)).toBe('pending')
  })

  it('reads the full formatTimestamp date/time once discovery has completed a refresh, not a relative "(Ns ago)"', () => {
    const iso = new Date(2026, 7, 21, 12, 0, 0).toISOString()
    const got = refreshDetailLabel(true, iso)
    expect(got).not.toMatch(/ago/)
    expect(got).not.toBe('pending')
    expect(got).not.toBe('discovery off')
  })
})

// Feature v0.23: per-model metadata exposure (context window, per-token
// cost). formatContextWindow is table-driven over good/edge cases;
// formatModelCostHover covers the free/priced split of the
// hover-detail.
//
// Review fix: binary-K/M (÷1024) applies ONLY when tokens is an exact
// power of two; a decimal, round-thousands count uses decimal-K/M
// (÷1000) instead — see formatContextWindow's own doc comment for why a
// plain "tokens % 1024 == 0" check cannot tell these two cases apart
// (128000 divides evenly by 1024 too, yet must render as decimal "128k",
// not binary "125k").
describe('formatContextWindow', () => {
  it.each([
    // Genuine binary sizes (exact powers of two) — binary-K/M.
    { tokens: 262144, want: '256k' }, // 2^18 — LM Studio's own worked example
    { tokens: 131072, want: '128k' }, // 2^17
    { tokens: 32768, want: '32k' }, // 2^15
    { tokens: 8192, want: '8k' }, // 2^13
    { tokens: 1024, want: '1k' }, // 2^10 — boundary
    { tokens: 1_048_576, want: '1M' }, // 2^20 — binary M-tier boundary
    // Decimal, marketing-style round counts — NOT powers of two, even
    // when they happen to be exact multiples of 1024 (128000 = 125 ×
    // 1024) — decimal-K/M.
    { tokens: 128_000, want: '128k' }, // review regression: was "125k"
    { tokens: 1_500, want: '1.5k' },
    { tokens: 9_950, want: '10k' },
    { tokens: 1_500_000, want: '1.5M' },
    { tokens: 1_000_000, want: '1M' }, // review regression: was "977k"
    { tokens: 2_000_000, want: '2M' }, // review regression: was "1953k"
    // Plain digits under 1024, either path.
    { tokens: 512, want: '512' },
    { tokens: 0, want: '0' },
  ])('formatContextWindow($tokens) = $want', ({ tokens, want }) => {
    expect(formatContextWindow(tokens)).toBe(want)
  })
})

describe('formatModelCostHover', () => {
  it('renders "free" when both sides are exactly 0', () => {
    expect(formatModelCostHover(0, 0)).toBe('free')
  })

  it('renders "in $X / out $Y per MTok" for a priced model', () => {
    expect(formatModelCostHover(1.25, 10)).toBe('in $1.25 / out $10.00 per MTok')
  })

  it('renders a sub-dollar price with two decimals', () => {
    expect(formatModelCostHover(0.19, 0.51)).toBe('in $0.19 / out $0.51 per MTok')
  })
})

// Discovery circuit breaker (feat/provider-health, round 3): openUntil's
// future-time counterpart to formatAgo's past-time "(Ns ago)". Only
// caller today is ProviderHealthPanel.vue's healthBadgeLabel, rendering
// the breaker's live "open (in Ns)" countdown.
describe('formatUntil', () => {
  it('renders "" for the unset zero-time sentinel', () => {
    expect(formatUntil(ZERO_TIME)).toBe('')
  })

  it('renders "" for undefined', () => {
    expect(formatUntil(undefined)).toBe('')
  })

  it('renders "in Ns" for a future timestamp', () => {
    const inFortyTwoSeconds = new Date(Date.now() + 42_000).toISOString()
    expect(formatUntil(inFortyTwoSeconds)).toMatch(/^in \d+s$/)
  })

  it('renders "" for a timestamp already in the past — a stale poll must not show a negative countdown', () => {
    const oneMinuteAgo = new Date(Date.now() - 60_000).toISOString()
    expect(formatUntil(oneMinuteAgo)).toBe('')
  })
})

// Usage-count compact display (v0.23 addendum): SI-style, 3 significant
// figures, floor-not-round (the same honesty rule formatRatePercent
// already applies to the success-rate badge — a count must never appear
// to have crossed a boundary it has not actually reached).
describe('formatCompactCount', () => {
  it.each([
    // Below 10,000: exact integer with thousands separators.
    { n: 0, want: '0' },
    { n: 999, want: '999' },
    { n: 1_000, want: '1,000' }, // the 999/1000 boundary
    { n: 9_999, want: '9,999' },
    // k tier.
    { n: 10_000, want: '10k' },
    { n: 12_345, want: '12.3k' },
    { n: 456_789, want: '456k' },
    { n: 999_949, want: '999k' }, // floor, not round: stays 999k
    { n: 999_950, want: '999k' }, // the classic round-up edge — floor must NOT bump this to 1,000k
    { n: 999_999, want: '999k' },
    // M tier.
    { n: 1_000_000, want: '1M' },
    { n: 1_234_567, want: '1.23M' },
    { n: 45_600_000, want: '45.6M' },
    { n: 999_999_999, want: '999M' }, // just under the 1e9 boundary
    // Review fix: IEEE-754 precision regressions. 8_700_000 / 1_000_000
    // is not exactly representable in binary floating point (the double
    // closest to 8.7 sits a hair BELOW it); the old
    // `Math.floor(scaled*factor)/factor` implementation floored that
    // slightly-under value to 869 instead of 870, rendering "8.69M".
    { n: 8_700_000, want: '8.7M' },
    { n: 1_130_000, want: '1.13M' },
    // B tier.
    { n: 1_000_000_000, want: '1B' }, // the 1e9 boundary itself
    { n: 1_230_000_000, want: '1.23B' },
    { n: 12_345_000_000, want: '12.3B' },
  ])('formatCompactCount($n) = $want', ({ n, want }) => {
    expect(formatCompactCount(n)).toBe(want)
  })

  it('preserves the sign for a negative count (defensive — counts are never negative in practice)', () => {
    expect(formatCompactCount(-15_000_000)).toBe('-15M')
  })
})

// Latency panel (feat: instrument upstream latency, webui surface):
// avgTtfbMs/avgDurationMs arrive from admin.go as plain millisecond
// floats. formatLatencyMs is deliberately a plain rounding, not a
// floor-not-round boundary rule like formatCompactCount above — these are
// averages with no discrete threshold a reader could misinterpret as
// crossed.
describe('formatPercentValue', () => {
  it.each([
    { n: 0, want: '0%' },
    { n: 99.5, want: '99.5%' },
    { n: 12.3456, want: '12.35%' },
    { n: 100, want: '100%' },
  ])('formatPercentValue($n) = $want', ({ n, want }) => {
    expect(formatPercentValue(n)).toBe(want)
  })
})

describe('formatLatencyMs', () => {
  it.each([
    { ms: 0, want: '0ms' },
    { ms: 42.7, want: '43ms' }, // sub-1000ms rounds to the nearest ms
    { ms: 999.4, want: '999ms' }, // just under the 1000ms/1s boundary
    { ms: 1000, want: '1.0s' }, // the boundary itself switches to seconds
    { ms: 1234, want: '1.2s' },
    { ms: 12_345, want: '12.3s' },
  ])('formatLatencyMs($ms) = $want', ({ ms, want }) => {
    expect(formatLatencyMs(ms)).toBe(want)
  })
})

// History chart bucket labels (limits.go's windowKey: hour/day/month
// fixed-width digit strings, bucketFor always formats in UTC). Review
// finding: the hour case previously rendered its bucket's bare hour digits
// with no timezone indicator, reading as local time to a reader outside
// UTC even though bucketFor never buckets in local time.
describe('formatBucketLabel', () => {
  it('labels an hour bucket with an explicit "UTC" suffix, not a bare local-looking hour', () => {
    expect(formatBucketLabel('2026082114', 'hour')).toBe('14:00 UTC')
  })

  it('labels a day bucket as a calendar date, no timezone suffix needed', () => {
    // toLocaleDateString(undefined, ...) follows the RUNNER's own default
    // locale (e.g. "Aug 21" under en-US, "21 Aug" under en-GB) — the
    // expectation is computed the identical way, not hardcoded, so this
    // stays locale-independent rather than pinning one CI environment's
    // ordering.
    const want = new Date(2026, 7, 21).toLocaleDateString(undefined, { month: 'short', day: 'numeric' })
    expect(formatBucketLabel('20260821', 'day')).toBe(want)
  })

  it('labels a month bucket as a calendar month/year, no timezone suffix needed', () => {
    const want = new Date(2026, 7, 1).toLocaleDateString(undefined, { month: 'short', year: 'numeric' })
    expect(formatBucketLabel('202608', 'month')).toBe(want)
  })
})

// Target health (feat/target-health): formatElapsedAgo is formatAgo's bare
// "Ns ago" counterpart — no parentheses — so a caller can compose it into
// either "unhealthy (Ns ago)" or "Ns ago via probe" without stripping
// punctuation back out. The explicit `now` parameter keeps every case
// below exact instead of racing Date.now() between computing the fixture
// and asserting on it.
describe('formatElapsedAgo', () => {
  const now = new Date('2026-09-03T12:00:00Z').getTime()

  it('renders "" for the unset zero-time sentinel', () => {
    expect(formatElapsedAgo(ZERO_TIME, now)).toBe('')
  })

  it('renders "" for undefined', () => {
    expect(formatElapsedAgo(undefined, now)).toBe('')
  })

  it('renders "" for an unparseable timestamp', () => {
    expect(formatElapsedAgo('not-a-date', now)).toBe('')
  })

  it('renders "0s ago" for a timestamp equal to now', () => {
    expect(formatElapsedAgo(new Date(now).toISOString(), now)).toBe('0s ago')
  })

  it('renders "Ns ago" for a timestamp seconds in the past', () => {
    expect(formatElapsedAgo(new Date(now - 42_000).toISOString(), now)).toBe('42s ago')
  })

  it('renders whole elapsed seconds for a timestamp minutes in the past — no unit beyond seconds', () => {
    expect(formatElapsedAgo(new Date(now - 90_000).toISOString(), now)).toBe('90s ago')
  })

  it('floors a future timestamp at 0s rather than showing a negative countdown (defensive — a clock-skewed lastCheck)', () => {
    expect(formatElapsedAgo(new Date(now + 5_000).toISOString(), now)).toBe('0s ago')
  })

  it('defaults `now` to Date.now() when omitted', () => {
    const iso = new Date(Date.now() - 5_000).toISOString()
    expect(formatElapsedAgo(iso)).toMatch(/^\d+s ago$/)
  })
})

describe('rounding boundaries', () => {
  it.each([
    { name: 'k rounding never reaches 1000k', tokens: 999_999, want: '1M' },
    { name: 'just under the cutoff stays k', tokens: 999_499, want: '999k' },
    { name: 'cutoff moves to M', tokens: 999_500, want: '1M' },
  ])('formatContextWindow: $name', ({ tokens, want }) => {
    expect(formatContextWindow(tokens)).toBe(want)
  })

  it.each([
    { name: 'rounds before the second cutoff', ms: 999.6, want: '1.0s' },
    { name: 'plain ms', ms: 120, want: '120ms' },
    { name: 'NaN', ms: NaN, want: '—' },
    { name: 'Infinity', ms: Infinity, want: '—' },
  ])('formatLatencyMs: $name', ({ ms, want }) => {
    expect(formatLatencyMs(ms)).toBe(want)
  })
})

describe('cost display formatters', () => {
  it.each([
    { name: 'zero', micros: 0, display: '$0.0000', axis: '$0' },
    { name: 'sub-cent keeps precision', micros: 1_234, display: '$0.0012', axis: '$0.0012' },
    { name: 'under a dollar', micros: 500_000, display: '$0.5000', axis: '$0.5' },
    { name: 'a few dollars', micros: 2_688_800, display: '$2.69', axis: '$2.69' },
    { name: 'hundreds', micros: 999_000_000, display: '$999.00', axis: '$999' },
    { name: 'thousands', micros: 1_500_000_000, display: '$1,500', axis: '$1,500' },
    { name: 'negative', micros: -2_000_000, display: '-$2.00', axis: '-$2' },
    { name: 'NaN', micros: NaN, display: '—', axis: '—' },
  ])('$name', ({ micros, display, axis }) => {
    expect(formatCostDisplay(micros)).toBe(display)
    expect(formatCostAxis(micros)).toBe(axis)
  })
})

describe('formatPercentAxis', () => {
  it.each([
    { rate: 0, want: '0%' },
    { rate: 0.005, want: '0.5%' },
    { rate: 0.01, want: '1%' },
    { rate: 0.045, want: '4.5%' },
    { rate: 0.05, want: '5%' },
  ])('$rate -> $want', ({ rate, want }) => {
    expect(formatPercentAxis(rate)).toBe(want)
  })
})

describe('formatLimits', () => {
  it('returns none when unset or empty', () => {
    expect(formatLimits(undefined)).toBe('none')
    expect(formatLimits({})).toBe('none')
  })

  it('renders tokens per minute', () => {
    expect(formatLimits({ tokensPerMinute: 500 })).toBe('tok/min 500')
  })

  it('renders pacing with its source', () => {
    expect(formatLimits({ pacing: { startPct: 80, maxDelay: '10s' } }, { pacing: 'memberLimits:friends' })).toBe(
      'pace from 80% up to 10s (memberLimits:friends)',
    )
  })

  it('appends each field source when given', () => {
    expect(
      formatLimits(
        { requestsPerMinute: 9, tokensPerMinute: 100 },
        { requestsPerMinute: 'user', tokensPerMinute: 'memberLimits:friends' },
      ),
    ).toBe('req/min 9 (user), tok/min 100 (memberLimits:friends)')
  })
})

describe('userSourceLabel', () => {
  it('reads "OIDC" for an OIDC virtual user', () => {
    expect(userSourceLabel('oidc')).toBe('OIDC')
  })

  it('keeps the other sources as they are', () => {
    expect(userSourceLabel('inline')).toBe('inline')
    expect(userSourceLabel('file')).toBe('file')
    expect(userSourceLabel('anonymous')).toBe('anonymous')
  })
})
