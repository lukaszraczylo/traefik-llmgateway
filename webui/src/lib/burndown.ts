// Pure math for the budget burn-down: cumulative month-to-date spend against a budget, and the run-out date.
// All month boundaries are UTC, because the server's cost buckets are.
import { monthProgress } from '@/lib/forecast'

const MS_PER_DAY = 24 * 60 * 60 * 1000

/** Days in the UTC month of `now`. */
function daysInMonthUTC(now: Date): number {
  const year = now.getUTCFullYear()
  const month = now.getUTCMonth()
  return (Date.UTC(year, month + 1, 1) - Date.UTC(year, month, 1)) / MS_PER_DAY
}

/** Day buckets elapsed in the current UTC month, today included. */
export function currentMonthDaySpan(now: Date): number {
  return now.getUTCDate()
}

/** Turns per-day values (oldest first) into a running total. */
export function cumulative(points: number[]): number[] {
  let sum = 0
  return points.map((p) => (sum += p))
}

/** Below this many elapsed days there is no run-out projection: one day of spend overstates the rate. */
export const MIN_ELAPSED_DAYS = 1

/**
 * The date spend crosses `limitMicros` at the month-to-date daily rate. Null without a budget, without
 * spend, or before MIN_ELAPSED_DAYS; `now` when already exceeded.
 */
export function runOutDate(mtdMicros: number, limitMicros: number, now: Date): Date | null {
  if (limitMicros <= 0) return null
  if (mtdMicros >= limitMicros) return new Date(now.getTime())

  const elapsedDays = monthProgress(now) * daysInMonthUTC(now)
  if (elapsedDays < MIN_ELAPSED_DAYS) return null

  const dailyRateMicros = mtdMicros / elapsedDays
  if (dailyRateMicros <= 0) return null

  const remainingMicros = limitMicros - mtdMicros
  const daysToExhaust = remainingMicros / dailyRateMicros
  return new Date(now.getTime() + daysToExhaust * MS_PER_DAY)
}

/** BUDGET_LINE_MAX_RATIO is how far above spend the budget may sit before its line is hidden. */
export const BUDGET_LINE_MAX_RATIO = 10

/** budgetLineVisible hides a budget line so far above spend that it flattens the spend curve against the axis. */
export function budgetLineVisible(spentMicros: number, budgetMicros: number): boolean {
  return budgetMicros <= BUDGET_LINE_MAX_RATIO * spentMicros
}
