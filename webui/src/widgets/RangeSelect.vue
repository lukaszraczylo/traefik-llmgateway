<script setup lang="ts">
import { NativeSelect } from '@perfect-design/ui'

import { RANGE_KEYS, RANGE_LABEL } from '@/lib/range'
import type { RangeKey } from '@/lib/range'
import { useFiltersStore } from '@/stores/filters'

const filters = useFiltersStore()
const OPTIONS = RANGE_KEYS.map((key) => ({ value: key, label: RANGE_LABEL[key] }))

function onRange(value: string): void {
  filters.setFilters({ range: value as RangeKey })
}
</script>

<template>
  <NativeSelect class="w-auto [&_select]:py-0 [&_select]:max-sm:text-[14px]" :model-value="filters.range" :options="OPTIONS" size="sm" aria-label="Time range" @update:model-value="onRange" />
</template>
