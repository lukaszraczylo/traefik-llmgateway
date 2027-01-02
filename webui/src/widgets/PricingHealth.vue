<script setup lang="ts">
import { Badge, Pagination } from '@perfect-design/ui'
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'

import { useEntityLinks } from '@/composables/useEntityLinks'
import { formatCompactCount, formatCostDisplay, formatModelPriceShort } from '@/lib/format'
import { loadState } from '@/lib/load-state'
import { pageWindow } from '@/lib/paging'
import { createVisibilityPoller } from '@/lib/polling'
import { joinPricingHealth, pricingHealthOrder } from '@/lib/pricing-health'
import type { PricingHealthRow } from '@/lib/pricing-health'
import { wbColumns } from '@/lib/wb-columns'
import { useCatalogStore } from '@/stores/catalog'
import { useFiltersStore } from '@/stores/filters'
import { useSpendStore } from '@/stores/spend'
import ModelName from '@/widgets/ModelName.vue'
import StateView from '@/widgets/StateView.vue'
import type { ViewState } from '@/widgets/StateView.vue'
import WbTable from '@/widgets/WbTable.vue'

const HEALTH_PAGE_SIZE = 10
const POLL_MS = 60_000
const DETAIL_NOTICE = 'Per-model tokens and cost are not available for this range: the server limits detail to shorter ranges.'

const filters = useFiltersStore()
const spend = useSpendStore()
const catalog = useCatalogStore()
const { openEntity } = useEntityLinks()

const healthColumns = computed(() =>
  wbColumns<PricingHealthRow>([
    { key: 'id', header: 'Model', kind: 'text', sortable: false },
    { key: 'priceSource', header: 'Source', kind: 'status', sortable: false, hideSm: true },
    { key: 'inputPerMTokUsd', header: 'Price in / out per MTok', kind: 'text', sortable: false, hideSm: spend.pricingDetailAvailable },
    ...(spend.pricingDetailAvailable
      ? [
          { key: 'requests', header: 'Requests', kind: 'number' as const, sortable: false },
          { key: 'costMicroUsd', header: 'Cost', kind: 'number' as const, sortable: false },
        ]
      : []),
  ]),
)
const healthRows = computed(() => pricingHealthOrder(joinPricingHealth(spend.pricingHealthRanking, catalog.modelsById)))
const healthPage = ref(1)
const healthWindow = computed(() => pageWindow(healthRows.value.length, HEALTH_PAGE_SIZE, healthPage.value - 1))
const healthPaged = computed(() => healthRows.value.slice(healthWindow.value.from, healthWindow.value.to))
watch(
  () => filters.range,
  () => {
    healthPage.value = 1
    void spend.fetchPricingHealthRanking()
  },
)
const healthError = computed(() => spend.pricingHealthError || catalog.error)
const healthState = computed<ViewState>(() => {
  const s = loadState({ loading: spend.pricingHealthLoading || catalog.loading, hasData: spend.pricingHealthLoaded && !catalog.error, error: healthError.value })
  if (s === 'ready') return healthRows.value.length === 0 ? 'empty' : 'ready'
  return s === 'skeleton' ? 'loading' : s
})
const unpricedCount = computed(() => healthRows.value.filter((r) => r.priceSource === 'unpriced').length)

function priceText(row: PricingHealthRow): string {
  if (row.priceSource === 'unpriced' || row.inputPerMTokUsd === undefined || row.outputPerMTokUsd === undefined) return '—'
  return formatModelPriceShort(row.inputPerMTokUsd, row.outputPerMTokUsd)
}
function retryHealth(): void {
  void spend.fetchPricingHealthRanking()
  if (catalog.error) void catalog.fetch()
}

const poller = createVisibilityPoller({ intervalMs: POLL_MS, tick: () => spend.fetchPricingHealthRanking() })
onMounted(() => {
  void catalog.ensureLoaded()
  void spend.fetchPricingHealthRanking()
  poller.start()
})
onUnmounted(() => poller.stop())
</script>

<template>
  <section class="flex flex-col gap-2" aria-label="Pricing health">
    <div class="flex items-center justify-between gap-2">
      <h2 class="m-0 text-sm font-semibold">Pricing health</h2>
      <span v-if="healthState === 'ready'" class="text-muted-foreground text-xs">{{ unpricedCount }} unpriced</span>
    </div>
    <StateView :state="healthState" empty-title="No served models in this range" :error-message="healthError" @retry="retryHealth">
      <p v-if="!spend.pricingDetailAvailable" class="text-muted-foreground m-0 text-xs">{{ DETAIL_NOTICE }}</p>
      <div class="panel overflow-clip">
      <WbTable :columns="healthColumns" :rows="healthPaged" row-key="id" label="Pricing health by model" @row-activate="(row: PricingHealthRow) => openEntity('model', row.id)">
        <template #cell-id="{ value }"><ModelName :id="value as string" /></template>
        <template #cell-priceSource="{ value }">
          <span v-if="value === 'unpriced'" class="text-muted-foreground">unpriced</span>
          <Badge v-else variant="outline" size="sm" tone="neutral">{{ value }}</Badge>
        </template>
        <template #cell-inputPerMTokUsd="{ row }">{{ priceText(row as PricingHealthRow) }}</template>
        <template #cell-requests="{ value }">{{ formatCompactCount(value as number) }}</template>
        <template #cell-costMicroUsd="{ value, row }">{{ (row as PricingHealthRow).priceSource === 'unpriced' ? '—' : formatCostDisplay(value as number) }}</template>
      </WbTable>
      </div>
      <div v-if="healthRows.length > HEALTH_PAGE_SIZE" class="flex items-center justify-between gap-2">
        <span class="text-muted-foreground text-xs">{{ healthRows.length.toLocaleString('en-US') }} models</span>
        <Pagination v-model:page="healthPage" :total="healthRows.length" :page-size="HEALTH_PAGE_SIZE" variant="compact" size="sm" />
      </div>
    </StateView>
  </section>
</template>
