// Pure logic for the group model matrix: rows are model names, columns are groups.
import type { AdminConsumerGroup, AdminVisibleModel } from '@/types/api'

export interface GroupModelRow extends AdminVisibleModel {
  groups: Set<string>
}

export interface GroupModelSection {
  label: string
  rows: GroupModelRow[]
}

const ROUTERS = 'Smart routers'
const ALIASES = 'Aliases'

function sectionOf(model: AdminVisibleModel): string {
  if (model.kind === 'router') return ROUTERS
  if (model.kind === 'alias') return ALIASES
  return model.provider ?? ''
}

/** Smart routers first, then aliases, then providers by name; `query` filters by model name. */
export function groupModelSections(groups: Pick<AdminConsumerGroup, 'name' | 'visibleModels'>[], query = ''): GroupModelSection[] {
  const needle = query.trim().toLowerCase()
  const rows = new Map<string, GroupModelRow>()
  for (const group of groups) {
    for (const model of group.visibleModels ?? []) {
      if (needle && !model.id.toLowerCase().includes(needle)) continue
      const row = rows.get(model.id) ?? { ...model, groups: new Set<string>() }
      row.groups.add(group.name)
      rows.set(model.id, row)
    }
  }
  const sections = new Map<string, GroupModelRow[]>()
  for (const row of [...rows.values()].sort((a, b) => a.id.localeCompare(b.id))) {
    const label = sectionOf(row)
    const list = sections.get(label)
    if (list) list.push(row)
    else sections.set(label, [row])
  }
  const rank = (label: string): number => (label === ROUTERS ? 0 : label === ALIASES ? 1 : 2)
  return [...sections].map(([label, list]) => ({ label, rows: list })).sort((a, b) => rank(a.label) - rank(b.label) || a.label.localeCompare(b.label))
}
