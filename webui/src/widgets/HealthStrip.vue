<script setup lang="ts">
import { StatusDot } from '@perfect-design/ui'
import { computed } from 'vue'

import type { AttentionItem } from '@/lib/attention'
import { openBreakerCount } from '@/lib/kpi'
import { isProviderInTrouble } from '@/lib/provider-rate'
import NeedsAttention from '@/widgets/NeedsAttention.vue'
import type { AdminProviderView, AdminRedisView } from '@/types/api'

/** The verdict at the top of the overview: what needs the operator, then the state of the fleet in one line. */
const props = defineProps<{ items: AttentionItem[]; providers: AdminProviderView[]; redis: AdminRedisView; eventsSource: 'redis' | 'replica' | null }>()

// Info items are notes, not work.
const urgent = computed(() => props.items.filter((i) => i.severity !== 'info'))
const verdict = computed(() => {
  const n = urgent.value.length
  if (n === 0) return 'Nothing needs you'
  return n === 1 ? '1 thing needs you' : `${n} things need you`
})
const tone = computed(() => (urgent.value.some((i) => i.severity === 'danger') ? 'danger' : urgent.value.length > 0 ? 'warning' : 'success'))

const redisText = computed(() => {
  if (!props.redis.configured) return 'Redis not configured'
  if (props.eventsSource === null) return 'Redis checking'
  return props.eventsSource === 'redis' ? 'Redis connected' : 'Redis unreachable'
})
const fleet = computed(() => {
  const total = props.providers.length
  const healthy = total - props.providers.filter(isProviderInTrouble).length
  const breakers = openBreakerCount(props.providers)
  return [
    total === 0 ? 'No providers' : `${healthy} of ${total} providers healthy`,
    redisText.value,
    breakers === 0 ? 'No open discovery breakers' : `${breakers} open discovery breaker${breakers === 1 ? '' : 's'}`,
  ].join(' · ')
})
</script>

<template>
  <section class="panel overflow-hidden" aria-label="Fleet health">
    <div class="flex flex-wrap items-center justify-between gap-x-4 gap-y-1 px-4 py-3">
      <h2 class="m-0 flex items-center gap-2 text-xl font-semibold"><StatusDot :tone="tone" size="md" />{{ verdict }}</h2>
      <p class="text-muted-foreground m-0 text-xs">{{ fleet }}</p>
    </div>
    <NeedsAttention v-if="items.length > 0" :items="items" />
  </section>
</template>
