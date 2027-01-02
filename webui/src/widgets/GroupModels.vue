<script setup lang="ts">
import { faCheck } from '@fortawesome/free-solid-svg-icons'
import { SearchInput } from '@perfect-design/ui'
import { computed, onMounted, ref } from 'vue'

import FaIcon from '@/components/FaIcon.vue'
import { groupModelSections } from '@/lib/group-models'
import { useConsumersStore } from '@/stores/consumers'
import { useNavStore } from '@/stores/nav'
import StateView from '@/widgets/StateView.vue'
import type { ViewState } from '@/widgets/StateView.vue'

const consumers = useConsumersStore()
const nav = useNavStore()
const query = ref('')

const groups = computed(() => consumers.data?.groups ?? [])
const sections = computed(() => groupModelSections(groups.value, query.value))
const state = computed<ViewState>(() => {
  if (!consumers.data) return consumers.error ? 'error' : 'loading'
  return sections.value.length ? 'ready' : 'empty'
})

onMounted(() => void consumers.fetchConsumers())
</script>

<template>
  <div class="flex flex-col gap-2">
    <SearchInput v-model="query" size="sm" class="max-w-sm" placeholder="Filter by model" aria-label="Filter models by name" />
    <StateView
      :state="state"
      :empty-title="query.trim() ? `No models match &quot;${query.trim()}&quot;` : 'No group has a model'"
      :error-message="consumers.error"
      @retry="consumers.fetchConsumers()"
    >
      <div class="panel max-h-[70vh] overflow-auto">
        <table class="w-full border-separate border-spacing-0 text-sm" aria-label="Models by group">
          <thead class="bg-card sticky top-0 z-10">
            <tr>
              <th scope="col" class="bg-card sticky left-0 border-b px-3 py-2 text-left font-medium">Model</th>
              <th v-for="g in groups" :key="g.name" scope="col" class="border-b px-3 py-2 text-center font-medium whitespace-nowrap">
                <button type="button" class="text-primary underline-offset-2 hover:underline" @click="nav.openPanel('group', g.name)">{{ g.name }}</button>
                <span class="text-muted-foreground block text-xs font-normal tabular-nums">{{ (g.visibleModels?.length ?? 0).toLocaleString('en-US') }}</span>
              </th>
            </tr>
          </thead>
          <tbody v-for="s in sections" :key="s.label">
            <tr>
              <th scope="rowgroup" :colspan="groups.length + 1" class="bg-muted text-muted-foreground border-b px-3 py-1 text-left text-xs font-medium">{{ s.label }}</th>
            </tr>
            <tr v-for="r in s.rows" :key="r.id" class="hover:bg-accent">
              <th scope="row" class="bg-card sticky left-0 max-w-[320px] truncate border-b px-3 py-1 text-left font-normal max-sm:max-w-[180px]" :title="r.id">{{ r.id }}</th>
              <td v-for="g in groups" :key="g.name" class="border-b px-3 py-1 text-center">
                <FaIcon v-if="r.groups.has(g.name)" :icon="faCheck" class="text-primary size-3" />
                <span class="sr-only">{{ r.groups.has(g.name) ? 'allowed' : 'not allowed' }}</span>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </StateView>
  </div>
</template>
