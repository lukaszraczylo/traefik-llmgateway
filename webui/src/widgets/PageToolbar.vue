<script setup lang="ts">
import { faArrowRightArrowLeft } from '@fortawesome/free-solid-svg-icons'
import { Button, FilterBar, Icon } from '@perfect-design/ui'
import type { FilterField, FilterItem } from '@perfect-design/ui'
import { computed, inject } from 'vue'

import { DEFAULT_SCOPE, useFiltersStore } from '@/stores/filters'
import { useDashboardStore } from '@/stores/dashboard'
import { TOOLBAR_HOST } from '@/widgets/PageShell.vue'
import RangeSelect from '@/widgets/RangeSelect.vue'

const SCOPE_KINDS = ['group', 'user', 'provider'] as const
const SCOPE_LABEL: Record<(typeof SCOPE_KINDS)[number], string> = { group: 'Group', user: 'User', provider: 'Provider' }

/** `compare` and `scope` show the controls only on pages whose data reads them. */
defineProps<{ compare?: boolean; scope?: boolean }>()

const filters = useFiltersStore()
const dashboard = useDashboardStore()
const host = inject(TOOLBAR_HOST, null)

const cmpDisabled = computed<boolean>(() => filters.cmp !== 'prev' && !filters.cmpSpec.available)
const cmpTitle = computed<string>(() => {
  if (filters.cmp === 'prev' && !filters.cmpSpec.available) {
    return `Comparison unavailable for this range (${filters.cmpSpec.reason}) — click to turn off`
  }
  if (filters.cmpSpec.available) return 'Compare against the previous equal-length period'
  return `Comparison unavailable for this range: ${filters.cmpSpec.reason}`
})

const names = computed(() => ({
  group: (dashboard.overview?.groups ?? []).map((g) => g.name),
  user: (dashboard.usage?.users ?? []).map((u) => u.id),
  provider: (dashboard.overview?.providers ?? []).map((p) => p.name),
}))
const fields = computed<FilterField[]>(() =>
  SCOPE_KINDS.map((k) => ({ id: k, label: SCOPE_LABEL[k], type: 'select', operators: ['eq'], options: names.value[k].map((n) => ({ value: n, label: n })) })),
)
const items = computed<FilterItem[]>(() => {
  const at = filters.scope.indexOf(':')
  if (at < 0) return []
  const field = filters.scope.slice(0, at)
  return [{ id: field, field, operator: 'eq', value: filters.scope.slice(at + 1) }]
})
// A scope holds one entity, so the newest chip replaces the older one.
function onItems(next: FilterItem[]): void {
  const added = next.filter((i) => typeof i.value === 'string' && i.value !== '')
  const pick = added.find((i) => `${i.field}:${i.value}` !== filters.scope) ?? added[0]
  filters.setFilters({ scope: pick ? `${pick.field}:${pick.value}` : DEFAULT_SCOPE })
}
</script>

<template>
  <Teleport :to="host ?? 'body'" :disabled="!host">
    <div class="flex flex-wrap items-center gap-2 [&_button]:pointer-coarse:h-[44px] max-sm:[&_button]:text-[14px] max-sm:[&_select]:text-[14px] [&_select]:py-0" role="toolbar" aria-label="Page filters">
      <RangeSelect />
      <Button v-if="compare" variant="outline" size="sm" :aria-pressed="filters.cmp === 'prev'" :disabled="cmpDisabled" :title="cmpTitle" @click="filters.toggleCmp()">
        <Icon :icon="faArrowRightArrowLeft" size="sm" />
        vs previous
      </Button>
      <FilterBar v-if="scope" class="w-auto" :model-value="items" :fields="fields" variant="compact" size="sm" clearable @update:model-value="onItems" />
      <slot />
    </div>
  </Teleport>
</template>
