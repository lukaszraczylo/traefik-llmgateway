import { ref, type Ref } from 'vue'

import { createVisibilityPoller, type VisibilityPoller } from '@/lib/polling'

/** Clock tick in ms; coarse because only forecasts and elapsed-time readings use it. */
const NOW_TICK_MS = 60_000

export interface UseNow {
  /** Time-dependent reads use this ref, not their own `new Date()`, so they update and agree. */
  now: Ref<Date>
  /** Idempotent; call from onMounted. */
  start: () => void
  /** Idempotent; call from onUnmounted. */
  stop: () => void
}

/**
 * A reactive clock that ticks while the tab is visible. The caller owns start() and stop(); this
 * composable registers no lifecycle hooks, so it works outside a component.
 */
export function useNow(intervalMs = NOW_TICK_MS): UseNow {
  const now = ref(new Date())
  let poller: VisibilityPoller | undefined

  function start(): void {
    if (poller) return
    poller = createVisibilityPoller({
      intervalMs,
      tick: () => {
        now.value = new Date()
      },
    })
    poller.start()
  }

  function stop(): void {
    poller?.stop()
    poller = undefined
  }

  return { now, start, stop }
}
