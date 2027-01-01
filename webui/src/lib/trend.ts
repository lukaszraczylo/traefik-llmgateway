// Per-row trend from daily request counters.

/** Days in a row sparkline, today included. */
export const TREND_DAYS = 14
/** Changes smaller than this read as normal. */
const USUAL_BAND = 0.05
const MAX_PERCENT = 999

export interface Trend {
  points: number[]
  /** Yesterday against the mean of the days before it, as a fraction; null without a baseline. */
  delta: number | null
}

/** points are oldest first and end today; today is partial, so it never enters the comparison. */
export function trendOf(points: number[]): Trend {
  const full = points.slice(0, -1)
  const yesterday = full.pop()
  const usual = full.length > 0 ? full.reduce((a, b) => a + b, 0) / full.length : 0
  return { points, delta: yesterday === undefined || usual === 0 ? null : yesterday / usual - 1 }
}

export function formatDelta(delta: number | null): string {
  if (delta === null) return '—'
  if (Math.abs(delta) < USUAL_BAND) return 'usual'
  const percent = Math.round(delta * 100)
  return percent > MAX_PERCENT ? `>+${MAX_PERCENT}%` : `${percent > 0 ? '+' : ''}${percent}%`
}
