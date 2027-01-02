<script lang="ts">
export interface PanelFigure {
  label: string
  /** `—` when the data has no value. */
  value: string
  /** The period the figure covers. */
  note?: string
}

/** Classes of a clickable row inside a panel. */
export const PANEL_ROW = 'hover:bg-accent/60 active:bg-muted focus-visible:ring-ring rounded-md focus-visible:ring-2 focus-visible:outline-none focus-visible:ring-inset'
</script>

<script setup lang="ts">
import { Sheet, SheetContent, SheetDescription, SheetFooter, SheetHeader, SheetTitle } from '@perfect-design/ui'
import { onUnmounted } from 'vue'
import type { VNode } from 'vue'

import { restoreOpenerFocus } from '@/lib/panel-opener'
import type { PanelKind } from '@/lib/panel-selection'
import FilterByButton from '@/widgets/FilterByButton.vue'

withDefaults(defineProps<{ kind: PanelKind; id: string; title: string; subtitle?: string; figures?: PanelFigure[]; size?: 'lg' | 'xl' }>(), { size: 'lg' })
const emit = defineEmits<{ close: [] }>()

function onOpen(open: boolean): void {
  if (!open) emit('close')
}

// Without this the sheet focuses its first button, which then looks selected. Deferred, so that the sheet's
// return-focus handler still sees the opener as the active element.
function focusSheet(event: Event): void {
  event.preventDefault()
  const sheet = event.target as HTMLElement
  queueMicrotask(() => sheet.focus({ preventScroll: true }))
}

// A panel opened from a button unmounts on close, so the sheet cannot find its way back on its own.
onUnmounted(() => {
  requestAnimationFrame(restoreOpenerFocus)
})

// The snippet precedes its footer button in tab order, so it takes focus. Its full height lets it reach the top
// while the form is still loading.
function reveal(vnode: VNode): void {
  const el = vnode.el as HTMLElement
  el.scrollIntoView({ block: 'start' })
  el.focus({ preventScroll: true })
}
</script>

<template>
  <Sheet :open="true" @update:open="onOpen">
    <SheetContent side="right" :size="size" class="max-sm:w-full focus:outline-none" :data-panel-kind="kind" :data-panel-id="id" @open-auto-focus="focusSheet">
      <SheetHeader class="pe-8!">
        <div class="flex min-w-0 items-center gap-1">
          <SheetTitle class="min-w-0 truncate">{{ title }}</SheetTitle>
          <FilterByButton v-if="kind === 'user' || kind === 'group' || kind === 'provider'" :kind="kind" :id="id" />
        </div>
        <SheetDescription :class="subtitle ? 'text-muted-foreground truncate text-sm' : 'sr-only'">{{ subtitle || `${kind} details for ${title}` }}</SheetDescription>
      </SheetHeader>
      <dl v-if="figures" class="m-0 grid shrink-0 grid-cols-3 gap-3 px-1" data-testid="panel-figures">
        <div v-for="f in figures" :key="f.label" class="flex min-w-0 flex-col">
          <dt class="text-muted-foreground truncate text-xs">{{ f.label }}</dt>
          <dd class="m-0 flex min-w-0 flex-col" :title="f.value">
            <span class="truncate text-xl font-semibold tabular-nums">{{ f.value }}</span>
            <span v-if="f.note" class="text-muted-foreground truncate text-xs">{{ f.note }}</span>
          </dd>
        </div>
      </dl>
      <div class="min-w-0 flex-1 overflow-y-auto" data-panel-scroll>
        <slot />
        <div v-if="$slots.snippet" tabindex="-1" class="focus-visible:ring-ring min-h-full rounded-md focus-visible:ring-2 focus-visible:outline-none focus-visible:ring-inset" data-testid="panel-snippet" @vue:mounted="reveal">
          <slot name="snippet" />
        </div>
      </div>
      <SheetFooter v-if="$slots.footer" class="shrink-0 flex-row flex-wrap border-t pt-3">
        <slot name="footer" />
      </SheetFooter>
    </SheetContent>
  </Sheet>
</template>
