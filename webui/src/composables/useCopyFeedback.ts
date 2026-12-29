import { onUnmounted, ref, type Ref } from 'vue'

/** How long a copy outcome stays visible before it returns to `idle`, in ms. */
const RESET_MS = 1500

export type CopyFeedbackState = 'idle' | 'copied' | 'selected' | 'failed'

export interface UseCopyFeedback {
  /** The current feedback state — drives a caller's own icon/label swap. */
  state: Ref<CopyFeedbackState>
  /** Records a copyText() outcome and restarts the reset timer. */
  set: (result: 'copied' | 'selected' | 'failed') => void
}

/** Shows a transient copy outcome. Call from a component's setup(): it clears its timer in onUnmounted. */
export function useCopyFeedback(): UseCopyFeedback {
  const state = ref<CopyFeedbackState>('idle')
  let resetTimer: ReturnType<typeof setTimeout> | undefined

  function set(result: 'copied' | 'selected' | 'failed'): void {
    state.value = result
    clearTimeout(resetTimer)
    resetTimer = setTimeout(() => {
      state.value = 'idle'
    }, RESET_MS)
  }

  onUnmounted(() => clearTimeout(resetTimer))

  return { state, set }
}
