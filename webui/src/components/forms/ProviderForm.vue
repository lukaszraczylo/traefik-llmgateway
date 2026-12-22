<script setup lang="ts">
import { Callout, Input } from '@perfect-design/ui'
import { computed, ref, watch } from 'vue'

import LabeledSelect from '@/components/LabeledSelect.vue'
import SnippetBlock from '@/components/SnippetBlock.vue'
import { useRunningSection } from '@/composables/useRunningSection'
import { mayBecomeSecretRef, parseList, PROVIDER_TYPES, providerSnippet, validateProvider } from '@/lib/snippets'
import type { ProviderInput, ProviderType } from '@/lib/snippets'

/** ProviderForm (ChangeHelper) builds one new `providers` entry. It holds key references only, never a key value. */
const typeOptions = PROVIDER_TYPES.map((t) => ({ value: t, label: t }))

const name = ref('')
const type = ref<ProviderType>('openai')
const baseUrl = ref('')
const apiKey = ref('')
const refused = ref(false)
const discovery = ref(false)
const modelsRaw = ref('')

const { entries, ready, loadError } = useRunningSection('providers')

// Text that cannot be a reference is a key value: drop it at once, so it is neither shown nor kept.
watch(
  apiKey,
  (value) => {
    if (mayBecomeSecretRef(value.trim())) {
      if (value) refused.value = false
      return
    }
    refused.value = true
    apiKey.value = ''
  },
  { flush: 'sync' },
)

const input = computed<ProviderInput>(() => ({
  type: type.value,
  baseUrl: baseUrl.value.trim(),
  apiKey: apiKey.value.trim(),
  discovery: discovery.value,
  models: parseList(modelsRaw.value),
}))

const errors = computed(() => (name.value.trim() ? validateProvider(name.value.trim(), input.value, Object.keys(entries.value)) : []))

const snippet = computed<string | null>(() => {
  if (!name.value.trim() || refused.value || errors.value.length > 0) return null
  return providerSnippet(name.value.trim(), input.value)
})
</script>

<template>
  <p v-if="loadError" role="alert" class="text-destructive text-sm">{{ loadError }} No snippet is built, because it could erase settings.</p>
  <p v-else-if="!ready" class="text-muted-foreground text-sm">Loading the running config…</p>
  <div v-else class="flex flex-col gap-4">
    <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
      <div class="flex flex-col gap-1">
        <label for="provider-name" class="text-xs font-medium text-muted-foreground">Provider name</label>
        <Input id="provider-name" v-model="name" placeholder="local" class="font-mono" />
      </div>
      <LabeledSelect label="Type" :model-value="type" :options="typeOptions" @update:model-value="type = $event as ProviderType" />
    </div>

    <div class="flex flex-col gap-1">
      <label for="provider-base-url" class="text-xs font-medium text-muted-foreground">Base URL (blank = the type's default)</label>
      <Input id="provider-base-url" v-model="baseUrl" placeholder="http://vllm.internal:8000" class="font-mono" />
    </div>

    <div class="flex flex-col gap-1">
      <label for="provider-api-key" class="text-xs font-medium text-muted-foreground">API key reference (env:NAME or file:/path)</label>
      <Input id="provider-api-key" v-model="apiKey" placeholder="env:PROVIDER_API_KEY" autocomplete="off" spellcheck="false" class="font-mono" />
    </div>
    <Callout v-if="refused" type="danger" role="alert" size="sm">That was not a reference, so it was removed. Do not paste a key. Use env:NAME or file:/path.</Callout>

    <div class="flex flex-col gap-1">
      <label for="provider-models" class="text-xs font-medium text-muted-foreground">Models (comma-separated, optional with discovery)</label>
      <Input id="provider-models" v-model="modelsRaw" placeholder="qwen3-32b" class="font-mono" />
    </div>

    <label class="flex items-center gap-2 text-sm">
      <input v-model="discovery" type="checkbox" class="size-4 rounded border-input" />
      Discover models from the provider
    </label>

    <Callout v-if="errors.length" type="danger" role="alert" size="sm">
      <p v-for="(error, index) in errors" :key="index">{{ error }}</p>
    </Callout>

    <SnippetBlock v-if="snippet" label="Paste into middleware.yaml" :text="snippet" />
    <p v-else class="text-sm text-muted-foreground">Enter a new provider name and fix any error to build a snippet.</p>
  </div>
</template>
