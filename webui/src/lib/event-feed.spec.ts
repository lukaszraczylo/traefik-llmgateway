import { describe, expect, it } from 'vitest'

import { collapseEvents, eventDetails, eventSubject, formatEventTime } from './event-feed'
import type { AdminEventView } from '@/types/api'

function event(overrides: Partial<AdminEventView> = {}): AdminEventView {
  return { time: '2026-11-25T12:00:00Z', replica: 'pod-a', route: 'chat/completions', kind: 'upstream', message: 'status 503', provider: 'amd', ...overrides }
}
const local = (y: number, mo: number, d: number, h: number, mi: number) => new Date(y, mo - 1, d, h, mi).toISOString()

describe('formatEventTime', () => {
  const now = new Date(2026, 10, 25, 15, 0)
  it('shows only the clock for an event from today', () => {
    expect(formatEventTime(local(2026, 11, 25, 9, 5), now)).toBe('09:05')
  })
  it('adds the date for an earlier day', () => {
    expect(formatEventTime(local(2026, 11, 24, 23, 59), now)).toBe('Nov 24 23:59')
  })
  it('adds the date across a year boundary', () => {
    expect(formatEventTime(local(2025, 11, 25, 8, 0), now)).toBe('Nov 25 08:00')
  })
  it('is empty for an unparseable time', () => {
    expect(formatEventTime('garbage', now)).toBe('')
  })
})

describe('eventSubject', () => {
  it('prefers user, then group, provider, model, route, message', () => {
    expect(eventSubject(event({ user: 'u', group: 'g' }))).toBe('u')
    expect(eventSubject(event({ provider: undefined, model: 'm' }))).toBe('m')
    expect(eventSubject(event({ provider: undefined, route: '' }))).toBe('status 503')
  })
})

describe('collapseEvents', () => {
  it('merges identical events into one row with a count, at the newest', () => {
    const rows = collapseEvents([event({ time: 'a' }), event({ time: 'b' }), event({ time: 'c' })])
    expect(rows).toHaveLength(1)
    expect(rows[0].count).toBe(3)
    expect(rows[0].event.time).toBe('a')
  })
  it('merges identical events that a different event separates', () => {
    expect(collapseEvents([event(), event({ message: 'other' }), event()]).map((r) => r.count)).toEqual([2, 1])
  })
  it('treats a different kind or subject as different', () => {
    expect(collapseEvents([event(), event({ kind: 'timeout' }), event({ kind: 'timeout', provider: 'x' })])).toHaveLength(3)
  })
  it('keeps distinct keys for rows', () => {
    const keys = collapseEvents([event({ message: 'a' }), event({ message: 'b' })]).map((r) => r.key)
    expect(new Set(keys).size).toBe(2)
  })
  it('is empty for no events', () => {
    expect(collapseEvents([])).toEqual([])
  })
})

describe('eventDetails', () => {
  const base = { time: '2026-01-02T03:04:05Z', replica: 'r1', route: 'chat/completions', kind: 'upstream', message: 'a long message' }

  it('lists time, kind, user, group, provider, model and the full message', () => {
    const rows = eventDetails({ ...base, user: 'alice', group: 'eng', provider: 'openai', model: 'openai/gpt-5' })
    expect(rows.map((r) => r.label)).toEqual(['Time', 'Kind', 'User', 'Group', 'Provider', 'Model', 'Message'])
    expect(rows.at(-1)?.value).toBe('a long message')
    expect(rows[0].value).not.toBe('')
  })

  it('keeps a field the event does not have, with a dash', () => {
    expect(eventDetails(base).find((r) => r.label === 'User')?.value).toBe('—')
  })

  it('adds the request id, as copyable text, to an event that has one', () => {
    const rows = eventDetails({ ...base, requestId: 'req-7f3a' })
    expect(rows.find((r) => r.label === 'Request ID')).toEqual({ label: 'Request ID', value: 'req-7f3a', copyable: true })
  })

  it('has no request id row for an event without one', () => {
    expect(eventDetails(base).map((r) => r.label)).not.toContain('Request ID')
  })
})

describe('collapseEvents row key', () => {
  it('stays when the same event repeats', () => {
    const before = collapseEvents([event({ time: 'b' })])
    const after = collapseEvents([event({ time: 'c' }), event({ time: 'b' })])
    expect(after[0].key).toBe(before[0].key)
  })
})
