// Success and error rate math for providers and models.

import type { AdminProviderView, ProviderHealthState } from '@/types/api'

/** A success rate (0 to 1) below this is degraded. */
export const PROVIDER_RATE_AMBER_THRESHOLD = 0.99

/** Below this it is severe. */
export const PROVIDER_RATE_DESTRUCTIVE_THRESHOLD = 0.9

/** Attempts needed today before a failure rate says anything about a provider. */
export const PROVIDER_FAILING_MIN_ATTEMPTS = 20

/** isProviderFailing reports a provider whose requests fail today, whatever its discovery breaker says. */
export function isProviderFailing(attemptsDay: number, failuresDay: number): boolean {
  return attemptsDay >= PROVIDER_FAILING_MIN_ATTEMPTS && providerRateStatus(providerSuccessRate(attemptsDay, failuresDay)) === 'severe'
}

export interface ProviderTrouble {
  healthState: string
  lastErr?: string
  attemptsDay?: number
  failuresDay?: number
}

/** A provider an operator should look at: open breaker, recorded error or failing requests. */
export function isProviderInTrouble(p: ProviderTrouble): boolean {
  return p.healthState === 'open' || !!p.lastErr || isProviderFailing(p.attemptsDay ?? 0, p.failuresDay ?? 0)
}

/** 'no-traffic' means no attempts; it is never shown as 100%. */
export type ProviderRateStatus = 'no-traffic' | 'healthy' | 'degraded' | 'severe'

/** Success rate 0 to 1, or null without attempts. A non-finite `failures` counts as 0. */
export function providerSuccessRate(attempts: number, failures: number): number | null {
  if (!Number.isFinite(attempts) || attempts <= 0) return null
  const safeFailures = Number.isFinite(failures) ? failures : 0
  return (attempts - safeFailures) / attempts
}

export function providerRateStatus(rate: number | null): ProviderRateStatus {
  if (rate === null) return 'no-traffic'
  if (rate < PROVIDER_RATE_DESTRUCTIVE_THRESHOLD) return 'severe'
  if (rate < PROVIDER_RATE_AMBER_THRESHOLD) return 'degraded'
  return 'healthy'
}

/** True for a model with traffic below the amber threshold, severe included. */
export function isModelDegraded(attemptsDay: number, failuresDay: number): boolean {
  const rate = providerSuccessRate(attemptsDay, failuresDay)
  return rate !== null && rate < PROVIDER_RATE_AMBER_THRESHOLD
}

/** Floored, so only zero failures shows "100%". */
export function formatRatePercent(rate: number): string {
  if (rate >= 1) return '100%'
  return `${Math.floor(rate * 100)}%`
}

/**
 * failures/attempts, computed directly: 1 - successRate adds float error that ceils 1% to "2%". Null
 * without attempts.
 */
export function providerErrorRate(attempts: number, failures: number): number | null {
  if (!Number.isFinite(attempts) || attempts <= 0) return null
  const safeFailures = Number.isFinite(failures) ? failures : 0
  return safeFailures / attempts
}

/** Ceiled, so a real error rate never shows 0%. Null shows `nullLabel`. Not clamped to 100%. */
export function formatErrorRatePercent(rate: number | null, nullLabel = 'no data'): string {
  if (rate === null) return nullLabel
  if (rate <= 0) return '0%'
  return `${Math.ceil(rate * 100)}%`
}

function countWord(n: number, singular: string, plural: string): string {
  return n === 1 ? singular : plural
}

/**
 * Title text of the provider badge, from the minute window, e.g. "12 attempts, 1 failure in the last
 * minute (91%)".
 */
export function minuteRateTitle(attemptsMinute: number, failuresMinute: number): string {
  if (attemptsMinute <= 0) return 'no traffic in the last minute'
  const rate = providerSuccessRate(attemptsMinute, failuresMinute)
  const pct = rate === null ? '' : ` (${formatRatePercent(rate)})`
  return `${attemptsMinute} ${countWord(attemptsMinute, 'attempt', 'attempts')}, ${failuresMinute} ${countWord(failuresMinute, 'failure', 'failures')} in the last minute${pct}`
}

/** Title text of a model badge, from the day window: models have no minute counters. */
export function dayRateTitle(attemptsDay: number, failuresDay: number): string {
  if (attemptsDay <= 0) return 'no traffic today'
  const rate = providerSuccessRate(attemptsDay, failuresDay)
  const pct = rate === null ? '' : ` (${formatRatePercent(rate)})`
  return `${attemptsDay} ${countWord(attemptsDay, 'attempt', 'attempts')}, ${failuresDay} ${countWord(failuresDay, 'failure', 'failures')} today${pct}`
}

export interface BreakerRow {
  provider: string
  state: ProviderHealthState
  openUntil: string
  lastErr: string
  /** Closed breaker that still reports a last error, a failing upstream or failing requests. */
  degraded: boolean
}

type BreakerSource = Pick<AdminProviderView, 'name' | 'healthState' | 'openUntil' | 'lastErr' | 'upstreamErrors' | 'attemptsDay' | 'failuresDay'>

const BREAKER_STATE_ORDER: Record<ProviderHealthState, number> = { open: 0, 'half-open': 1, closed: 2 }

/** Sort tier: open, half-open, closed with an error, healthy. */
function breakerTier(r: BreakerRow): number {
  return r.state === 'closed' && !r.degraded ? 3 : BREAKER_STATE_ORDER[r.state]
}

/** The last error, or the first upstream error (with a count of the rest) when there is none. */
function breakerErrText(p: BreakerSource): string {
  if (p.lastErr) return p.lastErr
  const ups = p.upstreamErrors ?? []
  if (ups.length === 0) return ''
  const first = `${ups[0]!.upstream}: ${ups[0]!.error}`
  return ups.length > 1 ? `${first} (+${ups.length - 1} more)` : first
}

/** One row per provider, ordered open, half-open, degraded, healthy; ties by name. */
export function breakerRows(overview: { providers: ReadonlyArray<BreakerSource> } | null): BreakerRow[] {
  const rows = (overview?.providers ?? []).map((p) => {
    const lastErr = breakerErrText(p)
    return {
      provider: p.name,
      state: p.healthState,
      openUntil: p.openUntil,
      lastErr,
      degraded: p.healthState === 'closed' && (lastErr !== '' || isProviderFailing(p.attemptsDay, p.failuresDay)),
    }
  })
  return rows.sort((a, b) => breakerTier(a) - breakerTier(b) || a.provider.localeCompare(b.provider))
}

/** Per-bucket `part` as a percent of `attempts`; null where a bucket has no attempts, never NaN. */
export function ratePercentSeries(part: readonly number[], attempts: readonly number[]): (number | null)[] {
  return attempts.map((a, i) => (Number.isFinite(a) && a > 0 ? (100 * (part[i] ?? 0)) / a : null))
}
