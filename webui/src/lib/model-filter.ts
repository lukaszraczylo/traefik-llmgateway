import type { ModelCatalogRow } from '@/lib/model-table-columns'

/** Case-insensitive match on the model id or any alias; a blank query returns all rows. */
export function filterModelRows(rows: ModelCatalogRow[], query: string): ModelCatalogRow[] {
  const q = query.trim().toLowerCase()
  if (!q) return rows
  return rows.filter((r) => r.id.toLowerCase().includes(q) || r.aliases.some((a) => a.toLowerCase().includes(q)))
}
