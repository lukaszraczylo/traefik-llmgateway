<script setup lang="ts">
import { Sparkline } from '@perfect-design/ui'
import { computed } from 'vue'

import { splitPartial } from '@/lib/series'
import { TREND_DAYS } from '@/lib/trend'
import type { Trend } from '@/lib/trend'

const props = defineProps<{ trend: Trend | undefined; name: string }>()

const points = computed(() => splitPartial([], props.trend?.points ?? [], 0).points)
</script>

<template>
  <Sparkline v-if="points.some((p) => p > 0)" :data="points" size="md" class="h-5" :label="`Requests per day for ${name}, last ${TREND_DAYS} days, today not plotted`" />
  <span v-else class="text-muted-foreground">—</span>
</template>
