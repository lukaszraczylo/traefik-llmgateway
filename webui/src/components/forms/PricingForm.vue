<script setup lang="ts">
import { Callout, Input } from '@perfect-design/ui'
import { computed, ref } from 'vue'

import NumberField from '@/components/NumberField.vue'
import SnippetBlock from '@/components/SnippetBlock.vue'
import { usePrefill } from '@/composables/usePrefill'
import { useRunningSection } from '@/composables/useRunningSection'
import { entryOf } from '@/lib/running-entry'
import { isValidNonNegative, pricingSnippet } from '@/lib/snippets'

/**
 * Builds a `pricing` override, which decides billing for one model id. modelMeta cost fields change only
 * the exposed metadata. Input and output price are both required.
 */
/** Pre-fills the model id (a detail panel opens the form for its own model). */
const props = defineProps<{ presetModelId?: string }>()
const modelId = ref(props.presetModelId ?? '')
const { entry, ready, loadError } = useRunningSection('pricing')
const base = computed(() => entryOf(entry(modelId.value.trim())))
const priceText = (value: unknown) => (value === undefined ? '' : String(value))
const target = usePrefill(
  () => modelId.value.trim(),
  () => base.value,
  (current) => ({ input: priceText(entryOf(current)?.inputPerM), output: priceText(entryOf(current)?.outputPerM) }),
  { input: '', output: '' },
)
const inputRaw = computed(() => target.value.form.input)
const outputRaw = computed(() => target.value.form.output)

const modelIdValid = computed(() => modelId.value.trim() !== '')
const inputValue = computed(() => Number(inputRaw.value))
const outputValue = computed(() => Number(outputRaw.value))
const inputValid = computed(() => inputRaw.value.trim() !== '' && isValidNonNegative(inputValue.value))
const outputValid = computed(() => outputRaw.value.trim() !== '' && isValidNonNegative(outputValue.value))

const errors = computed(() => {
  const out: string[] = []
  if (inputRaw.value.trim() !== '' && !inputValid.value) out.push('Input price/MTok must be a non-negative number.')
  if (outputRaw.value.trim() !== '' && !outputValid.value) out.push('Output price/MTok must be a non-negative number.')
  if ((inputValid.value && !outputValid.value) || (!inputValid.value && outputValid.value)) {
    out.push('Set both input and output price/MTok — a one-sided override has no billing meaning.')
  }
  return out
})

const snippet = computed<string | null>(() => {
  if (!ready.value || !modelIdValid.value || !inputValid.value || !outputValid.value) return null
  return pricingSnippet(modelId.value.trim(), { inputPerM: inputValue.value, outputPerM: outputValue.value }, base.value)
})
</script>

<template>
  <p v-if="loadError" role="alert" class="text-destructive text-sm">{{ loadError }} No snippet is built, because it could erase settings.</p>
  <p v-else-if="!ready" class="text-muted-foreground text-sm">Loading the running config…</p>
  <div v-else class="flex flex-col gap-4">
    <div class="flex flex-col gap-1">
      <label for="pricing-model-id" class="text-xs font-medium text-muted-foreground">Model id (provider/model)</label>
      <Input id="pricing-model-id" v-model="modelId" placeholder="openai/gpt-4" class="font-mono" />
    </div>
    <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
      <div class="flex flex-col gap-1">
        <label for="pricing-input" class="text-xs font-medium text-muted-foreground">Input price / MTok (USD)</label>
        <NumberField
          id="pricing-input"
          v-model="target.form.input"
          min="0"
          step="any"
          placeholder="0.50"
          :aria-invalid="errors.length > 0 && !inputValid ? true : undefined"
          :aria-describedby="errors.length > 0 && !inputValid ? 'pricing-errors' : undefined"
        />
      </div>
      <div class="flex flex-col gap-1">
        <label for="pricing-output" class="text-xs font-medium text-muted-foreground">Output price / MTok (USD)</label>
        <NumberField
          id="pricing-output"
          v-model="target.form.output"
          min="0"
          step="any"
          placeholder="1.50"
          :aria-invalid="errors.length > 0 && !outputValid ? true : undefined"
          :aria-describedby="errors.length > 0 && !outputValid ? 'pricing-errors' : undefined"
        />
      </div>
    </div>

    <Callout v-if="errors.length" id="pricing-errors" type="danger" role="alert" size="sm">
        <p v-for="(error, index) in errors" :key="index">{{ error }}</p>
      </Callout>

    <SnippetBlock v-if="snippet" label="Paste into middleware.yaml" :text="snippet" />
    <p v-else class="text-sm text-muted-foreground">Enter a model id and both prices to build a snippet.</p>
  </div>
</template>
