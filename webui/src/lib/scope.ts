// Parsing of "kind:id" scope strings (group, user, model, provider) and the budget of a scope.
import { sumGroupBudgetMicros } from '@/lib/kpi'
import { microsToUsd } from '@/lib/usage-bars'
import type { AdminGroupView, AdminUsageEntryView, AdminUsageResponse, LimitsConfig } from '@/types/api'

export type ScopeKind = 'group' | 'user' | 'model' | 'provider'

export interface ParsedScope {
  kind: ScopeKind
  id: string
}

/** Null without a known prefix: the caller's root value ('all', 'total' or '') is its own to interpret. */
export function parseScope(scope: string): ParsedScope | null {
  for (const kind of ['group', 'user', 'model', 'provider'] as const) {
    const prefix = `${kind}:`
    if (scope.startsWith(prefix)) return { kind, id: scope.slice(prefix.length) }
  }
  return null
}

/** The id without its prefix; unprefixed input is returned unchanged. */
export function scopeId(scope: string): string {
  return parseScope(scope)?.id ?? scope
}

export function makeScope(kind: ScopeKind, id: string): string {
  return `${kind}:${id}`
}

export type DrilldownLevel = { kind: 'group' } | { kind: 'user'; group: string } | { kind: 'usermodel'; user: string }

/** '' is all groups, `group:x` that group's users, anything else that user's models. */
export function drilldownLevel(drill: string): DrilldownLevel {
  if (drill === '') return { kind: 'group' }
  const parsed = parseScope(drill)
  if (parsed?.kind === 'group') return { kind: 'user', group: parsed.id }
  return { kind: 'usermodel', user: parsed?.kind === 'user' ? parsed.id : drill }
}

/**
 * The monthly cost limit of a scope from the polled data: the sum of group budgets for an unprefixed
 * scope, the group's or user's own limits, undefined for a provider, an unknown name or no budget.
 */
export function scopeBudgetLimits(scope: string, groups: AdminGroupView[], users: AdminUsageEntryView[]): LimitsConfig | undefined {
  const parsed = parseScope(scope)
  if (!parsed) {
    const totalMicros = sumGroupBudgetMicros(groups)
    return totalMicros > 0 ? { costPerMonthUSD: microsToUsd(totalMicros) } : undefined
  }
  if (parsed.kind === 'group') return groups.find((g) => g.name === parsed.id)?.limits
  if (parsed.kind === 'user') return users.find((u) => u.id === parsed.id)?.limits
  return undefined
}

/** scopeMtdMicros reads the month-to-date cost (micro-USD) of the scope's own entry in the polled usage snapshot; 0 when it has none (provider scope, unknown id, no snapshot yet). */
export function scopeMtdMicros(scope: string, usage: AdminUsageResponse | null): number {
  if (!usage) return 0
  const parsed = parseScope(scope)
  if (!parsed) return usage.total.costPerMonthMicroUsd
  if (parsed.kind === 'group') return usage.groups.find((g) => g.id === parsed.id)?.costPerMonthMicroUsd ?? 0
  if (parsed.kind === 'user') return usage.users.find((u) => u.id === parsed.id)?.costPerMonthMicroUsd ?? 0
  return 0
}
