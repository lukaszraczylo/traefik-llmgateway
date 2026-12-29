<script setup lang="ts">
import { Button, Callout } from '@perfect-design/ui'
import { ref } from 'vue'

/**
 * Shows the `warnings` and `warningsDropped` of GET /admin/api/overview. Renders nothing for an empty
 * array.
 */
const props = defineProps<{
  warnings: string[]
  /** Count of warnings beyond the server's cap (configWarningsCap); undefined when none. */
  warningsDropped?: number
}>()

const expanded = ref(false)

function toggleExpanded(): void {
  expanded.value = !expanded.value
}
</script>

<template>
  <Callout
    v-if="props.warnings.length > 0"
    type="warning"
    :title="`${props.warnings.length} configuration ${props.warnings.length === 1 ? 'warning' : 'warnings'}`"
  >
    <template v-if="expanded">
      <ul class="mt-1 list-disc space-y-0.5 pl-4 font-mono text-xs">
        <li v-for="(warning, i) in props.warnings" :key="i">{{ warning }}</li>
      </ul>
      <p v-if="props.warningsDropped" class="mt-1 text-xs">and {{ props.warningsDropped }} more were not kept</p>
    </template>
    <template #actions>
      <!-- The aria-label starts with the visible word (WCAG 2.5.3 Label in Name). -->
      <Button
        type="button"
        variant="ghost"
        size="xs"
        :aria-expanded="expanded"
        :aria-label="`${expanded ? 'Hide' : 'Show'} configuration warning details`"
        @click="toggleExpanded"
      >
        {{ expanded ? 'Hide' : 'Show' }}
      </Button>
    </template>
  </Callout>
</template>
