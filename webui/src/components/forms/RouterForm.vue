<script setup lang="ts">
import { Button, Callout, Input } from '@perfect-design/ui'
import { computed, ref, watch } from 'vue'

import NumberField from '@/components/NumberField.vue'
import SnippetBlock from '@/components/SnippetBlock.vue'
import { useRunningSection } from '@/composables/useRunningSection'
import { emptyRouterForm, keepsSession, retargetRouterForm, routerFormInput } from '@/lib/router-form'
import type { RouterTarget } from '@/lib/router-form'
import { isValidName, routerSnippet, validateRouter } from '@/lib/snippets'

/**
 * RouterForm (ChangeHelper) builds one `smartRouters` entry. A name that is in
 * the running config prefills from that router and keeps the keys the form has
 * no field for. `name` opens it on one router.
 */
const props = defineProps<{ name?: string }>()

const routerName = ref(props.name ?? '')
const target = ref<RouterTarget>({ form: emptyRouterForm(), draft: null })
const form = computed(() => target.value.form)

const { entry, ready, loadError } = useRunningSection('smartRouters', (routers) => {
  if (!props.name) return ''
  if (!routers(props.name)) return 'This router is not in the running config.'
  target.value = { form: retargetRouterForm(target.value, routers(props.name)).form, draft: null }
  return ''
})

const existing = computed(() => entry(routerName.value.trim()) !== undefined)
watch(
  () => routerName.value.trim(),
  (name) => (target.value = retargetRouterForm(target.value, entry(name))),
)

const hasTopShare = computed(() => ['v2', 'v3'].includes(String(form.value.base.classifier)))
const nameValid = computed(() => existing.value || isValidName(routerName.value.trim()))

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
      <p v-if="existing && !name" class="text-xs text-muted-foreground">This router exists. The form holds its running settings.</p>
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

    <div v-if="!form.pool" class="grid grid-cols-1 gap-3 sm:grid-cols-3 sm:items-end">
      <div class="flex flex-col gap-1">
        <label for="router-shadow-classifier" class="text-xs font-medium text-muted-foreground">Shadow classifier</label>
        <select id="router-shadow-classifier" v-model="form.shadowClassifier" class="h-9 rounded-md border border-input bg-transparent px-3 text-sm">
          <option value="">default</option>
          <option value="off">off</option>
          <option value="v2">v2</option>
          <option value="v3">v3</option>
        </select>
      </div>
      <div v-if="hasTopShare" class="flex flex-col gap-1">
        <label for="router-top-share" class="text-xs font-medium text-muted-foreground">Target top share (%, blank = off)</label>
        <NumberField id="router-top-share" v-model="form.targetTopShare" min="0" max="99" step="1" />
      </div>
      <div class="flex flex-col gap-2">
        <div class="flex items-center gap-2">
          <input id="router-ask-tail" v-model="form.askTextTail" type="checkbox" class="size-4 rounded border-input" />
          <label for="router-ask-tail" class="text-xs font-medium text-muted-foreground">Score the end of a long ask</label>
        </div>
        <div class="flex items-center gap-2">
          <input id="router-tool-fail" v-model="form.toolFailAnchored" type="checkbox" class="size-4 rounded border-input" />
          <label for="router-tool-fail" class="text-xs font-medium text-muted-foreground">Judge tool failures by line shape</label>
        </div>
        <div class="flex items-center gap-2">
          <input id="router-cap-cut" v-model="form.capCutNeutral" type="checkbox" class="size-4 rounded border-input" />
          <label for="router-cap-cut" class="text-xs font-medium text-muted-foreground">Ignore cuts at the client's own output cap</label>
        </div>
        <div class="flex items-center gap-2">
          <input id="router-first-output" v-model="form.firstOutputSignal" type="checkbox" class="size-4 rounded border-input" />
          <label for="router-first-output" class="text-xs font-medium text-muted-foreground">Time streams to their first output</label>
        </div>
        <div class="flex items-center gap-2">
          <input id="router-output-deadline" v-model="form.firstOutputDeadline" type="checkbox" class="size-4 rounded border-input" />
          <label for="router-output-deadline" class="text-xs font-medium text-muted-foreground">Hold streams until first output (needs a first byte timeout)</label>
        </div>
        <div v-if="keepsSession(form)" class="flex items-center gap-2">
          <input id="router-pin-margin" v-model="form.pinIgnoresMargin" type="checkbox" class="size-4 rounded border-input" />
          <label for="router-pin-margin" class="text-xs font-medium text-muted-foreground">Session pin ignores the risk margin</label>
        </div>
      </div>
    </div>

    <Callout v-if="errors.length" id="router-errors" type="danger" role="alert" size="sm">
        <p v-for="(error, index) in errors" :key="index">{{ error }}</p>
      </Callout>

    <SnippetBlock v-if="snippet" label="Paste into middleware.yaml" :text="snippet" />
    <p v-else class="text-sm text-muted-foreground">Enter a router name and at least one tier with models to build a snippet.</p>
    <p v-if="existing && snippet" class="text-xs text-muted-foreground">Replace the whole smartRouters entry. Keys without a field here are copied from the running config.</p>
  </div>
</template>
