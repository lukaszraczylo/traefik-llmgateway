<script setup lang="ts">
import { Button, LineChart, StatusDot } from '@perfect-design/ui'
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'

import { useEntityLinks } from '@/composables/useEntityLinks'
import { useNow } from '@/composables/useNow'
import { thinLabels } from '@/lib/chart-labels'
import { formatBucketLabel, formatCompactCount, formatLatencyMs, formatPercentValue, formatUntil } from '@/lib/format'
import { loadState } from '@/lib/load-state'
import { breakerRows, ratePercentSeries } from '@/lib/provider-rate'
import type { BreakerRow } from '@/lib/provider-rate'
import { scopeId } from '@/lib/scope'
import { useDashboardStore } from '@/stores/dashboard'
import { useFiltersStore } from '@/stores/filters'
import { useNavStore } from '@/stores/nav'
import { hourOrDayWindow, useReliabilityStore } from '@/stores/reliability'
import type { CountSeries } from '@/stores/reliability'
import PageShell from '@/widgets/PageShell.vue'
import PageToolbar from '@/widgets/PageToolbar.vue'
import StateView from '@/widgets/StateView.vue'
import type { ViewState } from '@/widgets/StateView.vue'

const MAX_AXIS_LABELS = 6

const dashboard = useDashboardStore()
const filters = useFiltersStore()
const nav = useNavStore()
const { openEntity } = useEntityLinks()
const reliability = useReliabilityStore()
const { now, start: startClock, stop: stopClock } = useNow()

const overview = computed(() => dashboard.overview)
const providers = computed(() => overview.value?.providers ?? [])
const latencyEnabled = computed(() => overview.value?.features.latencyStats ?? false)

const clampedNote = computed(() =>
  filters.window === 'month' ? `Reliability data is kept for 30 days. Showing the last 30 days, not ${filters.range}.` : null,
)

// --- Provider picker --------------------------------------------------------

function total(series: CountSeries | undefined): number {
  return series ? series.points.reduce((a, b) => a + b, 0) : 0
}

const defaultProvider = computed<string>(() => {
  const busiest = [...reliability.attempts].sort((a, b) => total(b) - total(a))[0]
  if (busiest && total(busiest) > 0) return scopeId(busiest.scope)
  const open = breakerRows(overview.value).find((r) => r.state !== 'closed')
  return open ? open.provider : (providers.value[0]?.name ?? '')
})
const selected = computed<string>(() => {
  const asked = nav.params.provider
  return asked && providers.value.some((p) => p.name === asked) ? asked : defaultProvider.value
})

function pick(name: string): void {
  nav.goTo('reliability', { ...nav.params, provider: name })
}

// --- Charts -----------------------------------------------------------------

const bucketLabels = computed(() => thinLabels(reliability.buckets.map((b) => formatBucketLabel(b, reliability.windowUsed)), MAX_AXIS_LABELS))
const perfLabels = computed(() =>
  thinLabels(reliability.providerPerfBuckets.map((b) => formatBucketLabel(b, reliability.providerPerfWindowUsed)), MAX_AXIS_LABELS),
)

function pointsFor(series: CountSeries[], provider: string): number[] {
  const hit = series.find((s) => scopeId(s.scope) === provider)
  return hit ? hit.points : reliability.buckets.map(() => 0)
}

const selectedAttempts = computed(() => pointsFor(reliability.attempts, selected.value))
const attemptsTotal = computed(() => selectedAttempts.value.reduce((a, b) => a + b, 0))
const toGaps = (v: (number | null)[]): number[] => v.map((x) => x ?? Number.NaN)
const activityLines = computed(() => {
  const rate = (series: CountSeries[]) => toGaps(ratePercentSeries(pointsFor(series, selected.value), selectedAttempts.value))
  return [
    { name: 'Failures', data: rate(reliability.failures), tone: 'danger' as const },
    { name: 'Timeouts', data: rate(reliability.timeouts), tone: 'warning' as const },
    { name: 'Failovers', data: rate(reliability.failovers), tone: 'info' as const },
  ]
})
const ttfbLines = computed(() => [
  { name: 'TTFB p50', data: reliability.providerPerfPoints.map((p) => p.ttfbP50Ms ?? Number.NaN), tone: 'primary' as const },
  { name: 'TTFB p95', data: reliability.providerPerfPoints.map((p) => p.ttfbP95Ms ?? Number.NaN), tone: 'warning' as const },
])
const rejectionLines = computed(() => [
  { name: '429 rate limited', data: reliability.rejections, tone: 'danger' as const },
  { name: '402 unpriced', data: reliability.unpriced, tone: 'warning' as const },
])


const seriesState = computed<ViewState>(() => {
  if (providers.value.length === 0 && overview.value !== null) return 'empty'
  const s = loadState({ loading: reliability.loading || reliability.lastUpdated === null, hasData: reliability.lastUpdated !== null, error: reliability.error })
  return s === 'skeleton' ? 'loading' : s === 'error' ? 'error' : 'ready'
})
const activityState = computed<ViewState>(() => (seriesState.value === 'ready' && attemptsTotal.value === 0 ? 'empty' : seriesState.value))
const rejectionState = computed<ViewState>(() =>
  seriesState.value === 'ready' && rejectionLines.value.every((l) => l.data.every((v) => v === 0)) ? 'empty' : seriesState.value,
)
const ttfbState = computed<ViewState>(() => {
  if (!latencyEnabled.value) return 'empty'
  if (reliability.providerPerfError) return 'error'
  if (reliability.providerPerfLoadedFor !== selected.value) return 'loading'
  return ttfbLines.value.every((l) => l.data.every((v) => Number.isNaN(v))) ? 'empty' : 'ready'
})

// --- Provider list -------------------------------------------------------------

const STATE_TONE = { closed: 'success', open: 'danger', 'half-open': 'warning', degraded: 'warning' } as const

interface ProviderRow extends BreakerRow {
  status: keyof typeof STATE_TONE
  until: string
  attempts: number
}

// Worst first (breakerRows' order).
const rows = computed<ProviderRow[]>(() => {
  void now.value
  return breakerRows(overview.value).map((r) => ({
    ...r,
    status: r.degraded ? 'degraded' : r.state,
    until: r.state === 'open' ? formatUntil(r.openUntil) || 'due' : '',
    attempts: total(reliability.attempts.find((s) => scopeId(s.scope) === r.provider)),
  }))
})
const troubled = computed(() => rows.value.filter((r) => r.status !== 'closed'))
const showAll = ref(false)
// With nothing wrong the list is only a picker, so it shows every provider.
const listed = computed(() =>
  showAll.value || troubled.value.length === 0 ? rows.value : rows.value.filter((r) => r.status !== 'closed' || r.provider === selected.value),
)
const hidden = computed(() => rows.value.length - listed.value.length)
const listState = computed<ViewState>(() => (overview.value === null ? 'loading' : rows.value.length === 0 ? 'empty' : 'ready'))
const summary = computed(() => `${rows.value.filter((r) => r.state !== 'closed').length} open · ${rows.value.filter((r) => r.degraded).length} degraded`)
const selectedRow = computed(() => rows.value.find((r) => r.provider === selected.value))

// --- Lifecycle --------------------------------------------------------------

watch(
  () => [filters.range, providers.value.length],
  () => void reliability.fetch(),
)
watch(
  () => [selected.value, filters.range, latencyEnabled.value] as const,
  ([provider]) => void reliability.fetchProviderPerf(provider),
  { immediate: true },
)
onMounted(() => {
  startClock()
  void reliability.fetch()
})
onUnmounted(stopClock)

const windowUsed = computed(() => hourOrDayWindow(filters.window, filters.span))
</script>

<template>
  <PageShell title="Reliability">
    <template #actions>
      <Button variant="outline" size="sm" :disabled="!selected" @click="nav.goTo('events', { provider: selected }, { replace: false })">
        Events for {{ selected || 'provider' }}
      </Button>
    </template>
    <PageToolbar />
    <p v-if="clampedNote" role="note" class="text-muted-foreground m-0 text-sm" data-testid="clamped-range">{{ clampedNote }}</p>

    <div class="grid grid-cols-1 items-start gap-6 lg:grid-cols-[minmax(0,18rem)_minmax(0,1fr)]">
      <section class="flex min-w-0 flex-col gap-2" aria-label="Circuit breakers">
        <div class="flex items-baseline justify-between gap-2">
          <h2 class="m-0 text-sm font-semibold">Providers</h2>
          <span class="text-muted-foreground text-xs">{{ summary }}</span>
        </div>
        <StateView :state="listState" empty-title="No providers configured" :error-message="dashboard.error" @retry="dashboard.refresh()">
          <ul class="m-0 flex max-h-[32rem] list-none flex-col overflow-y-auto p-0" aria-label="Providers">
            <li v-for="r in listed" :key="r.provider" class="border-border border-b last:border-b-0">
              <button
                type="button"
                class="hover:bg-accent focus-visible:ring-ring flex w-full flex-col gap-0.5 rounded-md px-2 py-2 text-left text-sm focus-visible:ring-2 focus-visible:outline-none focus-visible:ring-inset"
                :class="r.provider === selected ? 'bg-muted' : ''"
                :aria-current="r.provider === selected ? 'true' : undefined"
                :data-status="r.status"
                @click="pick(r.provider)"
              >
                <span class="flex w-full items-center gap-2">
                  <StatusDot class="shrink-0" :tone="STATE_TONE[r.status]" size="md" />
                  <span class="min-w-0 flex-1 truncate font-medium">{{ r.provider }}</span>
                  <span class="text-muted-foreground shrink-0 text-xs">{{ r.status === 'closed' ? `${formatCompactCount(r.attempts)} attempts` : r.status }}</span>
                </span>
                <span v-if="r.until" class="text-muted-foreground pl-4 text-xs">next probe {{ r.until }}</span>
                <span v-if="r.lastErr" class="text-muted-foreground w-full truncate pl-4 text-xs" :title="r.lastErr">{{ r.lastErr }}</span>
              </button>
            </li>
          </ul>
          <Button v-if="hidden > 0 || (showAll && troubled.length > 0)" variant="ghost" size="sm" class="self-start" :aria-expanded="showAll" @click="showAll = !showAll">
            {{ showAll ? 'Show failing only' : `Show all ${rows.length} providers` }}
          </Button>
        </StateView>
      </section>

      <div class="flex min-w-0 flex-col gap-6">
        <section class="flex flex-col gap-2" aria-label="Provider detail">
          <div class="flex flex-wrap items-center gap-2">
            <h2 class="m-0 text-[17px] font-semibold">{{ selected || 'No provider' }}</h2>
            <span v-if="selectedRow && selectedRow.status !== 'closed'" class="text-muted-foreground text-sm">{{ selectedRow.status }}</span>
            <Button v-if="selected" variant="ghost" size="sm" class="ml-auto" @click="openEntity('provider', selected)">Provider details</Button>
          </div>
          <div class="flex items-baseline justify-between gap-2">
            <h3 class="m-0 text-sm font-semibold">Failure, timeout and failover rate</h3>
            <span class="text-muted-foreground text-xs">{{ formatCompactCount(attemptsTotal) }} attempts</span>
          </div>
          <StateView :state="activityState" empty-title="No attempts in this range" :error-message="reliability.error" @retry="reliability.fetch()">
            <div data-wb-ignore-numeric>
              <LineChart
                :labels="bucketLabels"
                :series="activityLines"
                :height="220"
                :value-formatter="formatPercentValue"
                :label="`Failure, timeout and failover rate as percent of attempts for ${selected} per ${windowUsed.window}`"
              />
            </div>
          </StateView>
        </section>

        <section class="flex flex-col gap-2" aria-label="Time to first byte">
          <h3 class="m-0 text-sm font-semibold">Time to first byte</h3>
          <p v-if="!latencyEnabled" class="text-muted-foreground m-0 text-sm">Latency statistics are off. Enable admin.stats.latency to chart time to first byte.</p>
          <StateView
            v-else
            :state="ttfbState"
            empty-title="No latency samples in this range"
            :error-message="reliability.providerPerfError"
            @retry="reliability.fetchProviderPerf(selected)"
          >
            <div data-wb-ignore-numeric data-testid="ttfb-chart">
              <LineChart :labels="perfLabels" :series="ttfbLines" :height="220" :y-min="0" :value-formatter="formatLatencyMs" :label="`Time to first byte p50 and p95 for ${selected}`" />
            </div>
          </StateView>
        </section>
      </div>
    </div>

    <section class="flex flex-col gap-2" aria-label="Rejections">
      <h2 class="m-0 text-sm font-semibold">Rejections · all providers</h2>
      <StateView :state="rejectionState" empty-title="No rejections in this range" :error-message="reliability.error" @retry="reliability.fetch()">
        <div data-wb-ignore-numeric>
          <LineChart
            :labels="bucketLabels"
            :series="rejectionLines"
            :height="220"
            :value-formatter="formatCompactCount"
            label="Rejections by 429 rate limit and 402 unpriced refusal, fleet-wide"
          />
        </div>
      </StateView>
    </section>
  </PageShell>
</template>
