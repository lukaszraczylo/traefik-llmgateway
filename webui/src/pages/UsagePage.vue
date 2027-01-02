<script setup lang="ts">
import { Button, KpiTile, LineChart, NativeSelect, Pagination } from '@perfect-design/ui'
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'

import { useEntityLinks } from '@/composables/useEntityLinks'
import { useNow } from '@/composables/useNow'
import { budgetLineVisible, cumulative, runOutDate } from '@/lib/burndown'
import { cacheSavingsStatus } from '@/lib/cache-savings'
import { thinLabels } from '@/lib/chart-labels'
import { costComparisons, freeRows } from '@/lib/cost-avoided'
import { downloadText } from '@/lib/download'
import { isStoreDown } from '@/lib/usage-store'
import type { DownloadOutcome } from '@/lib/download'
import { headroom, monthProgress, NOT_ENOUGH_DATA, projectMonthEnd } from '@/lib/forecast'
import { formatBucketLabel, formatCompactCount, formatCostAxis, formatCostDisplay, formatShortDate } from '@/lib/format'
import { loadState } from '@/lib/load-state'
import { pageWindow } from '@/lib/paging'
import { createVisibilityPoller } from '@/lib/polling'
import type { VisibilityPoller } from '@/lib/polling'
import { deltaOf, PREVIOUS_TONE, rankTones, stackOrder, sumPoints } from '@/lib/overview-metrics'
import type { ChartLine } from '@/lib/overview-metrics'
import { parseScope, scopeBudgetLimits, scopeId, scopeMtdMicros } from '@/lib/scope'
import { partialNote, seriesToStacked, splitPartial } from '@/lib/series'
import { breakdownCsv } from '@/lib/usage-csv'
import { formatHitRate, promptCacheHitRate, promptCacheSavedMicros } from '@/lib/prompt-cache'
import { wbColumns } from '@/lib/wb-columns'
import { useCatalogStore } from '@/stores/catalog'
import { useDashboardStore } from '@/stores/dashboard'
import { useFiltersStore } from '@/stores/filters'
import { useNavStore } from '@/stores/nav'
import { isSpendMetric, SPEND_METRIC_LABEL, SPEND_METRICS, useSpendStore } from '@/stores/spend'
import { USERS_RANGE_TOO_LARGE, useUsageUsersStore } from '@/stores/usage-users'
import type { HistoryMetric } from '@/types/api'
import ModelName from '@/widgets/ModelName.vue'
import ShareCell from '@/widgets/ShareCell.vue'
import PageShell from '@/widgets/PageShell.vue'
import PageToolbar from '@/widgets/PageToolbar.vue'
import StateView from '@/widgets/StateView.vue'
import type { ViewState } from '@/widgets/StateView.vue'
import WbTable from '@/widgets/WbTable.vue'

const BREAKDOWNS = ['model', 'group', 'user'] as const
type Breakdown = (typeof BREAKDOWNS)[number]
const BREAKDOWN_LABEL: Record<Breakdown, string> = { model: 'Model', group: 'Group', user: 'User' }
const BREAKDOWN_ENTITY: Record<Breakdown, 'model' | 'group' | 'user'> = { model: 'model', group: 'group', user: 'user' }
const CHART_TOP = 5
const TABLE_PAGE_SIZE = 10
const USERS_POLL_MS = 60_000
const FEEDBACK_MS = 2500
const EARLY_DAYS = 3
const LONGER_RANGE = 'Choose a longer range to look further back.'
// A KPI tile inside a shared panel: no box of its own, and a smaller figure on phones.
const TILE = 'rounded-none border-0 bg-transparent shadow-none max-sm:[&_[data-slot=kpi-tile-value]]:text-2xl'
const TILE_ROW = 'panel grid grid-cols-2 max-sm:[&>*:nth-child(even)]:border-l max-sm:[&>*:nth-child(n+3)]:border-t sm:auto-cols-fr sm:grid-flow-col sm:grid-cols-none sm:[&>*+*]:border-l'
const DETAIL_NOTICE = 'Per-model tokens and cost are not available for this range: the server limits detail to shorter ranges.'

const nav = useNavStore()
const filters = useFiltersStore()
const dashboard = useDashboardStore()
const storeDown = computed(() => isStoreDown(dashboard.usage))
const catalog = useCatalogStore()
const spend = useSpendStore()
const users = useUsageUsersStore()
const { openEntity } = useEntityLinks()
const { now, start: startClock, stop: stopClock } = useNow()

// --- Page params (hash): by, metric ------------------------------------

const by = computed<Breakdown>(() => (BREAKDOWNS as readonly string[]).includes(nav.params.by ?? '') ? (nav.params.by as Breakdown) : 'model')
const metric = computed<HistoryMetric>(() => (nav.params.metric && isSpendMetric(nav.params.metric) ? nav.params.metric : 'cost'))

function updateParams(next: Partial<{ by: Breakdown; metric: HistoryMetric }>): void {
  const merged = { by: next.by ?? by.value, metric: next.metric ?? metric.value }
  const params: Record<string, string> = {}
  if (merged.by !== 'model') params.by = merged.by
  if (merged.metric !== 'cost') params.metric = merged.metric
  nav.goTo('usage', params)
}

const savings = computed(() => nav.params.view === 'savings')
const TABS = [...SPEND_METRICS.map((m) => ({ value: m as string, label: SPEND_METRIC_LABEL[m] })), { value: 'savings', label: 'Savings' }]
function onTab(v: string): void {
  if (v !== 'savings') return onMetric(v)
  nav.goTo('usage', { ...nav.params, view: 'savings' })
}
const byOptions = BREAKDOWNS.map((b) => ({ value: b, label: `By ${BREAKDOWN_LABEL[b].toLowerCase()}` }))

function onMetric(v: string): void {
  if (isSpendMetric(v)) updateParams({ metric: v })
}
function onBy(v: string): void {
  if ((BREAKDOWNS as readonly string[]).includes(v)) updateParams({ by: v as Breakdown })
}

// --- Data wiring -------------------------------------------------------------

const userMode = computed(() => by.value === 'user' && filters.scope === 'all')
let usersPoller: VisibilityPoller | undefined

function syncStore(): void {
  spend.setSelection({ by: by.value === 'group' ? 'group' : 'model', metric: metric.value, drill: '' })
  if (by.value === 'user') void users.refresh(metric.value)
}

watch([by, metric], syncStore)
watch(
  () => [filters.range, filters.cmp, filters.scope],
  () => {
    void spend.refresh()
    if (by.value === 'user') void users.refresh(metric.value)
  },
)

onMounted(() => {
  spend.$patch({ by: by.value === 'group' ? 'group' : 'model', metric: metric.value, drill: '' })
  void catalog.ensureLoaded()
  spend.startPolling()
  startClock()
  if (by.value === 'user') void users.refresh(metric.value)
  usersPoller = createVisibilityPoller({ intervalMs: USERS_POLL_MS, tick: () => (by.value === 'user' ? users.refresh(metric.value) : undefined) })
  usersPoller.start()
})
onUnmounted(() => {
  spend.stopPolling()
  usersPoller?.stop()
  stopClock()
})

// --- Formatting -------------------------------------------------------------

const fmt = computed<(n: number) => string>(() => (metric.value === 'cost' ? formatCostDisplay : formatCompactCount))
const fmtValue = (v: unknown): string => (typeof v === 'number' && Number.isFinite(v) ? fmt.value(v) : '—')

// --- Chart -----------------------------------------------------------------

// The range ends now, so its last bucket is still filling: plots leave it out, totals keep it.
const plot = computed(() => splitPartial(spend.buckets, spend.totalPoints, 0))
const labels = computed(() => {
  const out = splitPartial(spend.buckets, spend.buckets, 0).buckets.map((b) => formatBucketLabel(b, filters.window))
  return plot.value.soFar ? [...out.slice(0, -1), 'so far'] : out
})
const plotNote = computed(() => (plot.value.partial === null ? '' : partialNote(filters.window, fmt.value(plot.value.partial))))

function addPoints(a: number[] | null, b: number[] | null): number[] | null {
  if (!a) return b
  if (!b) return a
  return a.map((v, i) => v + (b[i] ?? 0))
}

const lines = computed<ChartLine[]>(() => {
  const src = userMode.value ? { series: users.series, other: users.otherPoints } : { series: spend.breakdown, other: spend.otherPoints }
  const stacked = seriesToStacked(src.series, CHART_TOP)
  const out: ChartLine[] = stacked.series.map((s) => ({ name: scopeId(s.scope), data: s.points }))
  const rest = addPoints(stacked.other, src.other)
  if (rest?.some((v) => v > 0)) out.push({ name: 'Other', data: rest, tone: 'muted' })
  // A series without a value only adds a legend entry.
  const used = out.filter((l) => l.data.some((v) => v > 0))
  if (used.length === 0) return []
  if (spend.comparisonPoints) used.push({ name: 'Previous period', data: spend.comparisonPoints, tone: PREVIOUS_TONE, stack: false })
  return rankTones(stackOrder(used))
})
const plotLines = computed(() => lines.value.map((l) => ({ ...l, data: splitPartial([], l.data, 0).points })))

// A failed ranking stops the breakdown before it starts, so it leaves no error of its own.
const chartError = computed(() => spend.breakdownError || (spend.breakdownNeedsRanking() && spend.buckets.length === 0 ? spend.rankingError : ''))
const chartState = computed<ViewState>(() => {
  const s = loadState({ loading: spend.loading, hasData: spend.buckets.length > 0, error: chartError.value })
  if (s === 'ready') return lines.value.some((l) => l.data.some((v) => v > 0)) ? 'ready' : 'empty'
  return s === 'skeleton' ? 'loading' : s
})

const totalInRange = computed(() => sumPoints(spend.totalPoints))
const previousTotal = computed(() => (spend.comparisonPoints ? sumPoints(spend.comparisonPoints) : null))
const rangeDelta = computed(() => deltaOf(totalInRange.value, previousTotal.value))
const sparkline = computed(() => (plot.value.points.length >= 2 && plot.value.points.some((v) => v > 0) ? plot.value.points : undefined))
const totalReady = computed(() => spend.buckets.length > 0)

const scopeNote = computed(() => (filters.scope === 'all' ? '' : `Chart shows ${filters.scope} directly; clear the scope filter to break it down by ${by.value}.`))
const compareNote = computed(() => (filters.cmpSpec.requested ? spend.comparisonUnavailableReason : null))

// --- Breakdown table -------------------------------------------------------

interface BreakdownRow {
  id: string
  name: string
  value: number
  share: number | null
  /** Set for a zero-valued model row with detail: what to show instead of a zero cost. */
  zeroText: string | null
  /** Prompt-cache hit rate; null when unknown or not a model row. */
  cacheRate: number | null
}

const sourceRows = computed<{ id: string; value: number; free?: boolean; cacheRate?: number | null }[]>(() => {
  if (by.value === 'model') return spend.modelRanking.map((m) => ({ id: m.id, value: m.value, free: m.free, cacheRate: promptCacheHitRate(m) }))
  if (by.value === 'group') return spend.drilldownRows.map((r) => ({ id: r.id, value: r.values[metric.value] ?? 0 }))
  return users.rows
})

function zeroText(r: { value: number; free?: boolean }): string | null {
  if (by.value !== 'model' || !spend.detailAvailable || r.value !== 0) return null
  return r.free && metric.value === 'cost' ? 'free' : '—'
}

const tableRows = computed<BreakdownRow[]>(() => {
  const rows = sourceRows.value.filter((r) => r.value > 0 || by.value === 'model').sort((a, b) => b.value - a.value)
  const sum = rows.reduce((acc, r) => acc + r.value, 0)
  const total = filters.scope === 'all' && totalInRange.value > 0 ? totalInRange.value : sum
  return rows.map((r) => ({ id: r.id, name: r.id, value: r.value, share: total > 0 ? Math.min(1, r.value / total) : null, zeroText: zeroText(r), cacheRate: r.cacheRate ?? null }))
})

// Zero-value models fold away unless they are all there is.
const showZero = ref(false)
const zeroCount = computed(() => {
  const n = by.value === 'model' ? tableRows.value.filter((r) => r.value === 0).length : 0
  return n < tableRows.value.length ? n : 0
})
const listedRows = computed(() => (zeroCount.value === 0 || showZero.value ? tableRows.value : tableRows.value.filter((r) => r.value > 0)))
const zeroLabel = computed(() => `${showZero.value ? 'Hide' : 'Show'} ${zeroCount.value.toLocaleString('en-US')} with no ${metric.value === 'cost' ? 'cost' : 'usage'}`)

const showCacheColumn = computed(() => by.value === 'model' && spend.detailAvailable && tableRows.value.some((r) => (r.cacheRate ?? 0) > 0))
const columns = computed(() =>
  wbColumns<BreakdownRow>([
    { key: 'name', header: BREAKDOWN_LABEL[by.value], kind: 'text', sortable: false },
    { key: 'value', header: SPEND_METRIC_LABEL[metric.value], kind: 'number', sortable: false },
    { key: 'share', header: 'Share', kind: 'share', sortable: false, hideSm: true },
    ...(showCacheColumn.value ? [{ key: 'cacheRate', header: 'Prompt cache', kind: 'number' as const, sortable: false, hideSm: true }] : []),
  ]),
)

const tablePage = ref(1)
const tableWindow = computed(() => pageWindow(listedRows.value.length, TABLE_PAGE_SIZE, tablePage.value - 1))
const pagedRows = computed(() => listedRows.value.slice(tableWindow.value.from, tableWindow.value.to))
watch([by, metric, () => filters.range, () => filters.scope], () => {
  tablePage.value = 1
  showZero.value = false
})

const tableError = computed(() => {
  if (by.value === 'model') return spend.rankingError
  if (by.value === 'group') return spend.drilldownError
  return users.error
})
const tableState = computed<ViewState>(() => {
  const loading = by.value === 'model' ? spend.loading : by.value === 'group' ? spend.drilldownLoading : !users.loaded
  const hasData = by.value === 'user' ? users.loaded : by.value === 'group' ? spend.drilldownLoaded : spend.modelRanking.length > 0 || (spend.rankingError === '' && !spend.loading)
  const s = loadState({ loading, hasData, error: tableError.value })
  if (s === 'ready') return tableRows.value.length === 0 ? 'empty' : 'ready'
  return s === 'skeleton' ? 'loading' : s
})
const tableRetryable = computed(() => tableError.value !== USERS_RANGE_TOO_LARGE)

function retryTable(): void {
  if (by.value === 'user') void users.refresh(metric.value)
  else void spend.refresh()
}

// --- Burn-down + forecast --------------------------------------------------

const forecastAvailable = computed(() => {
  const parsed = parseScope(filters.scope)
  return !parsed || parsed.kind === 'group' || parsed.kind === 'user'
})
const mtdMicros = computed(() => scopeMtdMicros(filters.scope, dashboard.usage))
const limits = computed(() => scopeBudgetLimits(filters.scope, dashboard.overview?.groups ?? [], dashboard.usage?.users ?? []))
const projected = computed(() => projectMonthEnd(mtdMicros.value, monthProgress(now.value)))
const room = computed(() => headroom(projected.value, limits.value?.costPerMonthUSD))
const monthDays = computed(() => now.value.getUTCDate())
const earlyEstimate = computed(() => forecastAvailable.value && projected.value !== null && monthDays.value < EARLY_DAYS)
const projectionHint = computed(() => {
  const limit = room.value.limitMicros !== null ? `limit ${formatCostDisplay(room.value.limitMicros)}` : 'no limit configured'
  if (!forecastAvailable.value || projected.value === null) return limit
  const basis = `from ${monthDays.value} ${monthDays.value === 1 ? 'day' : 'days'} of this month`
  return [basis, ...(earlyEstimate.value ? ['early estimate'] : []), limit].join(' · ')
})

const burnLabels = computed(() => thinLabels(spend.burndownBuckets.map((b) => formatBucketLabel(b, 'day'))))
const burnSpent = computed(() => cumulative(spend.burndownPoints))
const burnTotal = computed(() => burnSpent.value.at(-1) ?? 0)
const burnLines = computed<ChartLine[]>(() => {
  if (burnSpent.value.length === 0) return []
  const out: ChartLine[] = [{ name: 'Spent (MTD)', data: burnSpent.value, tone: 'primary' }]
  const budget = spend.burndownBudgetMicros
  if (budget !== null && budgetLineVisible(burnTotal.value, budget)) out.push({ name: 'Budget', data: burnSpent.value.map(() => budget), tone: 'danger' })
  return out
})
const runOut = computed(() => (spend.burndownBudgetMicros === null ? null : runOutDate(burnTotal.value, spend.burndownBudgetMicros, now.value)))
const burnState = computed<ViewState>(() => {
  const s = loadState({ loading: spend.burndownLoading, hasData: spend.burndownBuckets.length > 0, error: spend.burndownError })
  if (s === 'skeleton') return 'loading'
  // All-zero spend draws an axis that reads "$0" from bottom to top.
  return s === 'ready' && burnTotal.value === 0 ? 'empty' : s
})

// --- Cost avoided -----------------------------------------------------------

const cacheSavings = computed(() => cacheSavingsStatus(filters.window))
const cacheEnabled = computed(() => dashboard.overview?.features.cacheStats ?? false)
const freeUsage = computed(() => freeRows(spend.modelRanking))
const freeTokens = computed(() => ({
  in: freeUsage.value.reduce((acc, r) => acc + r.tokensIn, 0),
  out: freeUsage.value.reduce((acc, r) => acc + r.tokensOut, 0),
}))
const comparisons = computed(() => costComparisons(freeUsage.value, catalog.modelsById))
const rateText = (inP: number | null, outP: number | null): string => (inP === null || outP === null ? 'n/a' : `$${inP} / $${outP} per 1M`)
const promptCacheSaved = computed(() => promptCacheSavedMicros(spend.modelRanking))
const cacheSavedMicros = computed(() => spend.modelRanking.reduce((acc, m) => acc + (m.cacheSavedMicroUsd ?? 0), 0))
const avoidedState = computed<ViewState>(() => {
  if (spend.rankingError && spend.modelRanking.length === 0) return 'error'
  return spend.modelRanking.length === 0 && spend.loading ? 'loading' : 'ready'
})

// --- CSV export ---------------------------------------------------------------

const feedback = ref<DownloadOutcome | null>(null)
const FEEDBACK_LABEL: Record<DownloadOutcome, string> = { downloaded: 'Downloaded', copied: 'Copied', selected: 'Selected', failed: 'Export failed' }
let feedbackTimer: ReturnType<typeof setTimeout> | undefined

function buildCsv(): string {
  return breakdownCsv(by.value, metric.value, tableRows.value)
}

async function exportCsv(): Promise<void> {
  feedback.value = await downloadText(`usage-${by.value}.csv`, buildCsv())
  if (feedbackTimer !== undefined) clearTimeout(feedbackTimer)
  feedbackTimer = setTimeout(() => (feedback.value = null), FEEDBACK_MS)
}
onUnmounted(() => {
  if (feedbackTimer !== undefined) clearTimeout(feedbackTimer)
})

const rangeLabel = computed(() => `last ${filters.range}`)
const money = (micros: number | null): string | null => (micros === null ? null : formatCostDisplay(micros))
</script>

<template>
  <PageShell title="Usage & spend" :tabs="TABS" :tab="savings ? 'savings' : metric" @pick="onTab">
    <template #actions>
      <Button variant="outline" size="sm" @click="exportCsv">{{ feedback ? FEEDBACK_LABEL[feedback] : 'Export CSV' }}</Button>
    </template>
    <PageToolbar :compare="!savings" scope>
      <NativeSelect v-if="!savings" class="w-auto" :model-value="by" :options="byOptions" size="sm" aria-label="Break down by" @update:model-value="onBy" />
    </PageToolbar>

    <template v-if="!savings">
    <div :class="TILE_ROW" role="group" aria-label="Spend summary">
      <KpiTile
        :class="TILE"
        :label="`${SPEND_METRIC_LABEL[metric]} in range`"
        :value="totalReady ? fmt(totalInRange) : null"
        :loading="!totalReady && !chartError"
        :delta="rangeDelta?.text"
        :trend="rangeDelta?.trend"
        :good-when="metric === 'cost' ? 'down' : 'none'"
        :sparkline="sparkline"
        :hint="chartError ? 'usage history unavailable' : rangeLabel"
      />
      <KpiTile
        :class="TILE"
        label="Month to date"
        :value="forecastAvailable && dashboard.usage && !storeDown ? money(mtdMicros) : null"
        :loading="forecastAvailable && !dashboard.usage"
        good-when="down"
        :hint="storeDown ? 'usage store unavailable' : forecastAvailable ? 'UTC calendar month' : 'no budget for a provider scope'"
      />
      <KpiTile
        :class="[TILE, earlyEstimate ? '[&_[data-slot=kpi-tile-value]]:text-muted-foreground' : '', spend.burndownBudgetMicros === null ? 'max-sm:col-span-2' : '']"
        label="Projected month-end"
        :value="forecastAvailable && dashboard.usage && !storeDown ? (projected === null ? NOT_ENOUGH_DATA : money(projected)) : null"
        :loading="forecastAvailable && !dashboard.usage"
        :tone="room.willExceed ? 'danger' : undefined"
        good-when="down"
        :hint="storeDown ? 'usage store unavailable' : projectionHint"
      />
      <KpiTile
        v-if="spend.burndownBudgetMicros !== null"
        :class="TILE"
        label="Budget run-out"
        :value="runOut === null ? NOT_ENOUGH_DATA : formatShortDate(runOut)"
        :loading="spend.burndownLoading && spend.burndownBuckets.length === 0"
        :tone="runOut !== null && spend.burndownBudgetMicros !== null && burnTotal >= spend.burndownBudgetMicros ? 'danger' : undefined"
        good-when="none"
        :hint="`budget ${formatCostDisplay(spend.burndownBudgetMicros)}`"
      />
    </div>

    <p v-if="scopeNote" class="text-muted-foreground m-0 text-sm">{{ scopeNote }}</p>
    <p v-if="compareNote" class="text-muted-foreground m-0 text-sm">{{ compareNote }}</p>

    <div class="panel">
      <section class="flex flex-col gap-2 p-4" :aria-label="`${SPEND_METRIC_LABEL[metric]} over time`">
        <h2 class="m-0 text-sm font-semibold">{{ SPEND_METRIC_LABEL[metric] }} over time</h2>
        <StateView :state="chartState" skeleton="card" :min-height="240" empty-title="No usage in this range" :empty-description="LONGER_RANGE" :error-message="chartError" @retry="spend.refresh()">
          <!-- The stack draws the largest series last; the legend reads largest first. -->
          <div data-wb-ignore-numeric class="[&_[data-slot=line-chart-legend]]:flex-row-reverse [&_[data-slot=line-chart-legend]]:flex-wrap-reverse [&_[data-slot=line-chart-legend]]:justify-end">
            <LineChart
              :labels="labels"
              :series="plotLines"
              variant="area"
              stacked
              :height="240"
              :value-formatter="metric === 'cost' ? formatCostAxis : formatCompactCount"
              :label="`${SPEND_METRIC_LABEL[metric]} per bucket by ${by}`"
            />
          </div>
          <p v-if="plotNote" class="text-muted-foreground m-0 text-xs" data-testid="partial-note">{{ plotNote }}</p>
        </StateView>
      </section>

      <section class="flex flex-col gap-2 border-t p-4" :aria-label="`By ${BREAKDOWN_LABEL[by].toLowerCase()}`">
        <h2 class="m-0 text-sm font-semibold">By {{ BREAKDOWN_LABEL[by].toLowerCase() }}</h2>
        <StateView
          :state="tableState"
          :empty-title="`No ${by} usage in this range`"
          :empty-description="LONGER_RANGE"
          :error-message="tableError"
          :retryable="tableRetryable"
          @retry="retryTable"
        >
          <WbTable
            :columns="columns"
            :rows="pagedRows"
            row-key="id"
            :label="`${SPEND_METRIC_LABEL[metric]} by ${by}`"
            @row-activate="(row: BreakdownRow) => openEntity(BREAKDOWN_ENTITY[by], row.id)"
          >
            <template #cell-name="{ value }">
              <ModelName v-if="by === 'model'" :id="value as string" />
              <template v-else>{{ value }}</template>
            </template>
            <template #cell-value="{ value, row }">{{ (row as BreakdownRow).zeroText ?? fmtValue(value) }}</template>
            <template #cell-cacheRate="{ value }">
              <span class="tabular-nums" :class="value ? '' : 'text-muted-foreground'">{{ formatHitRate(value as number | null) }}</span>
            </template>
            <template #cell-share="{ value, row }">
              <ShareCell v-if="!(row as BreakdownRow).zeroText" :value="value as number" />
              <span v-else aria-hidden="true" />
            </template>
          </WbTable>
          <div v-if="zeroCount > 0 || listedRows.length > TABLE_PAGE_SIZE" class="flex flex-wrap items-center justify-between gap-2">
            <Button v-if="zeroCount > 0" variant="ghost" size="sm" :aria-expanded="showZero" @click="showZero = !showZero; tablePage = 1">{{ zeroLabel }}</Button>
            <template v-if="listedRows.length > TABLE_PAGE_SIZE">
              <span class="text-muted-foreground text-xs">{{ listedRows.length.toLocaleString('en-US') }} rows</span>
              <Pagination v-model:page="tablePage" :total="listedRows.length" :page-size="TABLE_PAGE_SIZE" variant="compact" size="sm" />
            </template>
          </div>
        </StateView>
      </section>
    </div>
    <section v-if="spend.burndownAvailable && spend.burndownBudgetMicros !== null" class="panel flex flex-col gap-2 p-4" aria-label="Burn-down">
      <h2 class="m-0 text-sm font-semibold">Burn-down</h2>
      <StateView :state="burnState" skeleton="card" :min-height="160" empty-title="No spend this month" :error-message="spend.burndownError" @retry="spend.fetchBurndown()">
        <div data-wb-ignore-numeric>
          <LineChart
            :labels="burnLabels"
            :series="burnLines"
            variant="line"
            :height="160"
            :value-formatter="formatCostAxis"
            label="Cumulative spend this month against the budget"
          />
        </div>
      </StateView>
    </section>
    </template>

    <section v-else class="flex max-w-2xl flex-col gap-3" aria-label="Cost avoided">
      <h2 class="m-0 text-sm font-semibold">Cost avoided</h2>
      <StateView :state="avoidedState" :error-message="spend.rankingError" @retry="spend.refresh()">
        <div v-if="cacheEnabled || spend.detailAvailable" :class="TILE_ROW" role="group" aria-label="Savings">
          <KpiTile
            v-if="cacheEnabled"
            :class="TILE"
            label="Cache savings"
            :value="spend.detailAvailable && cacheSavings.available ? formatCostDisplay(cacheSavedMicros) : 'n/a'"
            good-when="none"
            :hint="cacheSavings.note ?? rangeLabel"
          />
          <KpiTile
            v-if="spend.detailAvailable"
            :class="TILE"
            label="Prompt-cache savings"
            :value="formatCostDisplay(promptCacheSaved)"
            good-when="none"
            hint="Paid providers: cached input vs full price"
          />
        </div>
        <div v-if="spend.detailAvailable" class="panel flex flex-col gap-1 p-4" data-wb-ignore-numeric>
          <p class="text-muted-foreground m-0 text-xs">
            Free-tier traffic: <span class="tabular-nums">{{ formatCompactCount(freeTokens.in) }}</span> in ·
            <span class="tabular-nums">{{ formatCompactCount(freeTokens.out) }}</span> out. Cost at:
          </p>
          <ul class="m-0 flex list-none flex-col p-0" aria-label="Cost avoided by reference model">
            <li
              v-for="c in comparisons"
              :key="c.id"
              class="border-border grid grid-cols-[minmax(0,1fr)_auto] items-baseline gap-x-3 border-t py-2 first:border-t-0"
            >
              <span class="min-w-0 truncate text-sm"><ModelName :id="c.id" /></span>
              <span class="text-right text-sm font-medium tabular-nums">{{ money(c.avoidedMicros) ?? 'n/a' }}</span>
              <span class="text-muted-foreground text-xs" :title="c.priceLabel">{{ c.priceLabel }}</span>
              <span class="text-muted-foreground text-right text-xs tabular-nums">{{ rateText(c.inPerMTok, c.outPerMTok) }}</span>
            </li>
          </ul>
        </div>
        <p v-if="!spend.detailAvailable" class="text-muted-foreground m-0 text-xs">{{ DETAIL_NOTICE }}</p>
      </StateView>
    </section>
  </PageShell>
</template>
