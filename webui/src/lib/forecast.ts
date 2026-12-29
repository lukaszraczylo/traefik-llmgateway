// Pure month-to-date to month-end cost projection. All month math is UTC, because costPerMonthMicroUsd
// accumulates per UTC month.

import { usdToMicros } from '@/lib/usage-bars'

/**
 * No projection below this fraction of the month (about the first 13 to 15 hours): one early request
 * would extrapolate wildly.
 */
export const MIN_PROJECTION_FRACTION = 0.02

/** Elapsed fraction [0, 1) of the UTC month of `now`. */
export function monthProgress(now: Date): number {
  const year = now.getUTCFullYear()
  const month = now.getUTCMonth()
  const monthStart = Date.UTC(year, month, 1)
  const nextMonthStart = Date.UTC(year, month + 1, 1)
  const elapsedMs = now.getTime() - monthStart
  const totalMs = nextMonthStart - monthStart
  return elapsedMs / totalMs
}

/** mtd / elapsed fraction, rounded to whole micro-USD; null below MIN_PROJECTION_FRACTION. */
export function projectMonthEnd(mtdMicros: number, elapsedFraction: number): number | null {
  if (!(elapsedFraction >= MIN_PROJECTION_FRACTION)) return null
  return Math.round(mtdMicros / elapsedFraction)
}

/** The projection against costPerMonthUSD. Limit and remaining are null without a limit or a projection. */
export interface CostHeadroom {
  limitMicros: number | null
  /** Negative once the projection crosses the limit. */
  remainingMicros: number | null
  willExceed: boolean
}

/** A limit that is undefined, 0 or negative means unlimited. */
export function headroom(projectedMicros: number | null, limitUsd: number | undefined): CostHeadroom {
  if (projectedMicros === null || limitUsd === undefined || limitUsd <= 0) {
    return { limitMicros: null, remainingMicros: null, willExceed: false }
  }
  const limitMicros = usdToMicros(limitUsd)
  const remainingMicros = limitMicros - projectedMicros
  return { limitMicros, remainingMicros, willExceed: remainingMicros < 0 }
}

export const NOT_ENOUGH_DATA = 'not enough data yet'

export const WILL_EXCEED_TITLE = 'Projected to exceed the configured cost/month limit'

/** MonthCostProjection is monthCostProjection's own result: the projected month-end micro-USD total (null below MIN_PROJECTION_FRACTION, projectMonthEnd's own convention), and whether it crosses the entry's own configured cost/month limit. */
export interface MonthCostProjection {
  micros: number | null
  willExceed: boolean
}

/** Projects one entry's month-end cost and checks it against that entry's monthly limit. */
export function monthCostProjection(entry: { costPerMonthMicroUsd: number; limits?: { costPerMonthUSD?: number } }, now: Date): MonthCostProjection {
  const projected = projectMonthEnd(entry.costPerMonthMicroUsd, monthProgress(now))
  if (projected === null) return { micros: null, willExceed: false }
  return { micros: projected, willExceed: headroom(projected, entry.limits?.costPerMonthUSD).willExceed }
}
