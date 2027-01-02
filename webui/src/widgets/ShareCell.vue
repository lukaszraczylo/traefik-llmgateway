<script setup lang="ts">
import { StatBar } from '@perfect-design/ui'
import { computed } from 'vue'

const props = withDefaults(defineProps<{ value: number | null | undefined; label?: string }>(), { label: 'Share' })

const pct = computed(() => (Number.isFinite(props.value) ? Math.min(100, Math.max(0, (props.value as number) * 100)) : null))
const text = computed(() => (pct.value === null ? '—' : `${pct.value < 10 && pct.value > 0 ? pct.value.toFixed(1) : Math.round(pct.value)}%`))
</script>

<template>
  <span v-if="pct === 0" class="text-muted-foreground" data-numeric>{{ text }}</span>
  <span v-else class="flex items-center gap-2">
    <StatBar class="wb-share-bar flex-1" :label="label" :value="pct ?? 0" :max="100" :value-text="text" tone="primary" size="sm" layout="inline" hide-label />
    <span class="w-11 shrink-0 text-xs" data-numeric aria-hidden="true">{{ text }}</span>
  </span>
</template>
