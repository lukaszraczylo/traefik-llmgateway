<script setup lang="ts">
import { faTriangleExclamation } from '@fortawesome/free-solid-svg-icons'
import { Badge } from '@perfect-design/ui'
import { computed } from 'vue'

import FaIcon from '@/components/FaIcon.vue'
import { formatCompactCount } from '@/lib/format'

const props = defineProps<{ limit: number | null | undefined; unit?: string; hot?: boolean }>()

const has = computed(() => typeof props.limit === 'number' && Number.isFinite(props.limit) && props.limit > 0)
const text = computed(() => (has.value ? `${formatCompactCount(props.limit as number)}${props.unit ? `/${props.unit}` : ''}` : ''))
</script>

<template>
  <Badge v-if="has && hot" class="wb-limit-badge gap-1" variant="outline" size="sm" tone="danger" data-limit="set">
    <FaIcon :icon="faTriangleExclamation" />
    {{ text }}
    <span class="sr-only">near limit</span>
  </Badge>
  <span v-else-if="has" class="tabular-nums" data-limit="set">{{ text }}</span>
  <span v-else class="text-muted-foreground" data-limit="none"><span aria-hidden="true">—</span><span class="sr-only">no limit</span></span>
</template>
