<script setup lang="ts">
import { Callout, Input } from '@perfect-design/ui'
import { computed } from 'vue'

import TargetPicker from '@/components/forms/TargetPicker.vue'
import SnippetBlock from '@/components/SnippetBlock.vue'
import { usePrefill } from '@/composables/usePrefill'
import { useRunningSection } from '@/composables/useRunningSection'
import { useTargetPicker } from '@/composables/useTargetPicker'
import { entryOf, inlineUser, listOf } from '@/lib/running-entry'
import { emptiedGrants, GRANT_KEYS, groupGrantSnippet, listValue, userGrantJsonFragment, validatePersonalGrant } from '@/lib/snippets'

/**
 * Builds a group's access snippet (providers, models, mcpServers, agents; YAML) or a user's personal
 * grant (providers and models only, as a users.json fragment). Fields start from the running entry.
 */
const props = defineProps<{
  groupNames: string[]
  userNames: string[]
}>()

const { targetKind, targetName, targetNames, nameValid, snippetLabel } = useTargetPicker(
  () => props.groupNames,
  () => props.userNames,
)
const { entry, ready, loadError } = useRunningSection(null)

// The running entry the snippet replaces. A user from a users file has none here.
const base = computed(() => {
  const name = targetName.value.trim()
  if (targetKind.value === 'user') return inlineUser(entry('users'), name)
  return entryOf(entryOf(entry('groups'))?.[name])
})
const unknownUser = computed(() => targetKind.value === 'user' && !inlineUser(entry('users'), targetName.value.trim()))

type Fields = Record<(typeof GRANT_KEYS)[number], string>
const fieldsFrom = (current: unknown): Fields =>
  Object.fromEntries(GRANT_KEYS.map((key) => [key, listOf(entryOf(current)?.[key]).join(', ')])) as Fields
const target = usePrefill(() => `${targetKind.value} ${targetName.value.trim()}`, () => base.value, fieldsFrom, fieldsFrom(undefined))
const fields = computed(() => target.value.form)

const values = (key: (typeof GRANT_KEYS)[number]) => computed(() => listValue(fields.value[key], base.value ? listOf(base.value[key]) : undefined))
const providers = values('providers')
const models = values('models')
const mcpServers = values('mcpServers')
const agents = values('agents')

// User-only rule: a group with `providers: []` means every provider, so the check must not apply to a group.
const grantError = computed(() => (targetKind.value === 'user' ? validatePersonalGrant(providers.value, models.value) : null))

const isEmpty = computed(
  () => providers.value.length === 0 && models.value.length === 0 && mcpServers.value.length === 0 && agents.value.length === 0,
)
const grant = computed(() => ({ providers: providers.value, models: models.value, mcpServers: mcpServers.value, agents: agents.value }))

const snippet = computed<string | null>(() => {
  if (!ready.value || !nameValid.value || grantError.value || (!base.value && isEmpty.value)) return null
  if (targetKind.value === 'group') return groupGrantSnippet(targetName.value.trim(), grant.value, base.value)
  return userGrantJsonFragment(grant.value, base.value) || null
})
const emptied = computed(() => (snippet.value && targetKind.value === 'group' ? emptiedGrants(grant.value, base.value) : []))
</script>

<template>
  <p v-if="loadError" role="alert" class="text-destructive text-sm">{{ loadError }} No snippet is built, because it could erase settings.</p>
  <p v-else-if="!ready" class="text-muted-foreground text-sm">Loading the running config…</p>
  <div v-else class="flex flex-col gap-4">
    <TargetPicker
      :target-kind="targetKind"
      :target-name="targetName"
      :target-names="targetNames"
      user-option-label="User (personal grant, existing users.json entry)"
      @update:target-kind="targetKind = $event"
      @update:target-name="targetName = $event"
    />

    <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
      <div class="flex flex-col gap-1">
        <label for="grant-providers" class="text-xs font-medium text-muted-foreground">Providers (comma-separated, empty = all)</label>
        <Input
          id="grant-providers"
          v-model="fields.providers"
          placeholder="anthropic, openai"
          :aria-invalid="grantError ? true : undefined"
          :aria-describedby="grantError ? 'grant-error' : undefined"
        />
      </div>
      <div class="flex flex-col gap-1">
        <label for="grant-models" class="text-xs font-medium text-muted-foreground">Models (comma-separated, empty = all)</label>
        <Input id="grant-models" v-model="fields.models" placeholder="anthropic/claude-sonnet-5" />
      </div>
      <template v-if="targetKind === 'group'">
        <div class="flex flex-col gap-1">
          <label for="grant-mcp" class="text-xs font-medium text-muted-foreground">MCP servers (comma-separated, empty = all)</label>
          <Input id="grant-mcp" v-model="fields.mcpServers" placeholder="fetch, weather" />
        </div>
        <div class="flex flex-col gap-1">
          <label for="grant-agents" class="text-xs font-medium text-muted-foreground">Agents (comma-separated, empty = all)</label>
          <Input id="grant-agents" v-model="fields.agents" placeholder="agentkit" />
        </div>
      </template>
    </div>

    <Callout v-if="grantError" id="grant-error" type="danger" role="alert" size="sm">{{ grantError }}</Callout>

    <Callout v-if="emptied.length" type="warning" role="alert" size="sm">An empty list allows everything. This snippet leaves these lists empty: {{ emptied.join(', ') }}.</Callout>

    <SnippetBlock v-if="snippet" :label="snippetLabel" :text="snippet" />
    <p v-else class="text-sm text-muted-foreground">Pick a target and at least one list to build a snippet.</p>
    <p v-if="snippet && unknownUser" class="text-xs text-muted-foreground" data-testid="replaces-note">This block replaces the user's providers and models lists, whose present values the form cannot read.</p>
  </div>
</template>
