<script setup lang="ts">
import { Badge, Button, DescriptionItem, DescriptionList, StatusDot } from '@perfect-design/ui'
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'

import LimitsForm from '@/components/forms/LimitsForm.vue'
import { useNow } from '@/composables/useNow'
import { providerAccessCell } from '@/lib/access-matrix'
import { kindLabel } from '@/lib/events-filter'
import { formatCompactCount, formatCostDisplay, userSourceLabel } from '@/lib/format'
import { formatLastSeen } from '@/lib/last-seen'
import { loadState } from '@/lib/load-state'
import { effectiveLimitRows, meterModel } from '@/lib/meters'
import { userModelRows } from '@/lib/user-models'
import { useConsumersStore } from '@/stores/consumers'
import { useDashboardStore } from '@/stores/dashboard'
import { useEventsStore } from '@/stores/events'
import { useFiltersStore } from '@/stores/filters'
import { useNavStore } from '@/stores/nav'
import RangeSelect from '@/widgets/RangeSelect.vue'
import FilterByButton from '@/widgets/FilterByButton.vue'
import DetailPanel, { PANEL_ROW } from '@/widgets/DetailPanel.vue'
import type { PanelFigure } from '@/widgets/DetailPanel.vue'
import MeterBar from '@/widgets/MeterBar.vue'
import ModelName from '@/widgets/ModelName.vue'
import PanelSection from '@/widgets/PanelSection.vue'
import StateView from '@/widgets/StateView.vue'
import type { ViewState } from '@/widgets/StateView.vue'

const EVENT_ROWS = 8
const THROTTLE_KINDS: ReadonlySet<string> = new Set(['rate_limit', 'paced'])

const props = defineProps<{ id: string }>()
const emit = defineEmits<{ close: [] }>()

const dashboard = useDashboardStore()
const consumers = useConsumersStore()
const events = useEventsStore()
const filters = useFiltersStore()
const nav = useNavStore()
const { now, start: startClock, stop: stopClock } = useNow()

const entry = computed(() => dashboard.usage?.users.find((u) => u.id === props.id))
const consumer = computed(() => consumers.data?.users.find((u) => u.name === props.id))
const groups = computed(() => entry.value?.groups ?? (entry.value?.groupName ? [entry.value.groupName] : []))

const subtitle = computed(() => (entry.value ? `User · ${groups.value.join(', ') || 'no group'} · last seen ${formatLastSeen(entry.value.lastSeen, now.value)}` : 'User'))

const figures = computed<PanelFigure[] | undefined>(() => {
  const e = entry.value
  if (!e) return undefined
  const known = (value: string): string => (e.storeDown ? '—' : value)
  return [
    { label: 'Req today', value: known(formatCompactCount(e.requestsPerDay)) },
    { label: 'Tokens today', value: known(formatCompactCount(e.tokensInPerDay + e.tokensOutPerDay)) },
    { label: 'Cost today', value: known(formatCostDisplay(e.costPerDayMicroUsd)) },
  ]
})

// --- Meters + effective limits ---------------------------------------------

const meters = computed(() => (entry.value ? meterModel(entry.value, entry.value.limits) : []))
const limitRows = computed(() => effectiveLimitRows(entry.value?.limits, entry.value?.limitSources))
const exempt = computed(() => entry.value?.exemptRequestsPerMonth ?? 0)

// --- Models used ------------------------------------------------------------

const userModelStats = computed(() => dashboard.overview?.features.userModelStats ?? false)
const detail = computed(() => consumers.models[props.id])
const modelRows = computed(() => userModelRows(detail.value?.totals?.rows ?? []))
const modelsState = computed<ViewState>(() => {
  if (dashboard.overview !== null && (!userModelStats.value || detail.value?.unavailable)) return 'empty'
  const s = loadState({ loading: detail.value?.loading ?? true, hasData: detail.value?.totals != null, error: detail.value?.error ?? '' })
  if (s === 'skeleton') return 'loading'
  if (s === 'error') return 'error'
  return modelRows.value.length === 0 ? 'empty' : 'ready'
})
const modelsEmptyTitle = computed(() => (userModelStats.value ? 'No model traffic in this range' : 'Per-user model statistics are off'))
const modelsEmptyDescription = computed(() => (userModelStats.value ? 'Choose a longer range to look further back.' : 'Enable admin.stats.userModel to see which models this user calls.'))

function loadModels(): Promise<void> {
  return userModelStats.value ? consumers.fetchUserModels(props.id, filters.window, filters.span) : Promise.resolve()
}

// --- Throttle events --------------------------------------------------------

const throttled = computed(() => events.events.filter((e) => e.user === props.id && THROTTLE_KINDS.has(e.kind)).slice(0, EVENT_ROWS))
const eventsState = computed<ViewState>(() => {
  const s = loadState({ loading: events.refreshing, hasData: events.lastUpdated !== null, error: events.error })
  if (s === 'skeleton') return 'loading'
  if (s === 'error') return 'error'
  return throttled.value.length === 0 ? 'empty' : 'ready'
})
const EVENT_TONE: Record<string, 'warning' | 'info'> = { rate_limit: 'warning', paced: 'info' }

function clock(iso: string): string {
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? '' : d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hour12: false })
}

// --- Access ----------------------------------------------------------------

const groupRows = computed(() => (consumers.data?.groups ?? []).filter((g) => groups.value.includes(g.name)))
interface ProviderAccess {
  name: string
  detail: string
  zero: boolean
  allowed: number
}

// With several groups, the most permissive one decides what the user can reach.
const providers = computed<ProviderAccess[]>(() => {
  const best = new Map<string, ProviderAccess>()
  for (const g of groupRows.value) {
    for (const name of g.allowedProviders) {
      const cell = providerAccessCell(g, name)
      const allowed = g.modelAccess[name]?.allowed ?? Number.POSITIVE_INFINITY
      const prev = best.get(name)
      if (!prev || allowed > prev.allowed) best.set(name, { name, detail: cell.detail ?? '', zero: cell.zero === true, allowed })
    }
  }
  return [...best.values()].sort((a, b) => a.name.localeCompare(b.name))
})
const accessState = computed<ViewState>(() => (consumers.data ? 'ready' : consumers.error ? 'error' : 'loading'))

// --- Snippet -----------------------------------------------------------------

const snippetOpen = ref(false)
const groupNames = computed(() => (consumers.data?.groups ?? []).map((g) => g.name))
const userNames = computed(() => (consumers.data?.users ?? []).map((u) => u.name))

watch([() => props.id, () => filters.range, userModelStats], () => void loadModels())
watch(() => props.id, () => (snippetOpen.value = false))
onMounted(() => {
  startClock()
  events.startPolling()
  void consumers.ensureConsumers()
  void loadModels()
})
onUnmounted(() => {
  stopClock()
  events.stopPolling()
})
</script>

<template>
  <DetailPanel kind="user" :id="id" :title="id" :subtitle="subtitle" :figures="figures" @close="emit('close')">
    <div class="flex flex-col divide-y px-1 pb-4" data-testid="user-panel">
      <div v-if="!entry" class="text-muted-foreground py-3 text-sm">No usage scope for this user yet. It appears after their first request.</div>
      <template v-else>
        <div class="flex flex-wrap items-center gap-2 pb-3 text-sm">
          <Badge v-if="consumer?.admin" tone="danger" size="sm">admin</Badge>
          <Badge v-if="consumer?.source" tone="neutral" variant="outline" size="sm" data-testid="user-source">{{ userSourceLabel(consumer.source) }}</Badge>
          <span v-for="g in groups" :key="g" class="inline-flex items-center rounded-md border">
            <button type="button" :class="PANEL_ROW" class="min-h-6 px-2 text-xs" @click="nav.openPanel('group', g)">{{ g }}</button>
            <FilterByButton kind="group" :id="g" />
          </span>
        </div>

        <PanelSection title="Meters">
          <div v-if="meters.length" class="flex flex-col gap-3">
            <MeterBar v-for="m in meters" :key="m.label" :meter="m" />
          </div>
          <p v-else class="text-muted-foreground m-0 text-sm">No limits apply to this user.</p>
        </PanelSection>

        <PanelSection title="Effective limits">
          <DescriptionList v-if="limitRows.length || exempt" variant="inline" size="sm" density="compact">
            <DescriptionItem v-for="r in limitRows" :key="r.key" :term="r.label">
              <span class="flex flex-col items-end text-right">
                <span :class="r.prose ? '' : 'tabular-nums'">{{ r.value }}</span>
                <span v-if="r.source" class="text-muted-foreground text-xs">{{ r.source }}</span>
              </span>
            </DescriptionItem>
            <DescriptionItem v-if="exempt" term="Exempt requests/month">
              <span class="flex flex-col items-end text-right">
                <span class="tabular-nums">{{ formatCompactCount(exempt) }}</span>
                <span class="text-muted-foreground text-xs">limitExemptKinds</span>
              </span>
            </DescriptionItem>
          </DescriptionList>
          <p v-else class="text-muted-foreground m-0 text-sm">No limits set.</p>
        </PanelSection>

        <PanelSection title="Models used">
          <div class="flex"><RangeSelect /></div>
          <StateView :state="modelsState" :empty-title="modelsEmptyTitle" :empty-description="modelsEmptyDescription" :error-message="detail?.error" skeleton="list" :rows="3" @retry="loadModels()">
            <ul class="m-0 flex list-none flex-col p-0" aria-label="Models used">
              <li v-for="m in modelRows" :key="m.id" class="flex h-8 items-center justify-between gap-3 px-2 text-sm">
                <ModelName :id="m.id" class="min-w-0" />
                <span class="shrink-0 text-right text-xs tabular-nums">{{ formatCompactCount(m.req) }} req · {{ formatCostDisplay(m.cost) }}</span>
              </li>
            </ul>
          </StateView>
        </PanelSection>

        <PanelSection title="Recent rate-limit and paced events">
          <StateView :state="eventsState" empty-title="No recent throttling" empty-description="The Events page lists all other recent events." :error-message="events.error" skeleton="list" :rows="2" @retry="events.refresh()">
            <ul class="m-0 flex list-none flex-col p-0" aria-label="Recent throttle events">
              <li v-for="(e, i) in throttled" :key="`${e.time}-${i}`" class="flex h-8 items-center gap-2 px-2 text-sm" :title="e.message">
                <StatusDot class="shrink-0" :tone="EVENT_TONE[e.kind] ?? 'neutral'" size="md" />
                <span class="text-muted-foreground shrink-0 font-mono text-xs">{{ clock(e.time) }}</span>
                <span class="text-muted-foreground shrink-0">{{ kindLabel(e.kind) }}</span>
                <span class="min-w-0 flex-1 truncate">{{ e.model || e.provider || e.route }}</span>
              </li>
            </ul>
          </StateView>
        </PanelSection>

        <PanelSection title="Access">
          <StateView :state="accessState" :error-message="consumers.error" skeleton="list" :rows="2" @retry="consumers.fetchConsumers()">
            <DescriptionList variant="stacked" size="sm" density="compact">
              <DescriptionItem term="Providers">
                <span v-if="providers.length === 0" class="text-muted-foreground">None granted by group</span>
                <span v-else class="flex flex-wrap gap-1">
                  <Badge v-for="p in providers" :key="p.name" :tone="p.zero ? 'warning' : 'neutral'" variant="outline" size="sm" class="font-mono" :title="p.zero ? 'Provider granted, but no model matches the group model list' : undefined">{{ p.name }}<template v-if="p.detail"> · {{ p.detail }}</template></Badge>
                </span>
              </DescriptionItem>
              <DescriptionItem v-if="consumer?.providers?.length" term="Personal providers">
                <span class="flex flex-wrap gap-1">
                  <Badge v-for="p in consumer.providers" :key="p" tone="neutral" variant="outline" size="sm" class="font-mono">{{ p }}</Badge>
                </span>
              </DescriptionItem>
              <DescriptionItem v-if="consumer?.models?.length" term="Personal models">
                <span class="flex flex-col gap-1">
                  <ModelName v-for="m in consumer.models" :id="m" :key="m" />
                </span>
              </DescriptionItem>
            </DescriptionList>
          </StateView>
        </PanelSection>

      </template>
    </div>
    <template v-if="entry && snippetOpen" #snippet>
      <PanelSection title="Change limits">
        <LimitsForm :group-names="groupNames" :user-names="userNames" preset-kind="user" :preset-name="id" />
      </PanelSection>
    </template>
    <template v-if="entry" #footer>
      <Button variant="outline" size="sm" :aria-expanded="snippetOpen" @click="snippetOpen = !snippetOpen">
        {{ snippetOpen ? 'Hide limits snippet' : 'Generate limits snippet' }}
      </Button>
    </template>
  </DetailPanel>
</template>
