// Pure logic for the access matrix: rows are groups, columns are providers, MCP servers and agents.
import type { AdminConsumerGroup, AdminTargetView } from '@/types/api'

/**
 * One matrix cell. `zero` marks an allowed provider where the group's model grant matches none of its
 * models.
 */
export interface AccessCell {
  allowed: boolean
  detail?: string
  zero?: boolean
}

/**
 * allowedProviders is already glob-matched by the server. A provider missing from modelAccess gets no
 * "n/m" detail; `zero` needs total > 0.
 */
export function providerAccessCell(group: AdminConsumerGroup, providerName: string): AccessCell {
  if (!group.allowedProviders.includes(providerName)) return { allowed: false }
  const access = group.modelAccess[providerName]
  if (!access) return { allowed: true }
  // `zero` is omitted, never false.
  const zero = access.allowed === 0 && access.total > 0 ? true : undefined
  return { allowed: true, detail: `${access.allowed}/${access.total} models`, zero }
}

/** A target's `access`: null or undefined means every group, [] means none, else the named groups. */
export function targetAccessCell(group: AdminConsumerGroup, target: Pick<AdminTargetView, 'name' | 'access'>): AccessCell {
  if (target.access === undefined || target.access === null) return { allowed: true }
  return { allowed: target.access.includes(group.name) }
}

/** The column group that the matrix shows. */
export type MatrixKind = 'models' | 'mcp' | 'agents'

/** Array order is the tab order. */
export const MATRIX_KINDS: MatrixKind[] = ['models', 'mcp', 'agents']

/** MATRIX_KIND_LABEL is each kind's tab/column-group label. */
export const MATRIX_KIND_LABEL: Record<MatrixKind, string> = {
  models: 'Models',
  mcp: 'MCP servers',
  agents: 'Agents',
}

/** Unknown or absent values fall back to 'models'. */
export function parseMatrixKind(raw: string | undefined): MatrixKind {
  return (MATRIX_KINDS as readonly string[]).includes(raw ?? '') ? (raw as MatrixKind) : 'models'
}

/** Cells are keyed by column name. */
export interface AccessMatrixRow {
  group: string
  providers: Record<string, AccessCell>
  mcpServers: Record<string, AccessCell>
  agents: Record<string, AccessCell>
}

/** A pure join of groups with the column names that the caller passes. */
export function buildAccessMatrix(
  groups: AdminConsumerGroup[],
  providerNames: string[],
  mcpServers: AdminTargetView[],
  agents: AdminTargetView[],
): AccessMatrixRow[] {
  return groups.map((group) => ({
    group: group.name,
    providers: Object.fromEntries(providerNames.map((name) => [name, providerAccessCell(group, name)])),
    mcpServers: Object.fromEntries(mcpServers.map((target) => [target.name, targetAccessCell(group, target)])),
    agents: Object.fromEntries(agents.map((target) => [target.name, targetAccessCell(group, target)])),
  }))
}

/** What to render instead of a table for the selected kind. */
export type MatrixColumnsState = 'loading' | 'error' | 'empty' | 'ready'

/**
 * `sourceLoaded` must say whether the raw dashboard field is non-null. An empty column list cannot tell
 * "not loaded" or "failed" from "none configured".
 */
export function matrixColumnsState(sourceLoaded: boolean, columnCount: number, dashboardError: string): MatrixColumnsState {
  if (!sourceLoaded) return dashboardError ? 'error' : 'loading'
  return columnCount === 0 ? 'empty' : 'ready'
}
