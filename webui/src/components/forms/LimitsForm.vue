<script setup lang="ts">
import { Callout } from '@perfect-design/ui'
import { computed, ref } from 'vue'

import TargetPicker from '@/components/forms/TargetPicker.vue'
import NumberField from '@/components/NumberField.vue'
import SnippetBlock from '@/components/SnippetBlock.vue'
import { usePrefill } from '@/composables/usePrefill'
import { useRunningSection } from '@/composables/useRunningSection'
import { useTargetPicker } from '@/composables/useTargetPicker'
import { entryOf, inlineUser } from '@/lib/running-entry'
import {
  groupLimitsSnippet,
  groupMemberLimitsSnippet,
  isValidNonNegative,
  isValidNonNegativeInt,
  limitsFromForm,
  limitsToForm,
  userLimitsJsonFragment,
} from '@/lib/snippets'
import type { LimitKey } from '@/types/api'

/**
 * LimitsForm (ChangeHelper, redesign-plan.md section 3.4) builds a
 * group's or a user's limits snippet — a group's is a full YAML block
 * (lib/snippets.ts's groupLimitsSnippet); a user's own limits live inside
 * their users.json line, so it is a bare JSON field fragment
 * (userLimitsJsonFragment) meant to be merged into that user's existing
 * entry, not a whole new line (UserForm.vue owns building a whole new
 * line).
 */
const props = defineProps<{
  groupNames: string[]
  userNames: string[]
  /** Pre-selects the target (a detail panel opens the form for its own entity). */
  presetKind?: 'group' | 'user'
  presetName?: string
}>()

const { targetKind, targetName, targetNames, nameValid, snippetLabel } = useTargetPicker(
  () => props.groupNames,
  () => props.userNames,
)

if (props.presetName) {
  targetKind.value = props.presetKind ?? 'user'
  targetName.value = props.presetName
}

/** INTEGER_FIELDS is every LimitsConfig field Go decodes as `int64` (llmgateway.go) — requestsPerMinute/requestsPerDay/tokensPerDay/tokensPerMonth reject a fractional value like "1.5" at json.Unmarshal outright (P2 item 12), unlike costPerDayUSD/costPerMonthUSD, which are `float64`. */
const INTEGER_FIELDS = new Set<LimitKey>(['requestsPerMinute', 'requestsPerDay', 'tokensPerMinute', 'tokensPerDay', 'tokensPerMonth'])

/** fieldValid applies isValidNonNegativeInt to the four int64 fields and isValidNonNegative (fractions allowed) to the two float64 cost fields — the ONE gate both invalidFields and limits below share, so they can never disagree on which fields are int-only. */
function fieldValid(key: LimitKey, value: number): boolean {
  return INTEGER_FIELDS.has(key) ? isValidNonNegativeInt(value) : isValidNonNegative(value)
}

const FIELDS: { key: LimitKey; label: string }[] = [
  { key: 'requestsPerMinute', label: 'Requests/minute' },
  { key: 'requestsPerDay', label: 'Requests/day' },
  { key: 'tokensPerMinute', label: 'Tokens/minute (in+out)' },
  { key: 'tokensPerDay', label: 'Tokens/day (in+out)' },
  { key: 'tokensPerMonth', label: 'Tokens/month (in+out)' },
  { key: 'costPerDayUSD', label: 'Cost/day (USD)' },
  { key: 'costPerMonthUSD', label: 'Cost/month (USD)' },
]

/** perMember emits the group's values as `memberLimits` (one counter per member user) instead of the shared aggregate `limits`; only meaningful for a group target. */
const perMember = ref(false)

const { entry, ready, loadError } = useRunningSection(null)

// The running block the snippet replaces. A user from a users file has none here.
const base = computed(() => {
  const name = targetName.value.trim()
  if (targetKind.value === 'user') return entryOf(inlineUser(entry('users'), name)?.limits)
  const group = entryOf(entryOf(entry('groups'))?.[name])
  return group ? (entryOf(group[perMember.value ? 'memberLimits' : 'limits']) ?? {}) : undefined
})
const unknownUser = computed(() => targetKind.value === 'user' && !inlineUser(entry('users'), targetName.value.trim()))
const target = usePrefill(
  () => `${targetKind.value} ${targetName.value.trim()} ${perMember.value}`,
  () => base.value,
  (current) => limitsToForm(entryOf(current)),
  limitsToForm(undefined),
)
const raw = computed(() => target.value.form)

/** invalidFields lists every field whose entered text is non-empty but fails its own domain check (fieldValid above) — surfaced individually rather than one generic "invalid input" message, so the operator can see exactly which field to fix. Split by INTEGER_FIELDS so the error text is accurate for both: a fraction is invalid for requestsPerMinute etc. but perfectly valid for costPerDayUSD/costPerMonthUSD. */
const invalidFields = computed(() =>
  FIELDS.filter(({ key }) => String(raw.value[key]).trim() !== '' && !fieldValid(key, Number(raw.value[key]))).map((f) => f.label),
)
/** fieldInvalid is the per-input twin of invalidFields, so each input can carry aria-invalid. */
function fieldInvalid(key: (typeof FIELDS)[number]['key']): boolean {
  return String(raw.value[key]).trim() !== '' && !fieldValid(key, Number(raw.value[key]))
}
const invalidIntegerFields = computed(() =>
  FIELDS.filter(({ key }) => INTEGER_FIELDS.has(key) && String(raw.value[key]).trim() !== '' && !fieldValid(key, Number(raw.value[key]))).map((f) => f.label),
)
const invalidDecimalFields = computed(() =>
  FIELDS.filter(({ key }) => !INTEGER_FIELDS.has(key) && String(raw.value[key]).trim() !== '' && !fieldValid(key, Number(raw.value[key]))).map((f) => f.label),
)

const limits = computed(() => limitsFromForm(raw.value, base.value))

const snippet = computed<string | null>(() => {
  if (!ready.value || !nameValid.value || invalidFields.value.length > 0) return null
  if (Object.keys(limits.value).length === 0 && Object.keys(base.value ?? {}).length === 0) return null
  if (targetKind.value !== 'group') return userLimitsJsonFragment(limits.value, base.value)
  const build = perMember.value ? groupMemberLimitsSnippet : groupLimitsSnippet
  return build(targetName.value.trim(), limits.value, base.value)
})
</script>

<template>
  <p v-if="loadError" role="alert" class="text-destructive text-sm">{{ loadError }} No snippet is built, because it could erase settings.</p>
  <p v-else-if="!ready" class="text-muted-foreground text-sm">Loading the running config…</p>
  <div v-else class="flex flex-col gap-4">
    <TargetPicker
      :target-kind="targetKind"
      :target-name="targetName"
      :target-names="targetNames"
      user-option-label="User (existing users.json entry)"
      @update:target-kind="targetKind = $event"
      @update:target-name="targetName = $event"
    />

    <label v-if="targetKind === 'group'" class="flex items-center gap-2 text-sm">
      <input id="limits-per-member" v-model="perMember" type="checkbox" />
      Per member (each user gets their own counter) instead of one shared group total
    </label>

    <div class="grid grid-cols-1 gap-3 sm:grid-cols-3">
      <div v-for="field in FIELDS" :key="field.key" class="flex flex-col gap-1">
        <label :for="`limits-${field.key}`" class="text-xs font-medium text-muted-foreground">{{ field.label }}</label>
        <NumberField
          :id="`limits-${field.key}`"
          v-model="raw[field.key]"
          min="0"
          :step="INTEGER_FIELDS.has(field.key) ? '1' : 'any'"
          placeholder="unset"
          :aria-invalid="fieldInvalid(field.key) || undefined"
          :aria-describedby="fieldInvalid(field.key) ? 'limits-errors' : undefined"
        />
      </div>
    </div>

    <Callout v-if="invalidFields.length" id="limits-errors" type="danger" role="alert" size="sm">
        <p v-if="invalidIntegerFields.length">Enter a non-negative whole number for: {{ invalidIntegerFields.join(', ') }}.</p>
        <p v-if="invalidDecimalFields.length">Enter a non-negative number for: {{ invalidDecimalFields.join(', ') }}.</p>
      </Callout>

    <SnippetBlock v-if="snippet" :label="snippetLabel" :text="snippet" />
    <p v-else class="text-sm text-muted-foreground">Pick a target and at least one limit to build a snippet.</p>
    <p v-if="snippet && unknownUser" class="text-xs text-muted-foreground" data-testid="replaces-note">This block replaces the user's whole limits object, whose present values the form cannot read, so enter every limit that must stay.</p>
  </div>
</template>
