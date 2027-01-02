import { kindLabel } from '@/lib/events-filter'
import { formatTimestamp } from '@/lib/format'
import type { AdminEventView } from '@/types/api'

const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec']
const pad = (n: number): string => String(n).padStart(2, '0')

/** Local clock time, HH:mm. Empty for an unparseable time. */
export function formatEventTime(iso: string): string {
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? '' : `${pad(d.getHours())}:${pad(d.getMinutes())}`
}

/** Day heading: `Today`, else month and day, plus the year when it is not the current one. */
export function formatEventDay(iso: string, now: Date = new Date()): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return 'Unknown day'
  if (d.toDateString() === now.toDateString()) return 'Today'
  const day = `${MONTHS[d.getMonth()]} ${d.getDate()}`
  return d.getFullYear() === now.getFullYear() ? day : `${day}, ${d.getFullYear()}`
}

/** The one-line detail of a row; an unpriced message only repeats the model, so its consequence is enough. */
export function eventDetail(e: AdminEventView): string {
  return e.kind === 'unpriced' ? 'cost recorded as 0' : e.message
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

/** Splits newest-first rows into runs of one day. */
export function groupByDay<T extends { event: AdminEventView }>(rows: readonly T[], now: Date = new Date()): Array<{ day: string; rows: T[] }> {
  const days: Array<{ day: string; rows: T[] }> = []
  for (const row of rows) {
    const day = formatEventDay(row.event.time, now)
    const last = days.at(-1)
    if (last?.day === day) last.rows.push(row)
    else days.push({ day, rows: [row] })
  }
  return days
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
