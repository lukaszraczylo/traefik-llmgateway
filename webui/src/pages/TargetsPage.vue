<script setup lang="ts">
import { Pagination, SearchInput, StatusBadge } from '@perfect-design/ui'
import { computed, ref, watch } from 'vue'

import { formatCompactCount, formatLatencyMs } from '@/lib/format'
import { loadState } from '@/lib/load-state'
import { pageWindow } from '@/lib/paging'
import { resolveSel } from '@/lib/panel-selection'
import { resolveTargetRef } from '@/lib/target-columns'
import { isStoreDown, STORE_DOWN_NOTICE } from '@/lib/usage-store'
import { findTarget, targetRows } from '@/lib/target-rows'
import type { TargetRow } from '@/lib/target-rows'
import { sortThenSlice } from '@/lib/table-sort'
import type { SortSpec } from '@/lib/table-sort'
import { wbColumns } from '@/lib/wb-columns'
import TargetPanel from '@/panels/TargetPanel.vue'
import { useDashboardStore } from '@/stores/dashboard'
import { useNavStore } from '@/stores/nav'
import PageShell from '@/widgets/PageShell.vue'
import StateView from '@/widgets/StateView.vue'
import type { ViewState } from '@/widgets/StateView.vue'
import WbTable from '@/widgets/WbTable.vue'

const PAGE_SIZE = 50
const HEALTH_TONE = { healthy: 'success', unhealthy: 'danger', unknown: 'neutral' } as const

interface Row extends TargetRow {
  today: number | null
  month: number | null
  latency: number | null
}

const dashboard = useDashboardStore()
const nav = useNavStore()

const TABS = [
  { value: 'all', label: 'All' },
  { value: 'mcp', label: 'MCP' },
  { value: 'agent', label: 'Agents' },
]
const tab = computed(() => (nav.params.tab === 'mcp' || nav.params.tab === 'agent' ? nav.params.tab : 'all'))
function pick(next: string): void {
  const { tab: _tab, ...rest } = nav.params
  nav.goTo('targets', next === 'all' ? rest : { ...rest, tab: next })
}

const storeDown = computed(() => isStoreDown(dashboard.usage))
const all = computed<Row[]>(() =>
  targetRows(dashboard.targets).map((r) => {
    const t = findTarget(dashboard.targets, r.id)
    const counters = storeDown.value ? undefined : t?.counters
    return { ...r, today: counters?.requestsPerDay ?? null, month: counters?.requestsPerMonth ?? null, latency: t?.health.latencyMs ?? null }
  }),
)
// "unknown" with a lastCheck means checked and never successful, which is still worth a column.
const neverChecked = computed(() => {
  const t = dashboard.targets
  const list = t ? [...t.mcpServers, ...t.agents] : []
  return list.length > 0 && list.every((x) => x.health.state === 'unknown' && !x.health.lastCheck)
})
const inTab = computed(() => (tab.value === 'all' ? all.value : all.value.filter((r) => r.kind.toLowerCase() === tab.value)))
const query = computed<string>({
  get: () => nav.params.q ?? '',
  set: (v) => {
    const { q: _q, ...rest } = nav.params
    nav.goTo('targets', v ? { ...rest, q: v } : rest)
  },
})
const needle = computed(() => query.value.trim().toLowerCase())
const rows = computed(() => (needle.value === '' ? inTab.value : inTab.value.filter((r) => r.name.toLowerCase().includes(needle.value) || r.host.toLowerCase().includes(needle.value))))

const allColumns = wbColumns<Row>([
  { key: 'name', header: 'Name', kind: 'text' },
  { key: 'kind', header: 'Kind', kind: 'text', hideSm: true },
  { key: 'health', header: 'Health', kind: 'status', sortable: true },
  { key: 'today', header: 'Today', kind: 'number', hideSm: true },
  { key: 'month', header: 'This month', kind: 'number', hideSm: true },
  { key: 'latency', header: 'Latency', kind: 'number', hideSm: true },
  { key: 'host', header: 'Host', kind: 'text', hideSm: true },
])
const columns = computed(() => allColumns.filter((c) => (c.key !== 'kind' || tab.value === 'all') && (c.key !== 'health' || !neverChecked.value)))

const sort = ref<SortSpec | null>(null)
const page = ref(1)
const sortSpec = computed<SortSpec | null>(() => (sort.value?.key === 'health' ? { ...sort.value, key: 'healthRank' } : sort.value))
const paged = computed(() => sortThenSlice(rows.value, sortSpec.value, PAGE_SIZE, pageWindow(rows.value.length, PAGE_SIZE, page.value - 1).index))
function onSort(next: SortSpec | null): void {
  sort.value = next
  page.value = 1
}
watch([needle, tab], () => {
  page.value = 1
})

const state = computed<ViewState>(() => {
  const s = loadState({ loading: dashboard.lastUpdated === null, hasData: dashboard.targets !== null, error: dashboard.error })
  if (s === 'skeleton') return 'loading'
  if (s === 'error') return 'error'
  return rows.value.length === 0 ? 'empty' : 'ready'
})
const emptyTitle = computed(() => (needle.value !== '' ? `No targets match "${query.value.trim()}"` : 'No MCP servers or agents configured'))
const emptyDescription = computed(() => (needle.value !== '' ? undefined : 'Add an mcpServers or agents entry to the middleware config to see them here.'))
const unhealthy = computed(() => all.value.filter((r) => r.health === 'unhealthy').length)
const summary = computed(() => (all.value.length === 0 ? '' : `${all.value.length.toLocaleString('en-US')} targets · ${neverChecked.value ? 'not checked' : `${unhealthy.value} unhealthy`}`))

const selection = computed(() => nav.selection)
const activeKey = computed(() => (selection.value?.kind === 'target' ? selection.value.id : null))
// A selection may name a target by bare name; rows carry the composed id.
const activeRow = computed(() => {
  const res = activeKey.value === null ? null : resolveTargetRef(activeKey.value, dashboard.targets)
  return res?.kind === 'ref' ? res.ref : null
})

function exists(kind: string, id: string): boolean {
  return kind === 'target' && findTarget(dashboard.targets, id) !== null
}
watch(
  [selection, () => dashboard.targets],
  ([sel, loaded]) => {
    if (!sel || loaded === null) return
    if (resolveSel(sel, exists) === null) nav.closePanel()
  },
  { immediate: true },
)
const openSel = computed(() => (dashboard.targets !== null ? resolveSel(selection.value, exists) : null))
</script>

<template>
  <PageShell title="MCP & agents" :summary="summary" :tabs="TABS" :tab="tab" @pick="pick">
    <div class="flex flex-col gap-2">
        <SearchInput v-model="query" size="sm" class="max-w-sm" placeholder="Filter by name or host" aria-label="Filter targets" />
        <p v-if="storeDown" role="status" class="text-muted-foreground m-0 text-xs">{{ STORE_DOWN_NOTICE }}</p>
        <p v-if="neverChecked" class="text-muted-foreground m-0 text-xs">No health check has run for these targets yet.</p>
        <StateView :state="state" :empty-title="emptyTitle" :empty-description="emptyDescription" :error-message="dashboard.error" :updated-at="dashboard.lastUpdated ?? undefined" @retry="dashboard.refresh()">
          <div class="panel overflow-clip">
          <WbTable
            class="wb-clip"
            :columns="columns"
            :rows="paged"
            :sort="sort"
            row-key="id"
            :active-key="activeRow"
            label="MCP servers and agents"
            @update:sort="onSort"
            @row-activate="(row: Row) => nav.openPanel('target', row.id)"
          >
            <template #cell-name="{ value, row }">
              <span class="font-mono">{{ value }}</span>
              <span v-if="tab === 'all'" class="text-muted-foreground block text-xs leading-tight sm:hidden">{{ (row as Row).kind }}</span>
            </template>
            <template #cell-health="{ value }">
              <span v-if="value === 'unknown'" class="text-muted-foreground">Unknown</span>
              <StatusBadge v-else :status="value as string" :tones="HEALTH_TONE" size="sm" />
            </template>
            <template #cell-today="{ value }">{{ value === null ? '—' : formatCompactCount(value as number) }}</template>
            <template #cell-month="{ value }">{{ value === null ? '—' : formatCompactCount(value as number) }}</template>
            <template #cell-latency="{ value }">{{ value === null ? '—' : formatLatencyMs(value as number) }}</template>
            <template #cell-host="{ value }"><span class="font-mono">{{ value }}</span></template>
          </WbTable>
          </div>
          <div v-if="rows.length > PAGE_SIZE" class="flex items-center justify-between gap-2">
            <span class="text-muted-foreground text-xs">{{ rows.length.toLocaleString('en-US') }} targets</span>
            <Pagination v-model:page="page" :total="rows.length" :page-size="PAGE_SIZE" variant="compact" size="sm" />
          </div>
        </StateView>
    </div>

    <TargetPanel v-if="openSel?.kind === 'target'" :id="openSel.id" @close="nav.closePanel()" />
  </PageShell>
</template>
