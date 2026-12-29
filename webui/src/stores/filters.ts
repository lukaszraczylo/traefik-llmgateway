import { defineStore } from 'pinia'

import { comparison, DEFAULT_CMP, DEFAULT_RANGE, RANGE_PRESETS } from '@/lib/range'
import type { CmpMode, ComparisonResult, RangeKey } from '@/lib/range'
import type { HistoryWindow } from '@/types/api'

/** No scope narrowing. */
export const DEFAULT_SCOPE = 'all'

/** The three global filters (range, comparison, scope), apart from nav.params which are per page. */
export const useFiltersStore = defineStore('filters', {
  state: () => ({
    range: DEFAULT_RANGE as RangeKey,
    cmp: DEFAULT_CMP as CmpMode,
    scope: DEFAULT_SCOPE,
  }),
  getters: {
    /** window is the current range's bucket resolution (lib/range.ts's RANGE_PRESETS) — every page-store fetch reads this instead of re-deriving it from `range` itself. */
    window: (state): HistoryWindow => RANGE_PRESETS[state.range].window,
    /** span is the current range's bucket count. */
    span: (state): number => RANGE_PRESETS[state.range].span,
    /**
     * `requested` is true only when cmp is 'prev' and the range supports it, so a stale cmp never sends
     * an invalid request.
     */
    cmpSpec: (state): ComparisonResult & { requested: boolean } => {
      const result = comparison(state.range)
      return { ...result, requested: state.cmp === 'prev' && result.available }
    },
  },
  actions: {
    /** Flips comparison. Turning it OFF is always allowed; turning it ON needs a range that supports one. */
    toggleCmp(): void {
      if (this.cmp === 'prev') this.cmp = 'none'
      else if (this.cmpSpec.available) this.cmp = 'prev'
    },
    /** Applies a partial update in one write. */
    setFilters(next: { range?: RangeKey; cmp?: CmpMode; scope?: string }): void {
      if (next.range !== undefined) this.range = next.range
      if (next.cmp !== undefined) this.cmp = next.cmp
      if (next.scope !== undefined) this.scope = next.scope
    },
  },
})
