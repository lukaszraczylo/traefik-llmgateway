import type { HistoryWindow } from '@/types/api'

/** Whether a window can show cache savings; `note` is the caveat or the reason. */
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
