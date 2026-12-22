<script setup lang="ts">
import { Button, Callout, Input } from '@perfect-design/ui'
import { computed, onMounted, ref } from 'vue'

import NumberField from '@/components/NumberField.vue'
import SnippetBlock from '@/components/SnippetBlock.vue'
import { emptyRouterForm, routerFormFromConfig, routerFormInput } from '@/lib/router-form'
import { isValidName, routerSnippet, validateRouter } from '@/lib/snippets'
import { useConfigStore } from '@/stores/config'

/**
 * RouterForm (ChangeHelper) builds one `smartRouters` entry. With `name` it
 * edits that router: it prefills from the running config and keeps the keys
 * it has no field for.
 */
const props = defineProps<{ name?: string }>()

const config = useConfigStore()

const routerName = ref(props.name ?? '')
const form = ref(emptyRouterForm())
// A blank form for an existing router would produce a snippet that erases its settings.
const ready = ref(!props.name)
const loadError = ref('')

onMounted(async () => {
  if (!props.name) return
  await config.fetchConfig()
  const routers = config.data?.config.smartRouters as Record<string, unknown> | undefined
  const current = routers?.[props.name]
  if (config.error || !current) {
    loadError.value = config.error || 'This router is not in the running config.'
    return
  }
  form.value = routerFormFromConfig(current)
  ready.value = true
})

const nameValid = computed(() => routerName.value === props.name || isValidName(routerName.value.trim()))

const router = computed(() => routerFormInput(form.value))
const touched = computed(() => router.value.tiers.length > 0 || form.value.pool)

const errors = computed(() => {
  const out: string[] = []
  if (routerName.value.trim() !== '' && !nameValid.value) out.push('Router name may only use letters, digits, dot, underscore and hyphen.')
  if (touched.value) out.push(...validateRouter(router.value))
  return out
})

const snippet = computed<string | null>(() => {
  if (!routerName.value.trim() || !nameValid.value || !touched.value || errors.value.length > 0) return null
  return routerSnippet(routerName.value.trim(), router.value)
})

function addTier(): void {
  form.value.tiers.push({ name: '', minScore: '', models: '' })
}

function addRule(): void {
  form.value.rules.push({ tier: '', keywords: '' })
}
</script>

<template>
  <p v-if="loadError" role="alert" class="text-destructive text-sm">{{ loadError }} No snippet is built, because it could erase settings.</p>
  <p v-else-if="!ready" class="text-muted-foreground text-sm">Loading the running config…</p>
  <div v-else class="flex flex-col gap-4">
    <div class="flex flex-col gap-1">
      <label for="router-name" class="text-xs font-medium text-muted-foreground">Router name (the model clients request)</label>
      <Input id="router-name" v-model="routerName" placeholder="auto" class="font-mono" />
    </div>

    <div v-if="form.pool" class="flex flex-col gap-1">
      <label for="router-pool-models" class="text-xs font-medium text-muted-foreground">Models (comma-separated)</label>
      <Input id="router-pool-models" v-model="form.poolModels" class="font-mono" />
    </div>

    <template v-else>
      <div v-for="(row, index) in form.tiers" :key="index" class="grid grid-cols-1 gap-3 sm:grid-cols-[1fr_8rem_2fr_auto] sm:items-end" data-testid="router-form-tier">
        <div class="flex flex-col gap-1">
          <label :for="`router-tier-name-${index}`" class="text-xs font-medium text-muted-foreground">Tier {{ index + 1 }} name</label>
          <Input :id="`router-tier-name-${index}`" v-model="row.name" :placeholder="['small', 'medium', 'large'][index]" />
        </div>
        <div class="flex flex-col gap-1">
          <label :for="`router-tier-score-${index}`" class="text-xs font-medium text-muted-foreground">Min score (0-1000)</label>
          <NumberField :id="`router-tier-score-${index}`" v-model="row.minScore" min="0" max="1000" step="1" />
        </div>
        <div class="flex flex-col gap-1">
          <label :for="`router-tier-models-${index}`" class="text-xs font-medium text-muted-foreground">Models (comma-separated)</label>
          <Input :id="`router-tier-models-${index}`" v-model="row.models" placeholder="openai/gpt-5-mini, gx10/current" class="font-mono" />
        </div>
        <Button type="button" variant="ghost" size="sm" :aria-label="`Remove tier ${index + 1}`" @click="form.tiers.splice(index, 1)">Remove</Button>
      </div>
      <div><Button type="button" variant="outline" size="sm" @click="addTier">Add tier</Button></div>

      <div v-for="(rule, index) in form.rules" :key="index" class="grid grid-cols-1 gap-3 sm:grid-cols-[1fr_2fr_auto] sm:items-end">
        <div class="flex flex-col gap-1">
          <label :for="`router-rule-tier-${index}`" class="text-xs font-medium text-muted-foreground">Keyword rule {{ index + 1 }} tier</label>
          <Input :id="`router-rule-tier-${index}`" v-model="rule.tier" placeholder="large" />
        </div>
        <div class="flex flex-col gap-1">
          <label :for="`router-rule-keywords-${index}`" class="text-xs font-medium text-muted-foreground">Keywords (comma-separated)</label>
          <Input :id="`router-rule-keywords-${index}`" v-model="rule.keywords" placeholder="prove, architecture review" />
        </div>
        <Button type="button" variant="ghost" size="sm" :aria-label="`Remove keyword rule ${index + 1}`" @click="form.rules.splice(index, 1)">Remove</Button>
      </div>
      <div><Button type="button" variant="outline" size="sm" @click="addRule">Add keyword rule</Button></div>
    </template>

    <div class="grid grid-cols-1 gap-3 sm:grid-cols-3 sm:items-end">
      <div class="flex flex-col gap-1">
        <label for="router-selection" class="text-xs font-medium text-muted-foreground">Selection within a tier</label>
        <select id="router-selection" v-model="form.selection" class="h-9 rounded-md border border-input bg-transparent px-3 text-sm">
          <option value="ordered">ordered</option>
          <option v-if="!form.pool" value="hash">hash</option>
          <option value="adaptive">adaptive</option>
          <option value="balanced">balanced</option>
        </select>
      </div>
      <div class="flex flex-col gap-1">
        <label for="router-max-attempts" class="text-xs font-medium text-muted-foreground">Max attempts (blank = 4)</label>
        <NumberField id="router-max-attempts" v-model="form.maxAttempts" min="0" step="1" placeholder="4" />
      </div>
      <div class="flex items-center gap-2">
        <input id="router-context-escalation" v-model="form.contextEscalation" type="checkbox" class="size-4 rounded border-input" />
        <label for="router-context-escalation" class="text-xs font-medium text-muted-foreground">Skip models with too small a context window</label>
      </div>
    </div>

    <Callout v-if="errors.length" id="router-errors" type="danger" role="alert" size="sm">
        <p v-for="(error, index) in errors" :key="index">{{ error }}</p>
      </Callout>

    <SnippetBlock v-if="snippet" label="Paste into middleware.yaml" :text="snippet" />
    <p v-else class="text-sm text-muted-foreground">Enter a router name and at least one tier with models to build a snippet.</p>
    <p v-if="name && snippet" class="text-xs text-muted-foreground">Replace the whole smartRouters entry. Keys without a field here are copied from the running config.</p>
  </div>
</template>
