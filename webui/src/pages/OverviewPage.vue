<script setup lang="ts">
import { Button, KpiTile, LineChart, StatGroup } from '@perfect-design/ui'
import { computed, onMounted, onUnmounted, watch } from 'vue'

import { useEntityLinks } from '@/composables/useEntityLinks'
import { deriveAttention } from '@/lib/attention'
import { formatBucketLabel, formatCompactCount, formatCostDisplay } from '@/lib/format'
import { loadState } from '@/lib/load-state'
import { deltaOf, stackOrder, sumPoints, trafficSeries } from '@/lib/overview-metrics'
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
  return {
    value: total === null ? null : format(total),
    delta: total !== null && before !== null ? deltaOf(total, before) : null,
    spark: points.length >= MIN_SPARK_POINTS && points.some((v) => v > 0) ? points : undefined,
    hint: before === null ? `last ${filters.range}, no earlier period kept` : `previous ${filters.range}: ${format(before)}`,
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
  const before = e.previous === null ? '' : ` · previous ${formatCompactCount(e.previous)}`
  return {
    value: formatCompactCount(total),
    delta: e.previous === null ? null : deltaOf(total, e.previous),
    hint: `${formatCompactCount(e.upstream)} upstream · ${formatCompactCount(e.rejected)} rejected${before}`,
  }
})

// --- Traffic chart ----------------------------------------------------------

const lines = computed(() => stackOrder(trafficSeries(data.topModelSeries, data.totals.req, filters.cmpSpec.requested ? (data.previous?.req ?? null) : null)))
const labels = computed(() => data.buckets.map((b) => formatBucketLabel(b, filters.window)))
const trafficState = computed(() => sectionState(data.trafficLoaded, data.error.traffic, lines.value.length === 0))

// --- Top lists --------------------------------------------------------------

const userColumns = wbColumns<RankRow>([
  { key: 'name', header: 'User', kind: 'text', sortable: false },
  { key: 'value', header: 'Requests', kind: 'number', sortable: false },
  { key: 'share', header: 'Share', kind: 'share', sortable: false },
])
const modelColumns = wbColumns<RankRow>([
  { key: 'name', header: 'Model', kind: 'text', sortable: false },
  { key: 'value', header: 'Requests', kind: 'number', sortable: false },
  { key: 'share', header: 'Share', kind: 'share', sortable: false },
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

      <StatGroup :columns="4" gap="sm" aria-label="Key metrics">
        <KpiTile
          label="Requests"
          size="compact"
          class="border-transparent shadow-none"
          :value="requests.value"
          :loading="trafficPending"
          :delta="requests.delta?.text"
          :trend="requests.delta?.trend"
          good-when="none"
          :sparkline="requests.spark"
          :hint="requests.hint"
        />
        <KpiTile
          label="Spend"
          size="compact"
          class="border-transparent shadow-none"
          :value="spend.value"
          :loading="trafficPending"
          :delta="spend.delta?.text"
          :trend="spend.delta?.trend"
          good-when="down"
          :sparkline="spend.spark"
          :hint="spend.hint"
        />
        <KpiTile
          label="Tokens"
          size="compact"
          class="border-transparent shadow-none"
          :value="tokens.value"
          :loading="trafficPending"
          :delta="tokens.delta?.text"
          :trend="tokens.delta?.trend"
          good-when="none"
          :sparkline="tokens.spark"
          :hint="tokens.hint"
        />
        <KpiTile
          label="Errors & throttled"
          size="compact"
          class="border-transparent shadow-none"
          :value="errors.value"
          :loading="false"
          :delta="errors.delta?.text"
          :trend="errors.delta?.trend"
          good-when="down"
          :hint="errors.hint"
        />
      </StatGroup>

      <section class="flex flex-col gap-2" aria-label="Traffic by model">
        <h2 class="m-0 text-sm font-semibold">Traffic by model</h2>
        <StateView
          :state="trafficState"
          empty-title="No traffic in this range"
          :error-message="data.error.traffic"
          @retry="data.refresh()"
        >
          <div data-wb-ignore-numeric>
            <LineChart
              :labels="labels"
              :series="lines"
              variant="area"
              stacked
              :height="240"
              :value-formatter="formatCompactCount"
              label="Requests per bucket by model"
            />
          </div>
        </StateView>
      </section>

      <div class="grid grid-cols-1 items-start gap-6 lg:grid-cols-2">
        <section class="flex min-w-0 flex-col gap-2" aria-label="Top users">
          <div class="flex items-center justify-between gap-2">
            <h2 class="m-0 text-sm font-semibold">Top users</h2>
            <Button variant="ghost" size="sm" @click="nav.goTo('users', {}, { replace: false })">View all</Button>
          </div>
          <StateView
            :state="usersState"
            empty-title="No user traffic in this range"
            :error-message="data.error.users"
            :retryable="data.usersLoaded || data.error.users !== ''"
            @retry="data.refresh()"
          >
            <WbTable
              class="wb-hide-share-sm wb-clip"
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
        <section class="flex min-w-0 flex-col gap-2" aria-label="Top models">
          <div class="flex items-center justify-between gap-2">
            <h2 class="m-0 text-sm font-semibold">Top models</h2>
            <Button variant="ghost" size="sm" @click="nav.goTo('models', {}, { replace: false })">View all</Button>
          </div>
          <StateView
            :state="modelsState"
            empty-title="No model traffic in this range"
            :error-message="data.error.traffic"
            @retry="data.refresh()"
          >
            <WbTable
              class="wb-hide-share-sm wb-clip"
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
