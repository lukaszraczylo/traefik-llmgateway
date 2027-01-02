<script setup lang="ts">
import { faChevronDown, faChevronRight, faUser, faUsers } from '@fortawesome/free-solid-svg-icons'
import { Button, SearchInput } from '@perfect-design/ui'
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'

import FaIcon from '@/components/FaIcon.vue'
import { useTrends } from '@/composables/useTrends'
import { useNow } from '@/composables/useNow'
import { formatCompactCount } from '@/lib/format'
import { formatDelta } from '@/lib/trend'
import { formatLastSeen } from '@/lib/last-seen'
import { loadState } from '@/lib/load-state'
import { isHot, primaryLimit } from '@/lib/meters'
import { countOrUnknown, formatCount, isStoreDown, STORE_DOWN_HINT, STORE_DOWN_NOTICE } from '@/lib/usage-store'
import type { SortSpec } from '@/lib/table-sort'
import { resolveSel } from '@/lib/panel-selection'
import { filterTree, sortTree, splitIdle, userTree } from '@/lib/user-tree'
import { wbColumns } from '@/lib/wb-columns'
import GroupPanel from '@/panels/GroupPanel.vue'
import UserPanel from '@/panels/UserPanel.vue'
import { useDashboardStore } from '@/stores/dashboard'
import { useNavStore } from '@/stores/nav'
import type { AdminUsageEntryView } from '@/types/api'
import LimitBadge from '@/widgets/LimitBadge.vue'
import ShareCell from '@/widgets/ShareCell.vue'
import GroupModels from '@/widgets/GroupModels.vue'
import PageShell from '@/widgets/PageShell.vue'
import StateView from '@/widgets/StateView.vue'
import type { ViewState } from '@/widgets/StateView.vue'
import TrendCell from '@/widgets/TrendCell.vue'
import WbTable from '@/widgets/WbTable.vue'

interface Row {
  id: string
  name: string
  groups: string[]
  lastSeen: string
  requests: number | null
  tokens: number | null
  storeDown: boolean
  share: number | null
  limit: number | null
  limitUnit: string
  hot: boolean
}

const dashboard = useDashboardStore()
const nav = useNavStore()
const { now, start: startClock, stop: stopClock } = useNow()

const usage = computed(() => dashboard.usage)
// Fleet total can lag the per-scope counters, so never let a share exceed the visible sum.
const totalRequests = computed(() => Math.max(usage.value?.total.requestsPerDay ?? 0, (usage.value?.users ?? []).reduce((a, u) => a + u.requestsPerDay, 0)))

function toRow(e: AdminUsageEntryView): Row {
  const { limit, unit } = primaryLimit(e.limits)
  return {
    id: e.id,
    name: e.id,
    groups: e.groups ?? (e.groupName ? [e.groupName] : []),
    lastSeen: formatLastSeen(e.lastSeen, now.value),
    requests: countOrUnknown(e.requestsPerDay, e.storeDown),
    tokens: countOrUnknown(e.tokensInPerDay + e.tokensOutPerDay, e.storeDown),
    storeDown: e.storeDown === true,
    share: e.storeDown || totalRequests.value <= 0 ? null : Math.min(1, e.requestsPerDay / totalRequests.value),
    limit,
    limitUnit: unit,
    hot: isHot(e, e.limits),
  }
}

interface TreeRow extends Omit<Row, 'id' | 'requests' | 'tokens' | 'share' | 'limit'> {
  /** Unique per tree position: one user can sit under several groups. */
  id: string
  ref: string
  kind: 'group' | 'user' | 'unassigned' | 'idle'
  requests: number | null
  tokens: number | null
  share: number | null
  limit: number | null
  count: number
  open: boolean
}

const byRequests = (a: Row, b: Row): number => (b.requests ?? -1) - (a.requests ?? -1) || a.name.localeCompare(b.name)
const userRows = computed<Row[]>(() => (usage.value?.users ?? []).map(toRow).sort(byRequests))
const groupRows = computed<Row[]>(() => (usage.value?.groups ?? []).map(toRow).sort(byRequests))
const query = computed<string>({
  get: () => nav.params.q ?? '',
  set: (v) => {
    const { q: _q, ...rest } = nav.params
    nav.goTo('users', v ? { ...rest, q: v } : rest)
  },
})
const needle = computed(() => query.value.trim().toLowerCase())
const groupFilter = computed(() => nav.params.group ?? '')

const sort = ref<SortSpec | null>(null)
const tree = computed(() => {
  const all = userTree(groupRows.value, userRows.value)
  const scoped = groupFilter.value === '' ? all : all.filter((n) => n.name === groupFilter.value)
  return sortTree(filterTree(scoped, needle.value), sort.value)
})

const collapsed = ref(new Set<string>())
function toggle(key: string): void {
  const next = new Set(collapsed.value)
  if (!next.delete(key)) next.add(key)
  collapsed.value = next
}

const shownIdle = ref(new Set<string>())
function toggleIdle(key: string): void {
  const next = new Set(shownIdle.value)
  if (!next.delete(key)) next.add(key)
  shownIdle.value = next
}

const NO_USAGE = { lastSeen: '', requests: null, tokens: null, storeDown: false, share: null, limit: null, limitUnit: '', hot: false }

const rows = computed<TreeRow[]>(() => {
  // A search, a group filter or a sort is a question about every user, so nothing is folded.
  const fold = needle.value === '' && groupFilter.value === '' && sort.value === null
  return tree.value.flatMap((n) => {
    // A filter shows its hits, so it overrides a collapsed group.
    const open = needle.value !== '' || groupFilter.value !== '' || !collapsed.value.has(n.key)
    const head: TreeRow = {
      ...(n.group ?? { ...NO_USAGE, name: n.name, groups: [] }),
      id: n.key,
      ref: n.name,
      kind: n.group ? 'group' : 'unassigned',
      lastSeen: '',
      count: n.users.length,
      open,
    }
    if (!open) return [head]
    const toUser = (u: Row): TreeRow => ({ ...u, id: `${n.key}/${u.id}`, ref: u.id, kind: 'user', count: 0, open: false })
    const { active, idle } = fold ? splitIdle(n.users) : { active: n.users, idle: [] }
    if (idle.length === 0) return [head, ...active.map(toUser)]
    const shown = shownIdle.value.has(n.key)
    const more: TreeRow = { ...NO_USAGE, id: `${n.key}#idle`, ref: n.key, name: `${formatCompactCount(idle.length)} idle today`, groups: [], kind: 'idle', count: idle.length, open: shown }
    return [head, ...active.map(toUser), more, ...(shown ? idle.map(toUser) : [])]
  })
})

// The table re-sorts every row flat, so a sortable column sorts by the row's place in the sorted tree.
const position = computed(() => new Map(rows.value.map((r, i) => [r.id, i])))
const treeOrder = (r: TreeRow): number => (sort.value?.direction === 'desc' ? -1 : 1) * (position.value.get(r.id) ?? 0)

const columns = wbColumns<TreeRow>([
  { key: 'name', header: 'Group / user', kind: 'text' },
  { key: 'lastSeen', header: 'Last seen', kind: 'time', sortable: false, hideSm: true, hideBelow: 'md' },
  { key: 'requests', header: 'Req today', kind: 'number' },
  { key: 'tokens', header: 'Tokens today', kind: 'number', hideSm: true },
  { key: 'trend', header: 'Last 14 days', kind: 'text', sortable: false, hideSm: true, hideBelow: 'xl' },
  { key: 'delta', header: 'Yesterday vs usual', kind: 'number', sortable: false, hideSm: true, hideBelow: 'xl' },
  { key: 'share', header: 'Share', kind: 'share', hideSm: true },
  { key: 'limit', header: 'Limit', kind: 'limit', sortable: false },
]).map((c) => (c.sortable ? { ...c, accessor: treeOrder } : c))

const scopeOf = (r: TreeRow): string => (r.kind === 'user' || r.kind === 'group' ? `${r.kind}:${r.ref}` : '')
const trends = useTrends(() => [...new Set(rows.value.map(scopeOf))].filter(Boolean))

const state = computed<ViewState>(() => {
  const s = loadState({ loading: dashboard.lastUpdated === null, hasData: usage.value !== null, error: dashboard.error })
  if (s === 'skeleton') return 'loading'
  if (s === 'error') return 'error'
  return rows.value.length === 0 ? 'empty' : 'ready'
})
const emptyTitle = computed(() => {
  if (needle.value !== '') return `No users or groups match "${query.value.trim()}"`
  return groupFilter.value !== '' ? `No group "${groupFilter.value}"` : 'No users or groups configured'
})
const storeDown = computed(() => isStoreDown(usage.value))

const selection = computed(() => nav.selection)
const activeKey = computed(() => rows.value.find((r) => r.kind === selection.value?.kind && r.ref === selection.value?.id)?.id ?? null)

function exists(kind: string, id: string): boolean {
  if (kind === 'user') return (usage.value?.users ?? []).some((u) => u.id === id)
  if (kind === 'group') return (usage.value?.groups ?? []).some((g) => g.id === id)
  return false
}
// An unknown or foreign sel is dropped in place once usage has loaded.
watch(
  [selection, usage],
  ([sel, u]) => {
    if (!sel || !u) return
    if (resolveSel(sel, (k, id) => exists(k, id)) === null) nav.closePanel()
  },
  { immediate: true },
)
const openSel = computed(() => (usage.value ? resolveSel(selection.value, (k, id) => exists(k, id)) : null))

const TABS = [
  { value: 'members', label: 'Members' },
  { value: 'models', label: 'Models by group' },
]
const tab = computed(() => (nav.params.tab === 'models' ? 'models' : 'members'))
function pickTab(next: string): void {
  const { tab: _tab, ...rest } = nav.params
  nav.goTo('users', next === 'models' ? { ...rest, tab: next } : rest)
}

function clearGroup(): void {
  const { group: _group, ...rest } = nav.params
  nav.goTo('users', rest)
}

function open(row: TreeRow): void {
  if (row.kind === 'unassigned') toggle(row.id)
  else if (row.kind === 'idle') toggleIdle(row.ref)
  else nav.openPanel(row.kind, row.ref)
}

onMounted(startClock)
onUnmounted(stopClock)
</script>

<template>
  <PageShell title="Users & groups" :tabs="TABS" :tab="tab" @pick="pickTab">
    <GroupModels v-if="tab === 'models'" />
    <div v-else class="flex flex-col gap-2">
        <div class="flex flex-wrap items-center gap-2">
          <SearchInput v-model="query" size="sm" class="max-w-sm" placeholder="Filter by user or group" aria-label="Filter users and groups" />
          <Button v-if="groupFilter" variant="outline" size="sm" @click="clearGroup">Clear group filter {{ groupFilter }} <span aria-hidden="true">×</span></Button>
        </div>
        <p v-if="storeDown" role="status" class="text-muted-foreground m-0 text-xs">{{ STORE_DOWN_NOTICE }}</p>
        <StateView :state="state" :empty-title="emptyTitle" :error-message="dashboard.error" :updated-at="dashboard.lastUpdated ?? undefined" @retry="dashboard.refresh()">
          <div class="panel overflow-clip">
          <WbTable
            class="wb-clip"
            :columns="columns"
            :rows="rows"
            :sort="sort"
            row-key="id"
            :active-key="activeKey"
            label="Users and groups"
            @update:sort="sort = $event"
            @row-activate="open"
          >
            <template #cell-name="{ row }">
              <button
                v-if="(row as TreeRow).kind === 'idle'"
                type="button"
                class="text-muted-foreground hover:text-foreground inline-flex h-[24px] items-center gap-2 pl-12 text-xs"
                :aria-expanded="(row as TreeRow).open"
                @click.stop="toggleIdle((row as TreeRow).ref)"
                @keydown.enter.stop
                @keydown.space.stop
              >
                <FaIcon :icon="(row as TreeRow).open ? faChevronDown : faChevronRight" class="size-3" />
                {{ (row as TreeRow).name }}
              </button>
              <span v-else class="flex min-w-0 items-center gap-2" :class="{ 'pl-12': (row as TreeRow).kind === 'user' }">
                <button
                  v-if="(row as TreeRow).kind !== 'user'"
                  type="button"
                  class="text-muted-foreground inline-flex h-[24px] w-[24px] shrink-0 items-center justify-center"
                  :aria-expanded="(row as TreeRow).open"
                  :aria-label="`${(row as TreeRow).open ? 'Collapse' : 'Expand'} ${(row as TreeRow).name}`"
                  @click.stop="toggle((row as TreeRow).id)"
                  @keydown.enter.stop
                  @keydown.space.stop
                >
                  <FaIcon :icon="(row as TreeRow).open ? faChevronDown : faChevronRight" class="size-3" />
                </button>
                <FaIcon :icon="(row as TreeRow).kind === 'user' ? faUser : faUsers" class="text-muted-foreground size-3.5 shrink-0" />
                <span class="min-w-0 truncate" :class="{ 'font-medium': (row as TreeRow).kind !== 'user' }" :title="(row as TreeRow).name">{{ (row as TreeRow).name }}</span>
                <span v-if="(row as TreeRow).kind !== 'user'" class="text-muted-foreground text-xs">{{ formatCompactCount((row as TreeRow).count) }}</span>
              </span>
            </template>
            <template #cell-lastSeen="{ row }">{{ (row as TreeRow).lastSeen }}</template>
            <template #cell-requests="{ row }"><span :title="(row as TreeRow).storeDown ? STORE_DOWN_HINT : undefined">{{ (row as TreeRow).kind === 'idle' ? '' : formatCount((row as TreeRow).requests) }}</span></template>
            <template #cell-tokens="{ row }"><span :title="(row as TreeRow).storeDown ? STORE_DOWN_HINT : undefined">{{ (row as TreeRow).kind === 'idle' ? '' : formatCount((row as TreeRow).tokens) }}</span></template>
            <template #cell-trend="{ row }"><TrendCell v-if="scopeOf(row as TreeRow)" :trend="trends.get(scopeOf(row as TreeRow))" :name="(row as TreeRow).name" /><span v-else /></template>
            <template #cell-delta="{ row }"><span>{{ scopeOf(row as TreeRow) ? formatDelta(trends.get(scopeOf(row as TreeRow))?.delta ?? null) : '' }}</span></template>
            <template #cell-share="{ row }"><ShareCell v-if="(row as TreeRow).share !== null" :value="(row as TreeRow).share as number" /><span v-else /></template>
            <template #cell-limit="{ row }">
              <LimitBadge v-if="scopeOf(row as TreeRow)" :limit="(row as TreeRow).limit" :unit="(row as TreeRow).limitUnit" :hot="(row as TreeRow).hot" />
              <span v-else />
            </template>
          </WbTable>
          </div>
        </StateView>
    </div>

    <UserPanel v-if="openSel?.kind === 'user'" :id="openSel.id" @close="nav.closePanel()" />
    <GroupPanel v-else-if="openSel?.kind === 'group'" :id="openSel.id" @close="nav.closePanel()" />
  </PageShell>
</template>
