<script setup lang="ts">
import { Button, KpiTile, LineChart, Sparkline, StatGroup } from '@perfect-design/ui'
import { computed, onMounted, onUnmounted, watch } from 'vue'

import { useEntityLinks } from '@/composables/useEntityLinks'
import { deriveAttention } from '@/lib/attention'
import { formatBucketLabel, formatCompactCount, formatCostDisplay } from '@/lib/format'
import { loadState } from '@/lib/load-state'
import { deltaOf, stackOrder, sumPoints, trafficSeries } from '@/lib/overview-metrics'
import { partialNote, splitPartial } from '@/lib/series'
import { TOP_USERS_RANK_LIMIT, rankTopUsers } from '@/lib/top-users'
import { wbColumns } from '@/lib/wb-columns'
import { useDashboardStore } from '@/stores/dashboard'
import { useEventsStore } from '@/stores/events'
import { useFiltersStore } from '@/stores/filters'
import { useNavStore } from '@/stores/nav'
import { useOverviewStore } from '@/stores/overview'
import HealthStrip from '@/widgets/HealthStrip.vue'
import ModelName from '@/widgets/ModelName.vue'
import PageShell from '@/widgets/PageShell.vue'
import PageToolbar from '@/widgets/PageToolbar.vue'
import StateView from '@/widgets/StateView.vue'
import type { ViewState } from '@/widgets/StateView.vue'
import WbTable from '@/widgets/WbTable.vue'

const MIN_SPARK_POINTS = 2
const CHART_HEIGHT = 280
const LOOK_FURTHER = 'Choose a longer range to look further back.'

interface RankRow {
  id: string
  name: string
  value: number
  share: number | null
}

const dashboard = useDashboardStore()
const events = useEventsStore()
const filters = useFiltersStore()
const nav = useNavStore()
const data = useOverviewStore()
const { openEntity } = useEntityLinks()

const overview = computed(() => dashboard.overview)
const pageState = computed<ViewState>(() => {
  const s = loadState({ loading: true, hasData: dashboard.overview !== null && dashboard.usage !== null, error: dashboard.error })
  return s === 'skeleton' ? 'loading' : s === 'ready' ? 'ready' : 'error'
})

function sectionState(loaded: boolean, error: string, empty: boolean): ViewState {
  if (loaded) return empty ? 'empty' : 'ready'
  return error ? 'error' : 'loading'
}

// --- Health + attention ---------------------------------------------------

const eventsSource = computed(() => (events.lastUpdated ? events.source : null))
const attention = computed(() =>
  deriveAttention(
    overview.value,
    dashboard.usage,
    events.lastUpdated ? { source: events.source, events: events.events } : null,
    overview.value?.routers ?? [],
  ),
)

// --- KPI tiles --------------------------------------------------------------

const trafficPending = computed(() => !data.trafficLoaded && !data.error.traffic)

/** A tile's figure, its change and the previous period's figure as its second line. */
function tile(points: number[], previous: number[] | undefined, format: (n: number) => string) {
  const total = data.trafficLoaded ? sumPoints(points) : null
  const before = previous ? sumPoints(previous) : null
  const plotted = splitPartial(data.buckets, points, 0).points
  return {
    value: total === null ? null : format(total),
    delta: total !== null && before !== null ? deltaOf(total, before) : null,
    spark: plotted.length >= MIN_SPARK_POINTS && plotted.some((v) => v > 0) ? plotted : undefined,
    hint:
      before !== null
        ? `previous ${filters.range}: ${format(before)}`
        : data.error.traffic
          ? 'usage history unavailable'
          : `last ${filters.range}, no earlier period kept`,
  }
}
const added = (a: number[], b: number[]): number[] => a.map((v, i) => v + (b[i] ?? 0))

const requests = computed(() => tile(data.totals.req, data.previous?.req, formatCompactCount))
const spend = computed(() => tile(data.totals.cost, data.previous?.cost, formatCostDisplay))
const tokens = computed(() =>
  tile(added(data.totals.tokin, data.totals.tokout), data.previous ? added(data.previous.tokin, data.previous.tokout) : undefined, formatCompactCount),
)
const errors = computed(() => {
  const e = data.errors
  if (!e) return { value: null, delta: null, hint: filters.window === 'month' ? 'kept for 30 days only' : 'not available' }
  const total = e.upstream + e.rejected
  const before = e.previous === null ? '' : ` · was ${formatCompactCount(e.previous)}`
  return {
    value: formatCompactCount(total),
    delta: e.previous === null ? null : deltaOf(total, e.previous),
    hint: `${formatCompactCount(e.upstream)} upstream · ${formatCompactCount(e.rejected)} rejected${before}`,
  }
})

const tiles = computed(() => [
  { label: 'Requests', goodWhen: 'none' as const, loading: trafficPending.value, ...requests.value },
  { label: 'Spend', goodWhen: 'down' as const, loading: trafficPending.value, ...spend.value },
  { label: 'Tokens', goodWhen: 'none' as const, loading: trafficPending.value, ...tokens.value },
  // No per-bucket error series is loaded, so this tile has no sparkline.
  { label: 'Errors & throttled', goodWhen: 'down' as const, loading: false, spark: undefined, ...errors.value },
])

// --- Traffic chart ----------------------------------------------------------

const traffic = computed(() => {
  const full = stackOrder(trafficSeries(data.topModelSeries, data.totals.req, filters.cmpSpec.requested ? (data.previous?.req ?? null) : null))
  const total = splitPartial(data.buckets, data.totals.req, 0)
  const labels = total.buckets.map((b) => formatBucketLabel(b, filters.window))
  if (total.soFar) labels[labels.length - 1] = 'so far'
  return {
    labels,
    // Every line is cut like the total, the previous period too, so that they stay aligned.
    lines: full.map((l) => ({ ...l, data: splitPartial(data.buckets, l.data, 0).points })),
    note: total.partial === null ? '' : partialNote(filters.window, formatCompactCount(total.partial)),
  }
})
const trafficState = computed(() => sectionState(data.trafficLoaded, data.error.traffic, traffic.value.lines.length === 0))

// --- Top lists --------------------------------------------------------------

const userColumns = wbColumns<RankRow>([
  { key: 'name', header: 'User', kind: 'text', sortable: false },
  { key: 'value', header: 'Requests', kind: 'number', sortable: false },
  { key: 'share', header: 'Share', kind: 'share', sortable: false, hideSm: true },
])
const modelColumns = wbColumns<RankRow>([
  { key: 'name', header: 'Model', kind: 'text', sortable: false },
  { key: 'value', header: 'Requests', kind: 'number', sortable: false },
  { key: 'share', header: 'Share', kind: 'share', sortable: false, hideSm: true },
])

function share(value: number, total: number): number | null {
  return total > 0 ? Math.min(1, value / total) : null
}

const topUsers = computed<RankRow[]>(() => {
  const total = sumPoints(data.totals.req)
  return rankTopUsers(data.topUserRows, 'req', TOP_USERS_RANK_LIMIT).map((r) => ({ id: r.id, name: r.id, value: r.value, share: share(r.value, total) }))
})
const topModels = computed<RankRow[]>(() => {
  const total = sumPoints(data.totals.req)
  return data.topModels.filter((m) => m.value > 0).map((m) => ({ id: m.id, name: m.id, value: m.value, share: share(m.value, total) }))
})
const usersState = computed(() => sectionState(data.usersLoaded, data.error.users, topUsers.value.length === 0))
const modelsState = computed(() => sectionState(data.trafficLoaded, data.error.traffic, topModels.value.length === 0))

// --- Lifecycle --------------------------------------------------------------

watch(
  () => [filters.range, filters.cmp],
  () => void data.refresh(),
)
onMounted(() => {
  events.startPolling()
  data.startPolling()
})
onUnmounted(() => {
  events.stopPolling()
  data.stopPolling()
})
</script>

<template>
  <PageShell title="Overview">
  <PageToolbar compare />
  <StateView
    :state="pageState"
    :updated-at="dashboard.lastUpdated"
    error-title="Could not load the overview"
    :error-message="dashboard.error"
    @retry="dashboard.refresh()"
  >
    <div v-if="overview" class="flex flex-col gap-6">
      <HealthStrip :items="attention" :providers="overview.providers" :redis="overview.redis" :events-source="eventsSource" />

      <StatGroup :columns="4" gap="sm" class="grid-cols-2" aria-label="Key metrics">
        <KpiTile
          v-for="t in tiles"
          :key="t.label"
          :label="t.label"
          class="panel overflow-hidden shadow-none max-sm:p-3 max-sm:[&_[data-slot=kpi-tile-value]]:text-2xl [&_[data-slot=kpi-tile-label]]:text-xs"
          :value="t.value"
          :loading="t.loading"
          :delta="t.delta?.text"
          :trend="t.delta?.trend"
          :good-when="t.goodWhen"
          :hint="t.hint"
        >
          <template #sparkline>
            <div class="-mx-4 mt-auto -mb-4 h-[32px] max-sm:-mx-3 max-sm:-mb-3">
              <Sparkline
                v-if="t.spark"
                :data="t.spark"
                tone="primary"
                variant="area"
                :width="240"
                :height="32"
                :label="`${t.label} trend`"
                preserveAspectRatio="none"
                class="block h-[32px] w-full [&_[data-slot=sparkline-line]]:[vector-effect:non-scaling-stroke]"
              />
            </div>
          </template>
        </KpiTile>
      </StatGroup>

      <section class="panel flex flex-col gap-2 p-4" aria-label="Traffic by model">
        <h2 class="m-0 text-sm font-semibold">Traffic by model</h2>
        <StateView
          :state="trafficState"
          skeleton="card"
          :min-height="CHART_HEIGHT"
          empty-title="No traffic in this range"
          :empty-description="LOOK_FURTHER"
          :error-message="data.error.traffic"
          @retry="data.refresh()"
        >
          <div data-wb-ignore-numeric>
            <LineChart
              :labels="traffic.labels"
              :series="traffic.lines"
              variant="area"
              stacked
              :height="CHART_HEIGHT"
              :value-formatter="formatCompactCount"
              label="Requests per bucket by model"
            />
          </div>
          <p v-if="traffic.note" class="text-muted-foreground m-0 text-xs">{{ traffic.note }}</p>
        </StateView>
      </section>

      <div class="grid grid-cols-1 items-start gap-6 lg:grid-cols-2">
        <section class="panel flex min-w-0 flex-col gap-2 p-4" aria-label="Top users">
          <div class="flex items-center justify-between gap-2">
            <h2 class="m-0 text-sm font-semibold">Top users</h2>
            <Button variant="ghost" size="sm" @click="nav.goTo('users', {}, { replace: false })">View all</Button>
          </div>
          <StateView
            :state="usersState"
            empty-title="No user traffic in this range"
            :empty-description="LOOK_FURTHER"
            :error-message="data.error.users"
            :retryable="data.usersLoaded || data.error.users !== ''"
            @retry="data.refresh()"
          >
            <WbTable
              class="wb-clip"
              :columns="userColumns"
              :rows="topUsers"
              row-key="id"
              label="Top users by requests"
              @row-activate="(row: RankRow) => openEntity('user', row.id)"
            >
              <template #cell-value="{ value }">{{ formatCompactCount(value as number) }}</template>
            </WbTable>
          </StateView>
        </section>
        <section class="panel flex min-w-0 flex-col gap-2 p-4" aria-label="Top models">
          <div class="flex items-center justify-between gap-2">
            <h2 class="m-0 text-sm font-semibold">Top models</h2>
            <Button variant="ghost" size="sm" @click="nav.goTo('models', {}, { replace: false })">View all</Button>
          </div>
          <StateView
            :state="modelsState"
            empty-title="No model traffic in this range"
            :empty-description="LOOK_FURTHER"
            :error-message="data.error.traffic"
            @retry="data.refresh()"
          >
            <WbTable
              class="wb-clip"
              :columns="modelColumns"
              :rows="topModels"
              row-key="id"
              label="Top models by requests"
              @row-activate="(row: RankRow) => openEntity('model', row.id)"
            >
              <template #cell-name="{ value }"><ModelName :id="value as string" /></template>
              <template #cell-value="{ value }">{{ formatCompactCount(value as number) }}</template>
            </WbTable>
          </StateView>
        </section>
      </div>
    </div>
  </StateView>
  </PageShell>
</template>
