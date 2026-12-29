import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { useNow } from './useNow'
import { monthProgress, projectMonthEnd } from '@/lib/forecast'

describe('useNow', () => {
  beforeEach(() => {
    vi.useFakeTimers()
  })
  afterEach(() => {
    vi.useRealTimers()
  })

  it('ticks the shared now ref immediately on start', () => {
    vi.setSystemTime(new Date('2026-04-16T00:00:00.000Z'))
    const { now, start, stop } = useNow()

    start()

    expect(now.value.toISOString()).toBe('2026-04-16T00:00:00.000Z')
    stop()
  })

  it('advances now on each subsequent tick, at the configured interval', () => {
    vi.setSystemTime(new Date('2026-04-16T00:00:00.000Z'))
    const { now, start, stop } = useNow(60_000)

    start()
    // advanceTimersByTime moves the fake clock and fires due ticks; an extra setSystemTime would add a second jump.
    vi.advanceTimersByTime(60_000)

    expect(now.value.toISOString()).toBe('2026-04-16T00:01:00.000Z')
    stop()
  })

  it('stop() clears the timer — now no longer advances', () => {
    vi.setSystemTime(new Date('2026-04-16T00:00:00.000Z'))
    const { now, start, stop } = useNow(60_000)

    start()
    stop()
    vi.setSystemTime(new Date('2026-04-16T00:05:00.000Z'))
    vi.advanceTimersByTime(300_000)

    expect(now.value.toISOString()).toBe('2026-04-16T00:00:00.000Z')
  })

  it('start() is idempotent — a second call does not double-schedule', () => {
    vi.setSystemTime(new Date('2026-04-16T00:00:00.000Z'))
    const { now, start, stop } = useNow(1000)

    start()
    start()
    vi.advanceTimersByTime(1000)

    // This cannot prove idempotency: two intervals tick at the same instant. lib/polling.spec.ts covers it.
    expect(now.value.toISOString()).toBe('2026-04-16T00:00:01.000Z')
    stop()
  })

  // A long-open tab must get a fresh cost projection (lib/forecast.ts) when the shared clock ticks.
  it('feeding the shared clock into monthProgress/projectMonthEnd yields a fresh projection once the clock advances', () => {
    // Just after the start of April (UTC): below MIN_PROJECTION_FRACTION, so there is no projection.
    vi.setSystemTime(new Date(Date.UTC(2026, 3, 1, 1, 0, 0)))
    const { now, start, stop } = useNow(60_000)
    start()
    const mtdMicros = 1_000_000
    const firstProjection = projectMonthEnd(mtdMicros, monthProgress(now.value))
    expect(firstProjection).toBeNull()

    // Exactly half of April (UTC). Restart the poller so start()'s immediate tick reads this time; another
    // setSystemTime plus advanceTimersByTime would compound the jump.
    stop()
    vi.setSystemTime(new Date(Date.UTC(2026, 3, 16, 0, 0, 0)))
    start()
    const secondProjection = projectMonthEnd(mtdMicros, monthProgress(now.value))

    expect(secondProjection).toBe(2_000_000) // mtdMicros / 0.5
    expect(secondProjection).not.toBe(firstProjection)
    stop()
  })
})
