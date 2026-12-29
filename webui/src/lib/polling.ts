// The shared poll loop: ticks on start and every interval, pauses while the tab is hidden, ticks at once when
// it becomes visible.

/** The part of Document used here, so tests need no jsdom. */
export interface VisibilityDocumentLike {
  readonly hidden: boolean
  addEventListener(type: 'visibilitychange', listener: () => void): void
  removeEventListener(type: 'visibilitychange', listener: () => void): void
}

export interface VisibilityPollerOptions {
  /** How often `tick` fires while the page is visible. */
  intervalMs: number
  /** One poll. Resolve true on failure to back off. Not awaited: the tick guards its own overlap. */
  tick: () => void | Promise<boolean | void>
  /** Defaults to the global document; without one this is a plain interval. */
  doc?: VisibilityDocumentLike
}

export interface VisibilityPoller {
  /** Idempotent: calling start() while already running is a no-op, mirroring the stores' own pre-existing startPolling/startAutoRefresh guards. */
  start(): void
  /** Idempotent: safe to call whether or not start() ever ran. */
  stop(): void
}

function resolveDoc(doc: VisibilityDocumentLike | undefined): VisibilityDocumentLike | undefined {
  if (doc) return doc
  return typeof document === 'undefined' ? undefined : (document as unknown as VisibilityDocumentLike)
}

/** Most ticks skipped between attempts while failing: 2^3 - 1, so a down gateway is retried at least every 8 intervals. */
const MAX_BACKOFF_EXPONENT = 3

/** backoffSkips is how many ticks to skip after `failures` consecutive failed polls; 0 while healthy. */
export function backoffSkips(failures: number): number {
  return 2 ** Math.min(failures, MAX_BACKOFF_EXPONENT) - 1
}

export function createVisibilityPoller({ intervalMs, tick: rawTick, doc }: VisibilityPollerOptions): VisibilityPoller {
  const target = resolveDoc(doc)
  let failures = 0
  let skipsLeft = 0

  /** run fires the store's tick and, when it reports failure, schedules the backoff. `force` (start, tab becoming visible) bypasses pending skips. */
  function run(force: boolean): void {
    if (!force && skipsLeft > 0) {
      skipsLeft--
      return
    }
    const result = rawTick()
    if (result instanceof Promise) {
      void result.then(
        (failed) => {
          failures = failed === true ? failures + 1 : 0
          skipsLeft = backoffSkips(failures)
        },
        () => {
          failures++
          skipsLeft = backoffSkips(failures)
        },
      )
    }
  }
  const tick = (): void => run(false)
  let timer: ReturnType<typeof setInterval> | undefined
  // `started` guards start(), not `timer`: a poller started while hidden has no timer yet.
  let started = false

  function clearTimer(): void {
    if (timer === undefined) return
    clearInterval(timer)
    timer = undefined
  }

  function scheduleTimer(): void {
    clearTimer()
    timer = setInterval(tick, intervalMs)
  }

  function onVisibilityChange(): void {
    if (!target) return
    if (target.hidden) {
      clearTimer()
    } else {
      run(true)
      scheduleTimer()
    }
  }

  // A poller started in a hidden tab waits: the visibility handler makes the first tick.
  function start(): void {
    if (started) return
    started = true
    if (!target?.hidden) {
      run(true)
      scheduleTimer()
    }
    target?.addEventListener('visibilitychange', onVisibilityChange)
  }

  function stop(): void {
    started = false
    clearTimer()
    target?.removeEventListener('visibilitychange', onVisibilityChange)
  }

  return { start, stop }
}
