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
  /** The newest event of the group. */
  event: AdminEventView
  count: number
  key: string
}

/** Merges all events with the same kind, subject and message into one row, placed at the newest. */
export function collapseEvents(events: readonly AdminEventView[]): EventGroup[] {
  const groups = new Map<string, EventGroup>()
  for (const e of events) {
    const key = JSON.stringify([e.kind, eventSubject(e), e.message])
    const group = groups.get(key)
    if (group) group.count++
    else groups.set(key, { event: e, count: 1, key })
  }
  return [...groups.values()]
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
