// Relative-time label for lastSeen (unix seconds); `now` is a parameter so tests are deterministic.

const SECONDS_PER_MINUTE = 60
const SECONDS_PER_HOUR = 3600
const SECONDS_PER_DAY = 86400
/** Day count up to two months, so six weeks does not round to "1mo ago". */
const MONTH_THRESHOLD_DAYS = 60
const DAYS_PER_MONTH_APPROX = 30

/**
 * 0 or undefined is "never" (also when admin.stats.lastSeen is off); a future time (clock skew) is "just
 * now".
 */
export function formatLastSeen(seconds: number | undefined, now: Date = new Date()): string {
  if (!seconds) return 'never'
  const nowSeconds = Math.floor(now.getTime() / 1000)
  const delta = Math.max(0, nowSeconds - seconds)
  if (delta < SECONDS_PER_MINUTE) return 'just now'
  if (delta < SECONDS_PER_HOUR) return `${Math.floor(delta / SECONDS_PER_MINUTE)}m ago`
  if (delta < SECONDS_PER_DAY) return `${Math.floor(delta / SECONDS_PER_HOUR)}h ago`
  const days = Math.floor(delta / SECONDS_PER_DAY)
  if (days < MONTH_THRESHOLD_DAYS) return `${days}d ago`
  return `${Math.floor(days / DAYS_PER_MONTH_APPROX)}mo ago`
}
