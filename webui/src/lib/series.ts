// Pure math on /usage/series responses.

import { parseScope } from '@/lib/scope'
import type { HistoryWindow } from '@/types/api'

export interface Series {
  scope: string
  points: number[]
}

/** A missing point counts as 0. */
function sumSeries(points: number[]): number {
  let total = 0
  for (const p of points) total += p
  return total
}

/** The n series with the largest totals; ties keep the input order. */
export function stackTopN(series: Series[], n: number): Series[] {
  if (n <= 0) return []
  return [...series].sort((a, b) => sumSeries(b.points) - sumSeries(a.points)).slice(0, n)
}

/**
 * Total minus the charted series per bucket, floored at 0: the two come from separate requests and can
 * differ slightly.
 */
export function other(totalPoints: number[], charted: Series[]): number[] {
  return totalPoints.map((total, i) => {
    let chartedSum = 0
    for (const s of charted) chartedSum += s.points[i] ?? 0
    return Math.max(0, total - chartedSum)
  })
}

/**
 * Sums `model:` series by provider (the first path segment), largest first. Cost, request and token
 * metrics have no provider scope.
 */
export function sumByProvider(series: Series[]): Series[] {
  const byProvider = new Map<string, number[]>()
  for (const s of series) {
    const parsed = parseScope(s.scope)
    const id = parsed?.kind === 'model' ? parsed.id : s.scope
    const slash = id.indexOf('/')
    const provider = slash === -1 ? id : id.slice(0, slash)
    const acc = byProvider.get(provider) ?? new Array<number>(s.points.length).fill(0)
    for (let i = 0; i < s.points.length; i++) acc[i] = (acc[i] ?? 0) + (s.points[i] ?? 0)
    byProvider.set(provider, acc)
  }
  const grouped = Array.from(byProvider.entries()).map(([scope, points]) => ({ scope, points }))
  return activeSeries(grouped).sort((a, b) => sumSeries(b.points) - sumSeries(a.points))
}

/** activeSeries drops series whose points sum to zero, so a legend lists only entities that had traffic in the window. The chart-wide total is unchanged. */
export function activeSeries<T extends { points: readonly (number | null)[] }>(series: T[]): T[] {
  return series.filter((s) => sumSeries(s.points.map((p) => p ?? 0)) > 0)
}

/** activeScopes is the set of scope ids that had any traffic in `series`. */
export function activeScopes(series: Series[]): Set<string> {
  return new Set(activeSeries(series).map((s) => s.scope))
}

/** Per-bucket ratio; null where the denominator is 0. */
export function ratioSeries(numerator: number[], denominator: number[]): (number | null)[] {
  return denominator.map((d, i) => (d > 0 ? (numerator[i] ?? 0) / d : null))
}

export interface StackedSeries {
  series: Series[]
  /** Per-bucket sum of every series beyond `top`; null when none fall beyond it. */
  other: number[] | null
}

/** seriesToStacked keeps the `top` series by total for stacking and folds the rest into one bucket-aligned `other`. */
export function seriesToStacked(series: Series[], top: number): StackedSeries {
  const ranked = [...series].sort((a, b) => sumSeries(b.points) - sumSeries(a.points))
  const kept = ranked.slice(0, Math.max(0, top))
  const rest = ranked.slice(kept.length)
  if (rest.length === 0) return { series: kept, other: null }
  const width = Math.max(...series.map((s) => s.points.length))
  const sum = new Array<number>(width).fill(0)
  for (const s of rest) for (let i = 0; i < width; i++) sum[i] = (sum[i] ?? 0) + (s.points[i] ?? 0)
  return { series: kept, other: sum }
}

export interface PlotSplit<T> {
  buckets: string[]
  points: T[]
  /** Value of the dropped current bucket; null when nothing was dropped. */
  partial: T | null
  /** The current bucket is plotted for lack of history: label the last tick `so far`. */
  soFar: boolean
}

const MIN_COMPLETE_BUCKETS = 2

/**
 * Keeps the unfinished current bucket out of a plot. At period offset 0 the last point is dropped, unless fewer than two
 * complete ones would remain. A series with no labels passes `[]` for buckets. Cut a comparison line with offset 0 too,
 * so that it stays aligned.
 */
export function splitPartial<T>(buckets: readonly string[], points: readonly T[], offset: number): PlotSplit<T> {
  const whole: PlotSplit<T> = { buckets: [...buckets], points: [...points], partial: null, soFar: false }
  if (offset !== 0 || points.length === 0) return whole
  if (points.length <= MIN_COMPLETE_BUCKETS) return { ...whole, soFar: true }
  return { buckets: buckets.slice(0, -1), points: points.slice(0, -1), partial: points[points.length - 1] as T, soFar: false }
}

const CURRENT_BUCKET: Record<HistoryWindow, string> = { hour: 'This hour', day: 'Today', month: 'This month' }

/** The line under a chart whose current bucket is not plotted. */
export function partialNote(window: HistoryWindow, value: string): string {
  return `${CURRENT_BUCKET[window]} so far: ${value}. Not plotted.`
}
