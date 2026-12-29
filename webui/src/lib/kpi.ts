// Pure math for the overview tiles. Reuses the budget thresholds of usage-bars.ts and the success-rate
// thresholds of provider-rate.ts, so tiles and bars agree on colors.
import { providerRateStatus, providerSuccessRate } from '@/lib/provider-rate'
import { ratioTier, usdToMicros } from '@/lib/usage-bars'
import type { AdminGroupView, AdminProviderView } from '@/types/api'

export type KpiTier = 'ok' | 'warn' | 'critical'

/** Fleet budget: the sum of the groups' costPerMonthUSD in micro-USD. 0 means no budget set. */
export function sumGroupBudgetMicros(groups: AdminGroupView[]): number {
  let total = 0
  for (const group of groups) {
    const limitUsd = group.limits?.costPerMonthUSD
    if (limitUsd && limitUsd > 0) total += usdToMicros(limitUsd)
  }
  return total
}

/** Null when no budget is set. */
export function budgetRatio(spentMicros: number, budgetMicros: number): number | null {
  if (budgetMicros <= 0) return null
  return spentMicros / budgetMicros
}

/** A null ratio reads as 'ok'. */
export function budgetTier(ratio: number | null): KpiTier {
  if (ratio === null) return 'ok'
  switch (ratioTier(ratio)) {
    case 'normal':
      return 'ok'
    case 'amber':
      return 'warn'
    case 'red':
      return 'critical'
  }
}

/** Providers whose discovery breaker is not closed, as seen by the replica that answered. */
export function openBreakerCount(providers: AdminProviderView[]): number {
  return providers.filter((p) => p.healthState !== 'closed').length
}

export interface FleetErrorRate {
  /** failures/attempts as a 0-1 fraction, or null when there were no attempts in the last minute (never a fabricated 0%). */
  rate: number | null
  attempts: number
  failures: number
}

/** Sums the per-replica minute counters of every provider. */
export function fleetErrorRate(providers: AdminProviderView[]): FleetErrorRate {
  let attempts = 0
  let failures = 0
  for (const p of providers) {
    attempts += p.attemptsMinute
    failures += p.failuresMinute
  }
  const success = providerSuccessRate(attempts, failures)
  return { rate: success === null ? null : 1 - success, attempts, failures }
}

/** The provider-rate.ts success thresholds, inverted. */
export function errorRateTier(rate: number | null): KpiTier {
  if (rate === null) return 'ok'
  switch (providerRateStatus(1 - rate)) {
    case 'no-traffic':
    case 'healthy':
      return 'ok'
    case 'degraded':
      return 'warn'
    case 'severe':
      return 'critical'
  }
}
