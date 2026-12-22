import { kindLabel } from '@/lib/events-filter'
import { formatTimestamp } from '@/lib/format'
import type { AdminEventView } from '@/types/api'

const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec']
const pad = (n: number): string => String(n).padStart(2, '0')

/** Clock time for today's events; date and time for any other day. Empty for an unparseable time. */
export function formatEventTime(iso: string, now: Date = new Date()): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  const clock = `${pad(d.getHours())}:${pad(d.getMinutes())}`
  const today = d.getFullYear() === now.getFullYear() && d.getMonth() === now.getMonth() && d.getDate() === now.getDate()
  return today ? clock : `${MONTHS[d.getMonth()]} ${d.getDate()} ${clock}`
}

/** The entity an event is about, falling back to its route and then its message. */
export function eventSubject(e: AdminEventView): string {
  return e.user || e.group || e.provider || e.model || e.route || e.message
}

export interface EventGroup {
  /** The newest event of the run. */
  event: AdminEventView
  count: number
  key: string
}

/** Merges runs of consecutive events with the same kind, subject and message into one row. */
export function collapseEvents(events: readonly AdminEventView[]): EventGroup[] {
  const out: EventGroup[] = []
  const oldest: AdminEventView[] = []
  for (const e of events) {
    const last = out[out.length - 1]
    if (last && last.event.kind === e.kind && eventSubject(last.event) === eventSubject(e) && last.event.message === e.message) {
      last.count++
      oldest[out.length - 1] = e
      continue
    }
    oldest[out.length] = e
    out.push({ event: e, count: 1, key: '' })
  }
  // The oldest event of a run names it, so the row keeps its key when the event repeats.
  const seen = new Map<string, number>()
  for (let i = out.length - 1; i >= 0; i--) {
    const e = oldest[i]
    const base = `${e.time}|${e.replica}|${e.kind}|${eventSubject(e)}|${e.message}`
    const n = seen.get(base) ?? 0
    seen.set(base, n + 1)
    out[i].key = `${base}|${n}`
  }
  return out
}

/** eventDetails lists what an opened event row shows; a field the event lacks reads as a dash. */
export function eventDetails(e: AdminEventView): Array<{ label: string; value: string; copyable?: boolean }> {
  const fields: Array<[string, string | undefined]> = [
    ['Time', formatTimestamp(e.time)],
    ['Kind', kindLabel(e.kind)],
    ['User', e.user],
    ['Group', e.group],
    ['Provider', e.provider],
    ['Model', e.model],
    ['Message', e.message],
  ]
  const rows: ReturnType<typeof eventDetails> = fields.map(([label, value]) => ({ label, value: value || '—' }))
  if (e.requestId) rows.push({ label: 'Request ID', value: e.requestId, copyable: true })
  return rows
}
