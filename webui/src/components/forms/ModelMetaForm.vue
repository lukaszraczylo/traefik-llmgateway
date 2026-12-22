<script setup lang="ts">
import { Callout, Input } from '@perfect-design/ui'
import { computed, ref } from 'vue'

import NumberField from '@/components/NumberField.vue'
import SnippetBlock from '@/components/SnippetBlock.vue'
import { usePrefill } from '@/composables/usePrefill'
import { useRunningSection } from '@/composables/useRunningSection'
import { entryOf } from '@/lib/running-entry'
import { isValidNonNegativeInt, modelMetaSnippet } from '@/lib/snippets'

/**
 * ModelMetaForm (ChangeHelper, redesign-plan.md section 3.4) builds a
 * model's contextTokens/free modelMeta entry — independent fields (unlike
 * PricingForm.vue's paired input/output price), either or both may be
 * set: contextTokens alone documents a window the upstream cannot report;
 * free alone marks a self-hosted model billed as 0 regardless of any
 * discovered/override price (pricing.go: modelMetaFree short-circuits
 * before override/builtin/LiteLLM resolution).
 */
/** Pre-fills the model id (a detail panel opens the form for its own model). */
const props = defineProps<{ presetModelId?: string }>()
const modelId = ref(props.presetModelId ?? '')
const { entry, ready, loadError } = useRunningSection('modelMeta')
const base = computed(() => entryOf(entry(modelId.value.trim())))
const target = usePrefill(
  () => modelId.value.trim(),
  () => base.value,
  (current) => {
    const meta = entryOf(current)
    return { context: meta?.contextTokens === undefined ? '' : String(meta.contextTokens), free: meta?.free === true }
  },
  { context: '', free: false },
)
const contextRaw = computed(() => target.value.form.context)
const free = computed(() => target.value.form.free)

const modelIdValid = computed(() => modelId.value.trim() !== '')
const contextValue = computed(() => Number(contextRaw.value))
const contextEntered = computed(() => contextRaw.value.trim() !== '')
// ModelMetaConfig.ContextTokens is Go `int` (llmgateway.go) — a fraction
// like "128000.5" fails json.Unmarshal outright, so isValidNonNegativeInt
// (not isValidNonNegative) is the right domain check here (P2 item 12).
const contextValid = computed(
  () => !contextEntered.value || (isValidNonNegativeInt(contextValue.value) && (contextValue.value > 0 || base.value?.contextTokens === 0)),
)
// The gateway refuses a free model that also has a cost.
const freeClash = computed(() => free.value && Boolean(base.value?.inputCostPerMTokMicroUsd || base.value?.outputCostPerMTokMicroUsd))

const snippet = computed<string | null>(() => {
  if (!ready.value || !modelIdValid.value || !contextValid.value || freeClash.value) return null
  if (!contextEntered.value && !free.value && !base.value) return null
  return modelMetaSnippet(modelId.value.trim(), {
    contextTokens: contextEntered.value ? contextValue.value : undefined,
    free: free.value || undefined,
  }, base.value)
})
</script>

<template>
  <p v-if="loadError" role="alert" class="text-destructive text-sm">{{ loadError }} No snippet is built, because it could erase settings.</p>
  <p v-else-if="!ready" class="text-muted-foreground text-sm">Loading the running config…</p>
  <div v-else class="flex flex-col gap-4">
    <div class="flex flex-col gap-1">
      <label for="modelmeta-model-id" class="text-xs font-medium text-muted-foreground">Model id (provider/model)</label>
      <Input id="modelmeta-model-id" v-model="modelId" placeholder="gx10/current" class="font-mono" />
    </div>
    <div class="grid grid-cols-1 gap-3 sm:grid-cols-2 sm:items-end">
      <div class="flex flex-col gap-1">
        <label for="modelmeta-context" class="text-xs font-medium text-muted-foreground">Context window (tokens)</label>
        <NumberField
          id="modelmeta-context"
          v-model="target.form.context"
          min="1"
          step="1"
          placeholder="131072"
          :aria-invalid="contextEntered && !contextValid ? true : undefined"
          :aria-describedby="contextEntered && !contextValid ? 'modelmeta-context-error' : undefined"
        />
      </div>
      <label class="flex items-center gap-2 pb-1.5 text-sm">
        <input id="modelmeta-free" v-model="target.form.free" type="checkbox" class="size-4 rounded border-input" />
        Free (billed as $0 regardless of any resolved price)
      </label>
    </div>

    <Callout v-if="contextEntered && !contextValid" id="modelmeta-context-error" type="danger" role="alert" size="sm">Context window must be a positive whole number of tokens.</Callout>

    <Callout v-if="freeClash" type="danger" role="alert" size="sm">This entry sets a cost, so it cannot also be free. The gateway refuses that config.</Callout>

    <SnippetBlock v-if="snippet" label="Paste into middleware.yaml" :text="snippet" />
    <p v-else class="text-sm text-muted-foreground">Enter a model id and set a context window and/or free to build a snippet.</p>
  </div>
</template>
