import type { AdminTotalsResponse } from '@/types/api'

export interface UserModelRow {
  id: string
  req: number
  /** Micro-USD. */
  cost: number
}

/** userModelRows flattens one user's usermodel totals, most expensive model first. */
export function userModelRows(rows: AdminTotalsResponse['rows']): UserModelRow[] {
  return rows
    .map((r) => ({ id: r.id, req: r.values.req ?? 0, cost: r.values.cost ?? 0 }))
    .sort((a, b) => b.cost - a.cost || b.req - a.req || a.id.localeCompare(b.id))
}
