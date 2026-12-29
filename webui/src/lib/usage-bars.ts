// Pure used/limit ratio math for budget bars.
import type { AdminUsageEntryView } from '@/types/api'

/** Ratio from which a bar is amber. */
export const BAR_AMBER_THRESHOLD = 0.8

/** Ratio from which a bar is red; usage can exceed 1.0. */
export const BAR_RED_THRESHOLD = 1.0

export type RatioTier = 'normal' | 'amber' | 'red'

/** A non-finite ratio reads as 'normal'. */
export function ratioTier(ratio: number): RatioTier {
  if (!Number.isFinite(ratio) || ratio < BAR_AMBER_THRESHOLD) return 'normal'
  if (ratio < BAR_RED_THRESHOLD) return 'amber'
  return 'red'
}

/** One configured limit's reading; `used` and `limit` share one unit (requests, tokens or micro-USD). */
export interface BudgetRatio {
  id: string
  used: number
  limit: number
  ratio: number
}

export { usdToMicros, microsToUsd } from '@/lib/format'
import { formatCost, formatExactInt, usdToMicros } from '@/lib/format'

/** Accessible names. tokDay and tokMonth say "(in+out)" because the ratio sums both. */
export const BUDGET_RATIO_LABEL: Record<string, string> = {
  reqMin: 'req/min',
  reqDay: 'req/day',
  tokDay: 'tokens (in+out)/day',
  tokMonth: 'tokens (in+out)/month',
  costDay: 'cost/day',
  costMonth: 'cost/month',
}

function ratioOf(id: string, used: number, limit: number): BudgetRatio {
  return { id, used, limit, ratio: used / limit }
}

/**
 * One ratio per configured limit except tokensPerMinute (0 or omitted is unlimited). Token limits apply to
 * in + out. A storeDown entry yields none: its counters are unknown.
 */
export function budgetRatios(entry: AdminUsageEntryView): BudgetRatio[] {
  const limits = entry.limits
  if (!limits || entry.storeDown) return []
  const out: BudgetRatio[] = []
  if (limits.requestsPerMinute) out.push(ratioOf('reqMin', entry.requestsPerMinute, limits.requestsPerMinute))
  if (limits.requestsPerDay) out.push(ratioOf('reqDay', entry.requestsPerDay, limits.requestsPerDay))
  if (limits.tokensPerDay) {
    out.push(ratioOf('tokDay', entry.tokensInPerDay + entry.tokensOutPerDay, limits.tokensPerDay))
  }
  if (limits.tokensPerMonth) {
    out.push(ratioOf('tokMonth', entry.tokensInPerMonth + entry.tokensOutPerMonth, limits.tokensPerMonth))
  }
  // Round first, then test, as Go does: a limit that rounds to 0 micro-USD is unlimited, not a division by 0.
  if (limits.costPerDayUSD) {
    const limitMicros = usdToMicros(limits.costPerDayUSD)
    if (limitMicros > 0) out.push(ratioOf('costDay', entry.costPerDayMicroUsd, limitMicros))
  }
  if (limits.costPerMonthUSD) {
    const limitMicros = usdToMicros(limits.costPerMonthUSD)
    if (limitMicros > 0) out.push(ratioOf('costMonth', entry.costPerMonthMicroUsd, limitMicros))
  }
  return out
}


/** "used / limit" text: dollars for cost ratios, grouped integers otherwise. */
export function budgetValueText(ratio: BudgetRatio): string {
  if (ratio.id.startsWith('cost')) return `${formatCost(ratio.used)} / ${formatCost(ratio.limit)}`
  return `${formatExactInt(ratio.used)} / ${formatExactInt(ratio.limit)}`
}
