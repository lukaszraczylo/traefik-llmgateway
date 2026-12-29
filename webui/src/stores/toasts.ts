import { defineStore } from 'pinia'

/** ToastKind is one toast's visual/urgency tier — 'error' gets the longer default timeout (TOAST_TIMEOUT_MS) and an assertive aria-live region in ToastViewport.vue; 'success'/'info' share the shorter default and a polite region. */
export type ToastKind = 'success' | 'error' | 'info'

/** `id` is never reused, so a timer cannot dismiss a later toast. */
export interface Toast {
  id: number
  kind: ToastKind
  message: string
  timeoutMs: number
}

/** Auto-dismiss delay per kind, in ms. */
export const TOAST_TIMEOUT_MS: Record<ToastKind, number> = {
  success: 3000,
  info: 3000,
  error: 6000,
}

/** Above this the oldest toast is dropped. */
export const MAX_VISIBLE_TOASTS = 3

export interface PushToastInput {
  kind: ToastKind
  message: string
  /** Overrides TOAST_TIMEOUT_MS[kind] for this one toast. */
  timeoutMs?: number
}

/** The toast queue that ToastViewport.vue renders. */
export const useToastsStore = defineStore('toasts', {
  state: () => ({
    toasts: [] as Toast[],
    nextId: 1,
    /** Timer handles are kept off the Toast objects. */
    timers: {} as Record<number, ReturnType<typeof setTimeout>>,
  }),
  actions: {
    /** Skips a toast equal to the previous one only; the same message after other toasts shows again. */
    push({ kind, message, timeoutMs }: PushToastInput): void {
      const mostRecent = this.toasts[this.toasts.length - 1]
      if (mostRecent && mostRecent.kind === kind && mostRecent.message === message) return

      const id = this.nextId++
      const toast: Toast = { id, kind, message, timeoutMs: timeoutMs ?? TOAST_TIMEOUT_MS[kind] }
      this.toasts.push(toast)

      if (this.toasts.length > MAX_VISIBLE_TOASTS) {
        const dropped = this.toasts.shift()
        if (dropped) this.clearTimer(dropped.id)
      }

      this.timers[id] = setTimeout(() => this.dismiss(id), toast.timeoutMs)
    },
    dismiss(id: number): void {
      this.clearTimer(id)
      this.toasts = this.toasts.filter((t) => t.id !== id)
    },
    clearTimer(id: number): void {
      const timer = this.timers[id]
      if (timer === undefined) return
      clearTimeout(timer)
      delete this.timers[id]
    },
  },
})
