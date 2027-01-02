<script setup lang="ts">
import { Button, FilterBar, StatusDot } from '@perfect-design/ui'
import type { FilterField, FilterItem } from '@perfect-design/ui'
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'

import { collapseEvents } from '@/lib/event-feed'
import { EVENT_KIND_LABEL, EVENT_KINDS, eventFilterFromParams, filterEvents, itemsFromFilter, kindLabel, paramsFromItems } from '@/lib/events-filter'
import { loadState } from '@/lib/load-state'
import { EVENTS_POLL_MS, useEventsStore } from '@/stores/events'
import { useNavStore } from '@/stores/nav'
import PageShell from '@/widgets/PageShell.vue'
import EventTable from '@/widgets/EventTable.vue'
import StateView from '@/widgets/StateView.vue'
import type { ViewState } from '@/widgets/StateView.vue'

const PAGE_STEP = 50
const PRESSED = 'border-primary bg-accent text-accent-foreground'
const POLL_SECONDS = EVENTS_POLL_MS / 1000

const events = useEventsStore()
const nav = useNavStore()

// --- Filters (all state lives in the hash: kind, user, provider, route) ---
const filter = computed(() => eventFilterFromParams(nav.params))
const items = computed<FilterItem[]>(() => itemsFromFilter(filter.value))

const fields = computed<FilterField[]>(() => [
  { id: 'kind', label: 'Kind', type: 'select', operators: ['eq'], options: EVENT_KINDS.map((k) => ({ value: k, label: EVENT_KIND_LABEL[k] })) },
  { id: 'user', label: 'User or group', type: 'text', operators: ['contains'], placeholder: 'name' },
  { id: 'provider', label: 'Provider', type: 'text', operators: ['eq'], placeholder: 'provider name' },
  { id: 'route', label: 'Route', type: 'text', operators: ['contains'], placeholder: 'chat/completions' },
])

function setItems(next: FilterItem[]): void {
  const keep = Object.fromEntries(Object.entries(nav.params).filter(([k]) => !(k in filter.value)))
  nav.goTo('events', { ...keep, ...paramsFromItems(next) })
}

const filtered = computed(() => filterEvents(events.events, filter.value))
const shown = ref(PAGE_STEP)
watch(filter, () => (shown.value = PAGE_STEP))
const grouped = computed(() => collapseEvents(filtered.value))
const visible = computed(() => grouped.value.slice(0, shown.value))
const remaining = computed(() => grouped.value.length - visible.value.length)

// --- Type chips: one per kind present, with its event count ---
const kinds = computed(() => {
  const counts = new Map<string, number>()
  for (const e of events.events) counts.set(e.kind, (counts.get(e.kind) ?? 0) + 1)
  return [...counts].sort((a, b) => b[1] - a[1]).map(([kind, count]) => ({ kind, count, label: kindLabel(kind) }))
})
function pickKind(kind: string): void {
  const { kind: _kind, ...rest } = nav.params
  nav.goTo('events', filter.value.kind === kind ? rest : { ...rest, kind })
}

// --- Live tail: the store polls while mounted and not paused ---
const live = ref(true)
function toggleLive(): void {
  live.value = !live.value
}
watch(live, (on) => (on ? events.startPolling() : events.stopPolling()))
onMounted(() => events.startPolling())
onUnmounted(() => events.stopPolling())

const state = computed<ViewState>(() => {
  const s = loadState({ loading: events.refreshing, hasData: events.lastUpdated !== null, error: events.error })
  if (s === 'skeleton') return 'loading'
  if (s === 'error') return 'error'
  return filtered.value.length === 0 ? 'empty' : 'ready'
})
const filterActive = computed(() => items.value.length > 0)
const emptyTitle = computed(() => (filterActive.value && events.events.length > 0 ? 'No events match the filter' : 'No events recorded'))
const emptyDescription = computed(() =>
  filterActive.value && events.events.length > 0 ? 'Change or clear a filter to see more of the last events.' : 'Rate-limit, budget and upstream events show up here as they happen.',
)
const sourceNote = computed(() => {
  if (events.lastUpdated === null) return ''
  return events.source === 'redis' ? 'All replicas' : `This replica only (${events.replica || 'unknown'})`
})
const countNote = computed(() => (filtered.value.length === events.events.length ? `${events.events.length.toLocaleString('en-US')} events` : `${filtered.value.length.toLocaleString('en-US')} of ${events.events.length.toLocaleString('en-US')} events`))
</script>

<template>
  <PageShell title="Events">
    <template #actions>
      <span class="text-muted-foreground flex items-center gap-1.5 text-xs" data-testid="events-live-status" role="status">
        <StatusDot :tone="live ? 'success' : 'neutral'" size="md" />
        {{ live ? `Live, every ${POLL_SECONDS}s` : 'Paused' }}
      </span>
      <Button variant="outline" size="sm" :aria-pressed="!live" @click="toggleLive">{{ live ? 'Pause' : 'Resume' }}</Button>
    </template>
    <div class="flex flex-col gap-2">
        <p v-if="events.degraded" role="note" class="border-border bg-card text-muted-foreground m-0 rounded-md border px-3 py-2 text-sm">
          Redis could not be read. Showing this replica's own events, which may miss events from other replicas.
        </p>
      <div class="flex flex-wrap items-center gap-1">
        <div v-if="kinds.length > 0" class="flex flex-wrap gap-1" role="group" aria-label="Event types">
          <Button v-for="k in kinds" :key="k.kind" variant="outline" size="sm" :class="filter.kind === k.kind ? PRESSED : ''" :aria-pressed="filter.kind === k.kind" @click="pickKind(k.kind)">
            {{ k.label }} <span class="text-muted-foreground tabular-nums">{{ k.count }}</span>
          </Button>
        </div>
        <FilterBar class="w-auto" :model-value="items" :fields="fields" variant="compact" size="sm" clearable @update:model-value="setItems" />
      </div>
      <section class="panel overflow-hidden" aria-label="Event feed">
        <h2 class="sr-only">Event feed</h2>
        <StateView :state="state" :empty-title="emptyTitle" :empty-description="emptyDescription" :error-message="events.error" :updated-at="events.lastUpdated ?? undefined" @retry="events.refresh()">
          <EventTable :groups="visible" />
        </StateView>
        <div v-if="events.lastUpdated !== null" data-testid="events-footer" class="text-muted-foreground flex flex-wrap items-center justify-between gap-2 border-t px-3 py-2 text-xs">
          <span>{{ countNote }}<template v-if="remaining > 0"> · showing {{ visible.length.toLocaleString('en-US') }} of {{ grouped.length.toLocaleString('en-US') }} rows</template></span>
          <Button v-if="remaining > 0" variant="outline" size="sm" @click="shown += PAGE_STEP">Show {{ Math.min(PAGE_STEP, remaining) }} more</Button>
          <span>{{ sourceNote }}</span>
        </div>
      </section>
    </div>
  </PageShell>
</template>
