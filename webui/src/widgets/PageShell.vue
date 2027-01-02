<script lang="ts">
import type { InjectionKey, Ref } from 'vue'

/** Where an untabbed page's toolbar teleports to: the header row. Null on tabbed pages, whose toolbar stays under the tabs. */
export const TOOLBAR_HOST: InjectionKey<Ref<HTMLElement | null> | null> = Symbol('toolbar-host')
</script>

<script setup lang="ts">
import { OfflineIndicator, PageHeader, StaleNotice, Tabs, TabsContent, TabsList, TabsTrigger } from '@perfect-design/ui'

import { provide, ref } from 'vue'

import { useDashboardStore } from '@/stores/dashboard'

/** Six missed 5 s dashboard polls: older data means polling has stalled. */
const STALE_AFTER_MS = 30_000

const props = defineProps<{ title: string; summary?: string; tabs?: Array<{ value: string; label: string }>; tab?: string }>()
const emit = defineEmits<{ pick: [value: string] }>()

const dashboard = useDashboardStore()

const toolbarHost = ref<HTMLElement | null>(null)
provide(TOOLBAR_HOST, props.tabs ? null : toolbarHost)
</script>

<template>
  <component :is="tabs ? Tabs : 'div'" v-bind="tabs ? { modelValue: tab, 'onUpdate:modelValue': (v: unknown) => emit('pick', String(v)) } : {}" class="flex flex-col gap-[24px] [&_button[aria-pressed=true]]:border-primary [&_button[aria-pressed=true]]:bg-accent [&_button[aria-pressed=true]]:text-accent-foreground">
    <PageHeader variant="compact" title-as="div" class="pb-0 [&_[data-slot=page-header-actions]_button]:pointer-coarse:h-[44px] max-sm:[&_[data-slot=page-header-actions]_button]:text-[14px]" :tabs-label="`${title} views`">
      <template #title>
        <div class="flex flex-wrap items-baseline gap-x-3">
          <h1 class="m-0 text-[22px] font-semibold">{{ title }}</h1>
          <span v-if="summary" class="text-muted-foreground text-xs font-normal tracking-normal">{{ summary }}</span>
        </div>
      </template>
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
        <div v-if="!tabs" ref="toolbarHost" class="contents" />
      </template>
      <template v-if="tabs" #tabs>
        <TabsList size="sm" class="max-sm:[&_[role=tab]]:px-2 max-[360px]:[&_[role=tab]]:px-[3px]!" :aria-label="`${title} views`">
          <TabsTrigger v-for="t in tabs" :key="t.value" :value="t.value">{{ t.label }}</TabsTrigger>
        </TabsList>
      </template>
    </PageHeader>
    <template v-if="tabs">
      <TabsContent v-for="t in tabs" :key="t.value" :value="t.value" class="mt-0 flex flex-col gap-[24px]">
        <slot v-if="t.value === tab" />
      </TabsContent>
    </template>
    <div v-else class="flex flex-col gap-[24px]">
      <slot />
    </div>
  </component>
</template>
