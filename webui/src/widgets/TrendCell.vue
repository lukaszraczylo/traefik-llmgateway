<script setup lang="ts">
import { Sparkline } from '@perfect-design/ui'

import { TREND_DAYS } from '@/lib/trend'
import type { Trend } from '@/lib/trend'

defineProps<{ trend: Trend | undefined; name: string }>()
</script>

<template>
  <Sparkline v-if="trend && trend.points.some((p) => p > 0)" :data="trend.points" size="md" class="h-5" :label="`Requests per day for ${name}, last ${TREND_DAYS} days`" />
  <span v-else class="text-muted-foreground">—</span>
</template>
