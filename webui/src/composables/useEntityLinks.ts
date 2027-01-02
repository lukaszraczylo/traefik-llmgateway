import { rememberOpener } from '@/lib/panel-opener'
import type { AttentionLink } from '@/lib/attention'
import { PANEL_PAGE, parseSel } from '@/lib/panel-selection'
import type { PanelKind } from '@/lib/panel-selection'
import { useFiltersStore } from '@/stores/filters'
import { useNavStore } from '@/stores/nav'

/** Navigation helpers for rows that link to a directory page or one of its detail panels. */
export function useEntityLinks() {
  const nav = useNavStore()

  function openEntity(kind: PanelKind, id: string): void {
    rememberOpener()
    nav.goTo(PANEL_PAGE[kind])
    nav.openPanel(kind, id)
  }

  function openLink(link: AttentionLink): void {
    const sel = parseSel(link.sel)
    if (!sel) {
      nav.goTo(link.page, link.params ?? {}, { replace: false })
      return
    }
    nav.goTo(link.page)
    nav.openPanel(sel.kind, sel.id)
  }

  /** Opens Usage scoped to one entity, the only page that reads the scope filter. */
  function filterUsage(kind: 'user' | 'group' | 'provider', id: string): void {
    useFiltersStore().setFilters({ scope: `${kind}:${id}` })
    nav.goTo('usage', {}, { replace: false })
  }

  return { openEntity, openLink, filterUsage }
}
