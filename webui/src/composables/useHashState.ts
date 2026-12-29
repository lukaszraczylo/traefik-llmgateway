import { computed, onMounted, onUnmounted, watch } from 'vue'

import { buildHash, parseGlobalParams, parseHashState, parsePageParams } from '@/lib/hash-state'
import { DEFAULT_CMP, DEFAULT_RANGE } from '@/lib/range'
import { DEFAULT_SCOPE, useFiltersStore } from '@/stores/filters'
import { useNavStore } from '@/stores/nav'

/**
 * Keeps the URL hash in sync with stores/filters.ts and stores/nav.ts, both ways. It writes with
 * replaceState, or pushState when nav.pushPending is set so that Back closes the panel. Never assign
 * location.hash: that also scrolls to a matching element id. Every window access is guarded for vitest's
 * node environment.
 */
export function useHashState(): void {
  const filters = useFiltersStore()
  const nav = useNavStore()

  function applyFromHash(hash: string): void {
    const { page, query } = parseHashState(hash)
    const globals = parseGlobalParams(query)
    filters.setFilters({
      range: globals.range ?? DEFAULT_RANGE,
      cmp: globals.cmp ?? DEFAULT_CMP,
      scope: globals.scope ?? DEFAULT_SCOPE,
    })
    nav.goTo(page, parsePageParams(query))
  }

  const hasWindow = typeof window !== 'undefined'
  if (hasWindow) applyFromHash(window.location.hash)

  const currentHash = computed<string>(() => {
    const params: Record<string, string> = {}
    if (filters.range !== DEFAULT_RANGE) params.range = filters.range
    if (filters.cmp !== DEFAULT_CMP) params.cmp = filters.cmp
    if (filters.scope !== DEFAULT_SCOPE) params.scope = filters.scope
    // range, cmp and scope come first in the query. A page param with one of these names would overwrite it.
    Object.assign(params, nav.params)
    return buildHash(nav.page, params)
  })

  // `immediate` rewrites a legacy or unknown hash to the canonical form on load.
  watch(
    currentHash,
    (hash) => {
      const push = nav.pushPending
      nav.pushPending = false
      if (!hasWindow) return
      if (window.location.hash === hash) return
      if (push) window.history.pushState(null, '', hash)
      else window.history.replaceState(null, '', hash)
    },
    { immediate: true },
  )

  function onHashChange(): void {
    applyFromHash(window.location.hash)
  }

  if (hasWindow) {
    onMounted(() => window.addEventListener('hashchange', onHashChange))
    onUnmounted(() => window.removeEventListener('hashchange', onHashChange))
  }
}
