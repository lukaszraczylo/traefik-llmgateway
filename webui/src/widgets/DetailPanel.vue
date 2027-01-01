<script setup lang="ts">
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from '@perfect-design/ui'

import type { PanelKind } from '@/lib/panel-selection'
import FilterByButton from '@/widgets/FilterByButton.vue'

defineProps<{ kind: PanelKind; id: string; title: string; subtitle?: string }>()
const emit = defineEmits<{ close: [] }>()

function onOpen(open: boolean): void {
  if (!open) emit('close')
}
</script>

<template>
  <Sheet :open="true" @update:open="onOpen">
    <SheetContent side="right" size="lg" :data-panel-kind="kind" :data-panel-id="id">
      <SheetHeader>
        <div class="flex min-w-0 items-center gap-1">
          <SheetTitle class="min-w-0 truncate">{{ title }}</SheetTitle>
          <FilterByButton v-if="kind === 'user' || kind === 'group' || kind === 'provider'" :kind="kind" :id="id" />
        </div>
        <SheetDescription :class="subtitle ? 'text-muted-foreground truncate text-sm' : 'sr-only'">{{ subtitle || `${kind} details for ${title}` }}</SheetDescription>
      </SheetHeader>
      <div class="min-w-0 flex-1 overflow-y-auto" data-panel-scroll>
        <slot />
      </div>
    </SheetContent>
  </Sheet>
</template>
