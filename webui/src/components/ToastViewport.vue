<script setup lang="ts">
import { ToastItem } from '@perfect-design/ui'
import { computed } from 'vue'

import type { Toast, ToastKind } from '@/stores/toasts'
import { useToastsStore } from '@/stores/toasts'

/**
 * The one toast stack, mounted once in App.vue. Both live regions stay mounted from the first render:
 * screen readers often miss a live region that is inserted already filled. Toasts render inside the
 * region that matches their kind, so only its content changes.
 */
const toasts = useToastsStore()

const VARIANT: Record<ToastKind, 'success' | 'danger' | 'info'> = {
  success: 'success',
  error: 'danger',
  info: 'info',
}

/** success/info announce politely, error assertively. */
const politeToasts = computed<Toast[]>(() => toasts.toasts.filter((t) => t.kind !== 'error'))
const assertiveToasts = computed<Toast[]>(() => toasts.toasts.filter((t) => t.kind === 'error'))

function onDismiss(toast: Toast): void {
  toasts.dismiss(toast.id)
}
</script>

<template>
  <div
    class="pointer-events-none fixed inset-x-0 bottom-0 z-(--z-toast) flex flex-col-reverse gap-2 p-4 pb-[calc(env(safe-area-inset-bottom)+1rem)] sm:inset-x-auto sm:right-4 sm:bottom-4 sm:w-96"
  >
    <div aria-live="assertive" class="flex flex-col-reverse gap-2">
      <TransitionGroup
        tag="div"
        class="flex flex-col-reverse gap-2"
        enter-active-class="transition duration-150 ease-out motion-reduce:transition-none"
        enter-from-class="translate-y-2 opacity-0"
        leave-active-class="transition duration-150 ease-in motion-reduce:transition-none"
        leave-to-class="opacity-0"
      >
        <div v-for="toast in assertiveToasts" :key="toast.id" class="pointer-events-auto">
          <ToastItem
            :title="toast.message"
            :variant="VARIANT[toast.kind]"
            :announce="false"
            :dismiss-label="`Dismiss: ${toast.message}`"
            @dismiss="onDismiss(toast)"
          />
        </div>
      </TransitionGroup>
    </div>
    <div aria-live="polite" class="flex flex-col-reverse gap-2">
      <TransitionGroup
        tag="div"
        class="flex flex-col-reverse gap-2"
        enter-active-class="transition duration-150 ease-out motion-reduce:transition-none"
        enter-from-class="translate-y-2 opacity-0"
        leave-active-class="transition duration-150 ease-in motion-reduce:transition-none"
        leave-to-class="opacity-0"
      >
        <div v-for="toast in politeToasts" :key="toast.id" class="pointer-events-auto">
          <ToastItem
            :title="toast.message"
            :variant="VARIANT[toast.kind]"
            :announce="false"
            :dismiss-label="`Dismiss: ${toast.message}`"
            @dismiss="onDismiss(toast)"
          />
        </div>
      </TransitionGroup>
    </div>
  </div>
</template>
