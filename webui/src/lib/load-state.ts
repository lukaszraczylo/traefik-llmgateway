/** The four states of a data view. */
export type LoadState = 'skeleton' | 'error' | 'empty' | 'ready'

export interface LoadStateInput {
  /** A fetch for the current selection is in flight or has not completed yet. */
  loading: boolean
  /** Data for the current selection is displayable; false again after a selection change clears it. */
  hasData: boolean
  /** '' when there is no error. */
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
