<script setup lang="ts">
import { faChevronRight } from '@fortawesome/free-solid-svg-icons'
import { Button, StatusDot } from '@perfect-design/ui'
import { computed, ref } from 'vue'

import FaIcon from '@/components/FaIcon.vue'
import { useEntityLinks } from '@/composables/useEntityLinks'
import type { AttentionItem, AttentionSeverity } from '@/lib/attention'

const TONE: Record<AttentionSeverity, 'danger' | 'warning' | 'info'> = { danger: 'danger', warning: 'warning', info: 'info' }
const SHOWN = 3

const props = defineProps<{ items: AttentionItem[] }>()
const { openLink } = useEntityLinks()

const all = ref(false)
const shown = computed(() => (all.value ? props.items : props.items.slice(0, SHOWN)))
</script>

<template>
  <div class="border-t">
    <ul class="m-0 flex list-none flex-col divide-y p-0" aria-label="Needs attention">
      <li v-for="item in shown" :key="`${item.subject}: ${item.summary}`">
        <button
          type="button"
          class="hover:bg-accent/60 focus-visible:ring-ring active:bg-muted grid h-auto w-full grid-cols-[8px_minmax(0,6rem)_minmax(0,1fr)_16px] items-center gap-3 px-4 py-1 text-left max-sm:min-h-[44px]! text-sm focus-visible:ring-2 focus-visible:ring-inset sm:h-[36px] sm:py-0 sm:grid-cols-[8px_10rem_minmax(0,1fr)_16px]"
          :data-severity="item.severity"
          @click="openLink(item.link)"
        >
          <StatusDot :tone="TONE[item.severity]" size="md" />
          <span class="sr-only">{{ item.severity }}</span>
          <span class="truncate font-medium" :title="item.subject">{{ item.subject }}</span>
          <span class="flex min-w-0 flex-col sm:flex-row sm:items-baseline sm:gap-3">
            <span class="min-w-0 max-sm:line-clamp-2 sm:truncate" :title="item.summary">{{ item.summary }}</span>
            <span v-if="item.detail" class="text-muted-foreground min-w-0 truncate font-mono text-xs sm:flex-1 sm:basis-0" :title="item.detail">{{ item.detail }}</span>
          </span>
          <FaIcon :icon="faChevronRight" class="text-muted-foreground text-xs" />
        </button>
      </li>
    </ul>
    <div v-if="items.length > SHOWN" class="border-t px-2 py-1">
      <Button variant="ghost" size="sm" :aria-expanded="all" @click="all = !all">{{ all ? 'Show fewer' : `Show all ${items.length}` }}</Button>
    </div>
  </div>
</template>
