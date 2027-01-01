<script setup lang="ts">
import { OfflineIndicator, PageHeader, StaleNotice, Tabs, TabsContent, TabsList, TabsTrigger } from '@perfect-design/ui'

import { useDashboardStore } from '@/stores/dashboard'

/** Six missed 5 s dashboard polls: older data means polling has stalled. */
const STALE_AFTER_MS = 30_000

defineProps<{ title: string; tabs?: Array<{ value: string; label: string }>; tab?: string }>()
const emit = defineEmits<{ pick: [value: string] }>()

const dashboard = useDashboardStore()
</script>

<template>
  <component :is="tabs ? Tabs : 'div'" v-bind="tabs ? { modelValue: tab, 'onUpdate:modelValue': (v: unknown) => emit('pick', String(v)) } : {}" class="flex flex-col gap-4">
    <PageHeader variant="compact" class="pb-0" :tabs-label="`${title} views`">
      <template #title><span class="text-[17px]">{{ title }}</span></template>
      <template #actions>
        <StaleNotice
          v-if="dashboard.lastUpdated"
          variant="inline"
          :timestamp="dashboard.lastUpdated"
          :stale-after="STALE_AFTER_MS"
          :refreshing="dashboard.refreshing"
          refreshable
          hide-when-fresh
          @refresh="dashboard.refresh()"
        />
        <OfflineIndicator variant="pill" />
        <span v-if="dashboard.error" class="text-destructive text-xs" role="status">refresh failed</span>
        <slot name="actions" />
      </template>
      <template v-if="tabs" #tabs>
        <TabsList size="sm" :aria-label="`${title} views`">
          <TabsTrigger v-for="t in tabs" :key="t.value" :value="t.value">{{ t.label }}</TabsTrigger>
        </TabsList>
      </template>
    </PageHeader>
    <template v-if="tabs">
      <TabsContent v-for="t in tabs" :key="t.value" :value="t.value" class="mt-0 flex flex-col gap-4">
        <slot v-if="t.value === tab" />
      </TabsContent>
    </template>
    <div v-else class="flex flex-col gap-4">
      <slot />
    </div>
  </component>
</template>
