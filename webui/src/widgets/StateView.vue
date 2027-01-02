<script setup lang="ts">
import { EmptyState, ErrorState, LoadingState, StaleNotice } from '@perfect-design/ui'
import { computed } from 'vue'

export type ViewState = 'loading' | 'empty' | 'error' | 'ready'

const props = withDefaults(
  defineProps<{
    state: ViewState
    /** Fetch time of the data on screen; a stale one shows the notice above the content. */
    updatedAt?: number | string | Date | null
    emptyTitle?: string
    emptyDescription?: string
    errorTitle?: string
    errorMessage?: string
    retryable?: boolean
    rows?: number
    /** Shape of the loading placeholder; `card` suits a chart. */
    skeleton?: 'table' | 'card' | 'kpi-grid' | 'list'
    /** Height kept while loading, empty or failed; a number is pixels. */
    minHeight?: number | string
  }>(),
  { emptyTitle: 'Nothing here yet', errorTitle: 'Could not load data', retryable: true, rows: 5, skeleton: 'table' },
)
const emit = defineEmits<{ retry: [] }>()

const box = computed(() => (props.minHeight === undefined ? undefined : { minHeight: typeof props.minHeight === 'number' ? `${props.minHeight}px` : props.minHeight }))
</script>

<template>
  <LoadingState
    v-if="state === 'loading'"
    :variant="skeleton"
    :rows="skeleton === 'card' ? 1 : rows"
    :class="{ '[&>[data-slot=loading-state-skeleton]]:flex-auto': skeleton === 'card' }"
    :style="box"
    label="Loading"
  />
  <ErrorState
    v-else-if="state === 'error'"
    :style="box"
    :title="errorTitle"
    :message="errorMessage"
    :retryable="retryable"
    @retry="emit('retry')"
  />
  <EmptyState v-else-if="state === 'empty'" :style="box" :title="emptyTitle" :description="emptyDescription">
    <template v-if="$slots.action" #action><slot name="action" /></template>
  </EmptyState>
  <template v-else>
    <StaleNotice v-if="updatedAt" variant="inline" :timestamp="updatedAt" hide-when-fresh />
    <slot />
  </template>
</template>
