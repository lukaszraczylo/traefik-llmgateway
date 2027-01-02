<script setup lang="ts">
import { faChevronDown, faChevronRight } from '@fortawesome/free-solid-svg-icons'
import { Button, Callout, NativeSelect, SearchInput, YamlViewer } from '@perfect-design/ui'
import { computed, nextTick, onMounted, ref, watch } from 'vue'

import { copyText } from '@/lib/clipboard'
import { filterSections, initialFold, splitConfigSections } from '@/lib/config-sections'
import { formatHelperSel, isStaleHelperSel, parseHelperSel } from '@/lib/helper-forms'
import type { HelperId } from '@/lib/helper-forms'
import { loadState } from '@/lib/load-state'
import { emitYamlDocument, toYamlValue } from '@/lib/yaml-emit'
import type { YamlValue } from '@/lib/yaml-emit'
import ChangeHelperPanel from '@/panels/ChangeHelperPanel.vue'
import { useConfigStore } from '@/stores/config'
import { useConsumersStore } from '@/stores/consumers'
import { useDashboardStore } from '@/stores/dashboard'
import { useNavStore } from '@/stores/nav'
import { useToastsStore } from '@/stores/toasts'
import PageShell from '@/widgets/PageShell.vue'
import StateView from '@/widgets/StateView.vue'
import type { ViewState } from '@/widgets/StateView.vue'

const config = useConfigStore()
const consumers = useConsumersStore()
const dashboard = useDashboardStore()
const nav = useNavStore()
const toasts = useToastsStore()

onMounted(() => {
  void config.ensureConfig()
  void consumers.ensureConsumers()
})

// The server redacts secrets before this response; the page renders it as received and never rewrites values.
const yamlText = computed(() => (config.data ? emitYamlDocument(toYamlValue(config.data.config) as Record<string, YamlValue | undefined>) : ''))
// A trailing newline is not a line of the last section.
const sections = computed(() => splitConfigSections(yamlText.value.trimEnd()))
const query = ref('')
const shown = computed(() => filterSections(sections.value, query.value))
const collapsed = ref<Set<string>>(new Set())
const target = computed(() => nav.params.section)

// Default fold: big sections closed, small ones, filter matches and the hash target open.
function resetFold(): void {
  collapsed.value = initialFold(sections.value, { filter: query.value, target: target.value })
}
watch([sections, query], resetFold, { immediate: true })

function toggle(key: string): void {
  const next = new Set(collapsed.value)
  if (!next.delete(key)) next.add(key)
  collapsed.value = next
}

function setAll(open: boolean): void {
  collapsed.value = open ? new Set() : new Set(sections.value.map((s) => s.key))
}

async function jump(key: string): Promise<void> {
  const next = new Set(collapsed.value)
  next.delete(key)
  query.value = ''
  await nextTick()
  collapsed.value = next
  await nextTick()
  document.getElementById(`cfg-${key}`)?.scrollIntoView({ block: 'start' })
}

const sectionOptions = computed(() => sections.value.map((s) => ({ value: s.key, label: s.key })))
const picked = ref('')
async function pickSection(key: string): Promise<void> {
  picked.value = key
  await jump(key)
  picked.value = ''
}
const lineText = (n: number): string => `${n.toLocaleString('en-US')} ${n === 1 ? 'line' : 'lines'}`

const state = computed<ViewState>(() => {
  const s = loadState({ loading: config.loading, hasData: config.data !== null, error: config.error })
  if (s === 'skeleton') return 'loading'
  if (s === 'error') return 'error'
  return sections.value.length === 0 ? 'empty' : 'ready'
})

const warnings = computed(() => config.data?.warnings ?? [])
const warningsDropped = computed(() => dashboard.overview?.warningsDropped ?? 0)

async function copyConfig(): Promise<void> {
  const result = await copyText(yamlText.value)
  toasts.push(result === 'copied' ? { kind: 'success', message: 'Config copied.' } : { kind: 'error', message: 'Could not copy the config.' })
}

// --- Change helper sheet: lives in the hash as sel=helper:<form> ---
const helperForm = computed(() => parseHelperSel(nav.params.sel))
// This page has no entity panels, so any other `sel` is stale: drop it in place, like resolveSel does elsewhere.
watch(
  () => nav.params.sel,
  (sel) => {
    if (!isStaleHelperSel(sel)) return
    const { sel: _sel, ...rest } = nav.params
    nav.goTo('config', rest)
  },
  { immediate: true },
)
const groupNames = computed(() => (consumers.data?.groups ?? []).map((g) => g.name))
const userNames = computed(() => (consumers.data?.users ?? []).map((u) => u.name))

function openHelper(): void {
  nav.openSheet(formatHelperSel(helperForm.value ?? 'limits'))
}
function selectForm(id: HelperId): void {
  nav.swapSheet(formatHelperSel(id))
}
</script>

<template>
  <PageShell title="Config">
    <template #actions>
      <span v-if="config.data?.version" class="text-muted-foreground font-mono text-xs">{{ config.data.version }}</span>
      <Button variant="outline" size="sm" :disabled="!yamlText" @click="copyConfig">Copy config</Button>
      <Button size="sm" @click="openHelper">Change helper</Button>
    </template>
    <div class="flex flex-col gap-3">
        <div v-if="warnings.length > 0" class="flex flex-col gap-2" data-testid="config-warnings">
          <Callout v-for="(w, i) in warnings" :key="i" type="warning" size="sm" title="Config warning">
            <span class="font-mono text-xs break-words">{{ w }}</span>
          </Callout>
          <p v-if="warningsDropped > 0" class="text-muted-foreground m-0 text-xs">{{ warningsDropped.toLocaleString('en-US') }} more warnings were dropped by the server cap.</p>
        </div>

        <StateView :state="state" skeleton="list" empty-title="No config returned" :error-message="config.error" @retry="config.fetchConfig()">
          <div class="grid grid-cols-1 items-start gap-4 lg:grid-cols-[14rem_minmax(0,1fr)] lg:gap-6">
            <div class="flex min-w-0 flex-col gap-2 lg:sticky lg:top-4 lg:max-h-[calc(100vh-2rem)]">
              <SearchInput v-model="query" size="sm" placeholder="Filter sections" aria-label="Filter config sections" />
              <div class="flex flex-wrap items-center gap-1">
                <Button variant="outline" size="xs" @click="setAll(true)">Expand all</Button>
                <Button variant="outline" size="xs" @click="setAll(false)">Collapse all</Button>
              </div>
              <NativeSelect class="lg:hidden" size="sm" :model-value="picked" :options="sectionOptions" placeholder="Jump to section" aria-label="Jump to section" @update:model-value="pickSection" />
              <nav class="hidden min-h-0 flex-col overflow-y-auto lg:flex" aria-label="Config sections">
                <button
                  v-for="s in sections"
                  :key="s.key"
                  type="button"
                  class="hover:bg-accent/60 active:bg-muted focus-visible:ring-ring flex min-h-[28px] w-full shrink-0 items-center justify-between gap-2 rounded px-2 text-left font-mono text-xs focus-visible:ring-2 focus-visible:outline-none focus-visible:ring-inset"
                  @click="jump(s.key)"
                >
                  <span class="min-w-0 truncate">{{ s.key }}</span>
                  <span class="text-muted-foreground shrink-0 tabular-nums" :title="lineText(s.lineCount)">{{ s.lineCount.toLocaleString('en-US') }}<span class="sr-only"> {{ s.lineCount === 1 ? 'line' : 'lines' }}</span></span>
                </button>
              </nav>
            </div>
            <div class="panel min-w-0 p-2">
              <h2 class="sr-only">Configuration</h2>
              <p v-if="shown.length === 0" class="text-muted-foreground m-0 px-2 py-3 text-sm">No section matches "{{ query }}".</p>
              <section v-for="s in shown" :id="`cfg-${s.key}`" :key="s.key" class="border-border flex scroll-mt-4 flex-col border-t first:border-t-0" :aria-label="s.key">
                <div v-if="s.lineCount === 1" class="flex min-h-[32px] items-center pr-2 pl-7 font-mono text-sm break-all" data-testid="config-line">{{ s.text }}</div>
                <template v-else>
                  <button
                    type="button"
                    class="hover:bg-accent/60 active:bg-muted focus-visible:ring-ring flex h-[32px] w-full items-center gap-2 rounded px-2 text-left focus-visible:ring-2 focus-visible:outline-none focus-visible:ring-inset"
                    :aria-expanded="!collapsed.has(s.key)"
                    @click="toggle(s.key)"
                  >
                    <FontAwesomeIcon :icon="collapsed.has(s.key) ? faChevronRight : faChevronDown" class="text-muted-foreground size-3" aria-hidden="true" />
                    <span class="font-mono text-sm font-medium">{{ s.key }}</span>
                    <span class="text-muted-foreground ml-auto font-mono text-xs tabular-nums">{{ lineText(s.lineCount) }}</span>
                  </button>
                  <YamlViewer v-if="!collapsed.has(s.key)" :source="s.text" :start-line="s.startLine" variant="plain" size="sm" line-numbers :foldable="false" :copy="false" :label="`${s.key} config`" />
                </template>
              </section>
            </div>
          </div>
        </StateView>
    </div>

    <ChangeHelperPanel v-if="helperForm" :form="helperForm" :group-names="groupNames" :user-names="userNames" @select="selectForm" @close="nav.closePanel()" />
  </PageShell>
</template>
