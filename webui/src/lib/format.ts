import type { AdminConsumerUser, HistoryWindow, LimitSources, LimitsConfig } from '@/types/api'

/** ZERO_TIME is Go's zero time.Time value in its default JSON (RFC 3339) encoding — the unset-timestamp sentinel every admin API "never happened yet" field marshals as, and every formatter/test below treats as absent. */
export const ZERO_TIME = '0001-01-01T00:00:00Z'

/**
 * The routable "provider/model" id. The first segment names the provider, so a model id may contain
 * slashes.
 */
export function routableModelId(providerName: string, modelId: string): string {
  return `${providerName}/${modelId}`
}

/** Micro-USD per USD. Convert only through usdToMicros and microsToUsd. */
export const MICROS_PER_USD = 1_000_000

/** Rounds like metrics.go usdToMicros. */
export function usdToMicros(usd: number): number {
  return Math.round(usd * MICROS_PER_USD)
}

/** microsToUsd converts a micro-USD integer back to a plain USD float — the exact inverse of usdToMicros, modulo usdToMicros' own rounding. */
export function microsToUsd(micros: number): number {
  return micros / MICROS_PER_USD
}

/** formatCost renders a micro-USD integer (adminUsageEntryView's convention) as "$1.2345". */
export function formatCost(micros: number): string {
  return `$${microsToUsd(micros).toFixed(4)}`
}

/** Thresholds in micro-USD: 4 decimals under $1 (per-request costs are tiny), cents under $1000, whole dollars above. */
const COST_DISPLAY_CENTS_FROM_MICROS = 1_000_000
const COST_DISPLAY_WHOLE_FROM_MICROS = 1_000_000_000

function costFractionDigits(absMicros: number): number {
  if (absMicros < COST_DISPLAY_CENTS_FROM_MICROS) return 4
  return absMicros < COST_DISPLAY_WHOLE_FROM_MICROS ? 2 : 0
}

function formatUsdAmount(micros: number, minDigits: (max: number) => number): string {
  if (!Number.isFinite(micros)) return '—'
  const abs = Math.abs(micros)
  const max = costFractionDigits(abs)
  const text = microsToUsd(abs).toLocaleString('en-US', { minimumFractionDigits: minDigits(max), maximumFractionDigits: max })
  return `${micros < 0 ? '-' : ''}$${text}`
}

/**
 * For cards, headings and tooltips: thousands separators, fewer decimals as the value grows. Tables and
 * CSV use formatCost.
 */
export function formatCostDisplay(micros: number): string {
  return formatUsdAmount(micros, (max) => max)
}

/** formatCostAxis is formatCostDisplay without trailing zeros ("$0", "$0.5", "$1,600"), for chart ticks. */
export function formatCostAxis(micros: number): string {
  return formatUsdAmount(micros, () => 0)
}

/** "Oct 15" style, no time: for projected dates, which have no time-of-day precision. */
export function formatShortDate(d: Date): string {
  return d.toLocaleDateString(undefined, { month: 'short', day: 'numeric' })
}

/** formatExactInt renders a raw integer count with thousands separators ("1,234,567") — the precise value to pair with a compact rendering. */
export function formatExactInt(n: number): string {
  return n.toLocaleString('en-US')
}

/**
 * Exact below 10,000, else three significant figures with k/M/B. Floors, so it never shows a boundary
 * that the value has not reached. Display only: sort on the raw number.
 */
export function formatCompactCount(n: number): string {
  const abs = Math.abs(n)
  if (abs < 10_000) return formatExactInt(n)

  const sign = n < 0 ? '-' : ''
  const [divisor, suffix] = abs < 1_000_000 ? [1_000, 'k'] : abs < 1_000_000_000 ? [1_000_000, 'M'] : [1_000_000_000, 'B']

  // Picks the decimal places only; the value that is floored is computed below.
  const roughScaled = abs / divisor
  const intDigits = Math.floor(roughScaled) >= 100 ? 3 : Math.floor(roughScaled) >= 10 ? 2 : 1
  const decimals = 3 - intDigits
  const factor = 10 ** decimals

  // Multiply the integer before dividing: 8.7e6 / 1e6 * 100 floors to 869, not 870.
  const floored = Math.floor((abs * factor) / divisor) / factor

  let text = floored.toFixed(decimals)
  if (decimals > 0) {
    text = text.replace(/0+$/, '').replace(/\.$/, '')
  }
  return `${sign}${text}${suffix}`
}

function isPowerOfTwo(n: number): boolean {
  return n > 0 && (n & (n - 1)) === 0
}

/**
 * "128k" style label. A power of two uses base 1024 (262144 is "256k"); anything else uses base 1000
 * (128000 is "128k", although it divides by 1024). Below 1000 the digits are exact.
 */
export function formatContextWindow(tokens: number): string {
  if (tokens < 1024) return `${tokens}`

  if (isPowerOfTwo(tokens)) {
    if (tokens < 1024 * 1024) return `${Math.round(tokens / 1024)}k`
    return `${Math.round(tokens / (1024 * 1024))}M`
  }

  // 999_500+ would round to "1000k"; the M branch renders it as "1M".
  if (tokens < 999_500) return `${roundScaled(tokens / 1_000)}k`
  return `${roundScaled(tokens / 1_000_000)}M`
}

/** roundScaled keeps one decimal below 10 ("1.5") so 1500 does not read as 2k, and rounds to whole units from 10 up. */
function roundScaled(value: number): string {
  return value < 10 ? String(Math.round(value * 10) / 10) : String(Math.round(value))
}

/** formatUsdPerMTok renders a USD-per-million-tokens float as "$0.19" (2 decimals) — the shared building block for both the visible cost chip and the hover detail. */
function formatUsdPerMTok(usd: number): string {
  return `$${usd.toFixed(2)}`
}

/**
 * "in $0.19 / out $0.51 per MTok", or "free" when both are a known 0. Omit the phrase when the cost is
 * unknown.
 */
export function formatModelCostHover(inputUsd: number, outputUsd: number): string {
  if (inputUsd === 0 && outputUsd === 0) return 'free'
  return `in ${formatUsdPerMTok(inputUsd)} / out ${formatUsdPerMTok(outputUsd)} per MTok`
}

/** formatPercentAxis labels a 0-1 rate axis tick with up to one decimal, so half-percent ticks stay distinct ("0.5%" not "1%"). */
export function formatPercentAxis(rate: number): string {
  return `${Math.round(rate * 1000) / 10}%`
}

/** formatPercentValue renders a 0-100 percentage with up to two decimals ("12.5%"). */
export function formatPercentValue(n: number): string {
  return `${Number(n.toFixed(2))}%`
}

/** formatModelPriceShort is the table-cell form of formatModelCostHover: "$1.00 / $2.00" (input / output per MTok). */
export function formatModelPriceShort(inputUsd: number, outputUsd: number): string {
  if (inputUsd === 0 && outputUsd === 0) return 'free'
  return `${formatUsdPerMTok(inputUsd)} / ${formatUsdPerMTok(outputUsd)}`
}

/** Average latency: whole ms below 1000, else seconds with one decimal. */
export function formatLatencyMs(ms: number): string {
  if (!Number.isFinite(ms)) return '—'
  const rounded = Math.round(ms)
  if (rounded < 1000) return `${rounded}ms`
  return `${(ms / 1000).toFixed(1)}s`
}

/** Whole seconds since `iso`; null for ZERO_TIME or an unparseable value. */
function elapsedSecondsSince(iso: string | undefined, now: number): number | null {
  if (!iso || iso === ZERO_TIME) return null
  const then = new Date(iso).getTime()
  if (Number.isNaN(then)) return null
  return Math.max(0, Math.round((now - then) / 1000))
}

/** formatAgo renders an ISO timestamp as "(Ns ago)", or "" for the unset zero-time sentinel. */
export function formatAgo(iso: string | undefined): string {
  const secs = elapsedSecondsSince(iso, Date.now())
  return secs === null ? '' : ` (${secs}s ago)`
}

/** "Ns ago" without parentheses; "" for ZERO_TIME or an unparseable value. */
export function formatElapsedAgo(iso: string | undefined, now = Date.now()): string {
  const secs = elapsedSecondsSince(iso, now)
  return secs === null ? '' : `${secs}s ago`
}

/** "in Ns" for a future time, else "" (also for ZERO_TIME). */
export function formatUntil(iso: string | undefined): string {
  if (!iso || iso === ZERO_TIME) return ''
  const then = new Date(iso).getTime()
  if (Number.isNaN(then)) return ''
  const secs = Math.round((then - Date.now()) / 1000)
  if (secs <= 0) return ''
  return `in ${secs}s`
}

/** formatTimestamp renders an ISO timestamp for display, or "never" for the unset zero-time sentinel. */
export function formatTimestamp(iso: string | undefined): string {
  if (!iso || iso === ZERO_TIME) return 'never'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  return d.toLocaleString()
}

/** 'off' when discovery is disabled, whatever lastRefresh says; 'pending' before the first refresh. */
function refreshState(discoveryEnabled: boolean, lastRefresh: string | undefined): 'off' | 'pending' | 'refreshed' {
  if (!discoveryEnabled) return 'off'
  return formatAgo(lastRefresh) ? 'refreshed' : 'pending'
}

export function refreshLabel(discoveryEnabled: boolean, lastRefresh: string | undefined): string {
  switch (refreshState(discoveryEnabled, lastRefresh)) {
    case 'off':
      return 'discovery off'
    case 'pending':
      return 'pending'
    case 'refreshed':
      return `refreshed${formatAgo(lastRefresh)}`
  }
}

export function refreshDetailLabel(discoveryEnabled: boolean, lastRefresh: string | undefined): string {
  switch (refreshState(discoveryEnabled, lastRefresh)) {
    case 'off':
      return 'discovery off'
    case 'pending':
      return 'pending'
    case 'refreshed':
      return formatTimestamp(lastRefresh)
  }
}

/** formatLimits renders a LimitsConfig as a short comma-joined summary, or "none" when unset. */
export function formatLimits(limits: LimitsConfig | undefined, sources?: LimitSources): string {
  if (!limits) return 'none'
  const parts: string[] = []
  const add = (key: keyof LimitsConfig, text: string) => {
    if (!limits[key]) return
    const source = sources?.[key]
    parts.push(source ? `${text} (${source})` : text)
  }
  add('requestsPerMinute', `req/min ${limits.requestsPerMinute}`)
  add('requestsPerDay', `req/day ${limits.requestsPerDay}`)
  add('tokensPerMinute', `tok/min ${limits.tokensPerMinute}`)
  add('tokensPerDay', `tok/day ${limits.tokensPerDay}`)
  add('tokensPerMonth', `tok/month ${limits.tokensPerMonth}`)
  add('costPerDayUSD', `cost/day $${limits.costPerDayUSD}`)
  add('costPerMonthUSD', `cost/month $${limits.costPerMonthUSD}`)
  if (limits.pacing) add('pacing', `pace from ${limits.pacing.startPct}% up to ${limits.pacing.maxDelay}`)
  return parts.length ? parts.join(', ') : 'none'
}

/** Bucket key format per window (limits.go windowKey). */
export function formatBucketLabel(bucket: string, window: HistoryWindow): string {
  switch (window) {
    case 'hour': {
      // Buckets are UTC: only the hour case needs the suffix, so it is not read as local time.
      const hour = bucket.slice(8, 10)
      return `${hour}:00 UTC`
    }
    case 'day': {
      const year = Number(bucket.slice(0, 4))
      const month = Number(bucket.slice(4, 6))
      const day = Number(bucket.slice(6, 8))
      return new Date(year, month - 1, day).toLocaleDateString(undefined, {
        month: 'short',
        day: 'numeric',
      })
    }
    case 'month': {
      const year = Number(bucket.slice(0, 4))
      const month = Number(bucket.slice(4, 6))
      return new Date(year, month - 1, 1).toLocaleDateString(undefined, {
        month: 'short',
        year: 'numeric',
      })
    }
  }
}

/** The users-panel badge text for a consumer's `source`: OIDC virtual users read "OIDC". */
export function userSourceLabel(source: AdminConsumerUser['source']): string {
  return source === 'oidc' ? 'OIDC' : source
}
