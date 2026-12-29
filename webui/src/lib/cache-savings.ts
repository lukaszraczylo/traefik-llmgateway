import type { HistoryWindow } from '@/types/api'

/**
 * CacheSavingsStatus is cacheSavingsStatus's own result: whether the
 * requested bucket window can report a cache-savings figure at all, and
 * any caveat text worth showing alongside a figure that IS available but
 * incomplete.
 */
export interface CacheSavingsStatus {
  available: boolean
  note: string | null
}

/**
 * Says whether cacheSavedMicroUsd is available for `window`, with a caveat: 'hour' has none (cache hits
 * are stored per day), and 'month' covers only the 35 days of day-counter retention.
 */
export function cacheSavingsStatus(window: HistoryWindow): CacheSavingsStatus {
  if (window === 'hour') {
    return { available: false, note: 'Cache savings are not tracked per hour — pick a day or month range instead.' }
  }
  if (window === 'month') {
    return { available: true, note: 'Covers only the most recent 35 days (day-bucket retention), not the full selected range.' }
  }
  return { available: true, note: null }
}
