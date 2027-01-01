<script setup lang="ts">
import { faFilter } from '@fortawesome/free-solid-svg-icons'
import { Button, Icon } from '@perfect-design/ui'

import { useEntityLinks } from '@/composables/useEntityLinks'

const props = defineProps<{ kind: 'user' | 'group' | 'provider'; id: string }>()
const { filterUsage } = useEntityLinks()
</script>

<template>
  <Button variant="ghost" size="xs" class="shrink-0" :aria-label="`Filter usage by ${kind} ${id}`" :title="`Show usage for this ${kind}`" @click="filterUsage(props.kind, props.id)">
    <Icon :icon="faFilter" size="sm" />
  </Button>
</template>
