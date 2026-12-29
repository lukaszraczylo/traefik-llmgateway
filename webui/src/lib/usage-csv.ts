// CSV text of the usage exports, through toCsv for quoting and formula neutralizing.
import { toCsv } from '@/lib/csv'
import { monthCostProjection, NOT_ENOUGH_DATA } from '@/lib/forecast'
import { formatLimits } from '@/lib/format'
import { microsToUsd } from '@/lib/usage-bars'
import type { AdminUsageEntryView } from '@/types/api'

/** The label of the second column. */
export type UsageCsvKind = 'users' | 'groups'

const USAGE_CSV_SECONDARY_LABEL: Record<UsageCsvKind, string> = {
  users: 'Group',
  groups: 'Members',
}

/** Plain decimal USD for spreadsheets: no symbol or separators, 6 decimals (1 micro-USD). */
function csvCostUsd(micros: number): string {
  return microsToUsd(micros).toFixed(6)
}

/**
 * One usage table as CSV. Numbers are raw and unformatted; a storeDown row exports "?" for every counter.
 * `now` is a parameter for tests.
 */
export function usageCsv(
  entries: AdminUsageEntryView[],
  kind: UsageCsvKind,
  secondaryValue: (entry: AdminUsageEntryView) => string,
  now: Date = new Date(),
): string {
  const headers = [
    'Name',
    USAGE_CSV_SECONDARY_LABEL[kind],
    'Limits',
    'req/min',
    'req/day',
    'rejected/day',
    'tokIn/day',
    'tokOut/day',
    'tokIn/month',
    'tokOut/month',
    'cost/day (USD)',
    'cost/month (USD)',
    'cost/month (proj., USD)',
    'last seen (unix seconds)',
  ]
  const rows = entries.map((entry) => {
    const masked = entry.storeDown
    const projected = masked ? null : monthCostProjection(entry, now).micros
    return [
      entry.id,
      secondaryValue(entry),
      formatLimits(entry.limits),
      masked ? '?' : entry.requestsPerMinute,
      masked ? '?' : entry.requestsPerDay,
      masked ? '?' : entry.rejectionsPerDay,
      masked ? '?' : entry.tokensInPerDay,
      masked ? '?' : entry.tokensOutPerDay,
      masked ? '?' : entry.tokensInPerMonth,
      masked ? '?' : entry.tokensOutPerMonth,
      masked ? '?' : csvCostUsd(entry.costPerDayMicroUsd),
      masked ? '?' : csvCostUsd(entry.costPerMonthMicroUsd),
      masked ? '?' : projected === null ? NOT_ENOUGH_DATA : csvCostUsd(projected),
      // lastSeen is never masked by storeDown: it is stored separately from the counters. 0 means never.
      entry.lastSeen ?? 0,
    ]
  })
  return toCsv(headers, rows)
}


export interface BreakdownCsvRow {
  id: string
  value: number
  share: number | null
}

/** breakdownCsv exports exactly what a Usage breakdown table shows: id, the range-selected metric (raw; cost stays micro-USD) and its share. */
export function breakdownCsv(idHeader: string, metric: string, rows: BreakdownCsvRow[]): string {
  const metricHeader = metric === 'cost' ? 'cost (micro-USD)' : metric
  return toCsv([idHeader, metricHeader, 'share'], rows.map((r) => [r.id, r.value, r.share === null ? '' : r.share]))
}
