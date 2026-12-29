/** The four states of a data view. */
export type LoadState = 'skeleton' | 'error' | 'empty' | 'ready'

export interface LoadStateInput {
  /** Whether a fetch for the CURRENT selection is in flight (or has never yet completed) — a background refresh of data already on screen does not count (see hasData's own precedence below). */
  loading: boolean
  /** Whether there is currently displayable data for the CURRENT selection — false right after a filter/selection change clears the previous selection's data, not just on a cold first load. */
  hasData: boolean
  /** The store's current error message, '' when there is none. */
  error: string
}

/**
 * Data on screen wins: a background refresh or its failure never replaces it with a skeleton or an error.
 * Without data: error, then skeleton while loading, else empty.
 */
export function loadState({ loading, hasData, error }: LoadStateInput): LoadState {
  if (hasData) return 'ready'
  if (error) return 'error'
  if (loading) return 'skeleton'
  return 'empty'
}

/** A ready chart without any non-zero point becomes 'empty'. */
export function emptyWhenAllZero(state: LoadState, series: readonly { data: readonly (number | null)[] }[]): LoadState {
  if (state !== 'ready') return state
  const hasTraffic = series.some((s) => s.data.some((v) => v !== null && v !== 0))
  return hasTraffic ? state : 'empty'
}
