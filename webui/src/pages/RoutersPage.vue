<script setup lang="ts">
import { Button, Pagination, StatBar } from '@perfect-design/ui'
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'

import { formatCompactCount, formatContextWindow } from '@/lib/format'
import { loadState } from '@/lib/load-state'
import { pageWindow } from '@/lib/paging'
import { resolveSel } from '@/lib/panel-selection'
import { createVisibilityPoller } from '@/lib/polling'
import { routerPanelModel } from '@/lib/router-panel'
import type { RouterSplit } from '@/lib/router-panel'
import { sortThenSlice } from '@/lib/table-sort'
import type { SortSpec } from '@/lib/table-sort'
import { wbColumns } from '@/lib/wb-columns'
import RouterPanel from '@/panels/RouterPanel.vue'
import { useModelsStore } from '@/stores/models'
import { useNavStore } from '@/stores/nav'
import PageShell from '@/widgets/PageShell.vue'
import StateView from '@/widgets/StateView.vue'
import type { ViewState } from '@/widgets/StateView.vue'
import WbTable from '@/widgets/WbTable.vue'

const PAGE_SIZE = 12
const POLL_MS = 15_000

interface Row {
  id: string
  name: string
  classifier: string
  tiers: string
  tierModels: string
  /** Empty without traffic or stats. */
  share: RouterSplit[]
  context: number | null
  requests: number | null
  escalations: number | null
}

const models = useModelsStore()
const nav = useNavStore()

const poller = createVisibilityPoller({ intervalMs: POLL_MS, tick: () => models.refreshRouters() })
let left = false
// The poller starts after the first load: two catalog reads at once would drop the first answer.
onMounted(async () => {
  await models.fetch()
  if (!left) poller.start()
})
onUnmounted(() => {
  left = true
  poller.stop()
})

const rows = computed<Row[]>(() =>
  models.routers.map((r) => ({
    id: r.name,
    name: r.name,
    classifier: r.shadowClassifier ? `${r.classifier} (shadow ${r.shadowClassifier})` : r.classifier,
    tiers: r.tiers.map((t) => t.name).join(' › '),
    tierModels: r.tiers.map((t) => `${t.name}: ${t.models.join(', ')}`).join('\n'),
    share: r.stats?.requests ? routerPanelModel(r).split : [],
    context: r.contextTokens ?? null,
    requests: r.stats ? r.stats.requests : null,
    escalations: r.stats ? r.stats.escalations.reduce((a, e) => a + e.count, 0) : null,
  })),
)

const allColumns = wbColumns<Row>([
  { key: 'name', header: 'Router', kind: 'text' },
  { key: 'classifier', header: 'Classifier', kind: 'text', hideSm: true },
  { key: 'tiers', header: 'Tiers', kind: 'text', hideSm: true },
  { key: 'share', header: 'Tier share', kind: 'status', sortable: false, hideSm: true },
  { key: 'context', header: 'Context', kind: 'number', hideSm: true },
  { key: 'requests', header: 'Requests', kind: 'number' },
  { key: 'escalations', header: 'Escalations', kind: 'number', hideSm: true },
])
const columns = computed(() => (models.routers.some((r) => r.stats) ? allColumns : allColumns.filter((c) => c.key !== 'share')))

const sort = ref<SortSpec | null>(null)
const page = ref(1)
function onSort(next: SortSpec | null): void {
  sort.value = next
  page.value = 1
}
const paged = computed(() => sortThenSlice(rows.value, sort.value, PAGE_SIZE, pageWindow(rows.value.length, PAGE_SIZE, page.value - 1).index))

const state = computed<ViewState>(() => {
  const loaded = models.routersUpdatedAt !== null
  const s = loadState({ loading: !loaded, hasData: loaded, error: models.routersError || models.error })
  if (s === 'skeleton') return 'loading'
  if (s === 'error') return 'error'
  return rows.value.length === 0 ? 'empty' : 'ready'
})
const scopeNote = computed(() => {
  if (models.routers.length === 0) return ''
  return models.routers.some((r) => r.stats?.scope === 'shared') ? 'Counts: all replicas, this month (UTC)' : 'Counts: this gateway instance, since start'
})

const selection = computed(() => nav.selection)
const activeKey = computed(() => (selection.value?.kind === 'router' ? selection.value.id : null))

function exists(kind: string, id: string): boolean {
  return kind === 'router' && models.routers.some((r) => r.name === id)
}
watch(
  [selection, () => models.routersUpdatedAt],
  ([sel, loaded]) => {
    if (!sel || loaded === null) return
    if (resolveSel(sel, exists) === null) nav.closePanel()
  },
  { immediate: true },
)
const openSel = computed(() => (models.routersUpdatedAt !== null ? resolveSel(selection.value, exists) : null))
</script>

<template>
  <PageShell title="Smart routers">
    <template #actions>
      <span v-if="models.routersUpdatedAt" class="text-muted-foreground text-xs" data-testid="routers-updated" data-wb-ignore-numeric>Updated {{ models.routersUpdatedAt.toLocaleTimeString() }}</span>
      <span v-if="models.routersError" class="text-destructive text-xs" role="status">refresh failed</span>
      <Button variant="outline" size="sm" @click="models.refreshRouters()">Refresh</Button>
    </template>
    <div class="flex flex-col gap-2">
      <p v-if="scopeNote" class="text-muted-foreground m-0 text-xs">{{ scopeNote }}</p>
        <StateView :state="state" empty-title="No smart routers configured" :error-message="models.routersError || models.error" :updated-at="models.routersUpdatedAt ?? undefined" @retry="models.fetch()">
          <div class="panel overflow-clip">
          <WbTable
            class="wb-clip"
            :columns="columns"
            :rows="paged"
            :sort="sort"
            row-key="id"
            :active-key="activeKey"
            label="Smart routers"
            @update:sort="onSort"
            @row-activate="(row: Row) => nav.openPanel('router', row.id)"
          >
            <template #cell-name="{ value }"><span class="font-mono">{{ value }}</span></template>
            <template #cell-tiers="{ row }"><span class="font-mono" :title="(row as Row).tierModels">{{ (row as Row).tiers || '—' }}</span></template>
            <template #cell-share="{ row }">
              <span v-if="(row as Row).share.length === 0" class="text-muted-foreground">—</span>
              <span v-else class="flex items-center gap-3 whitespace-nowrap text-xs">
                <span v-for="t in (row as Row).share" :key="t.name" class="flex items-center gap-1.5">
                  <StatBar class="w-10" :label="`${t.name} tier share`" :value="t.pct" :max="100" :value-text="`${t.pct}%`" tone="primary" size="sm" hide-label />
                  {{ t.name }} {{ t.pct }}%
                </span>
              </span>
            </template>
            <template #cell-context="{ value }">{{ value === null ? '—' : formatContextWindow(value as number) }}</template>
            <template #cell-requests="{ value }">{{ value === null ? '—' : formatCompactCount(value as number) }}</template>
            <template #cell-escalations="{ value }">{{ value === null ? '—' : formatCompactCount(value as number) }}</template>
          </WbTable>
          </div>
          <div v-if="rows.length > PAGE_SIZE" class="flex items-center justify-between gap-2">
            <span class="text-muted-foreground text-xs">{{ rows.length.toLocaleString('en-US') }} routers</span>
            <Pagination v-model:page="page" :total="rows.length" :page-size="PAGE_SIZE" variant="compact" size="sm" />
          </div>
        </StateView>
    </div>

    <RouterPanel v-if="openSel?.kind === 'router'" :id="openSel.id" @close="nav.closePanel()" />
  </PageShell>
</template>
