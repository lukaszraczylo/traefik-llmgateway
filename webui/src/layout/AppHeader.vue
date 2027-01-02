<script setup lang="ts">
import { faBars, faMagnifyingGlass } from '@fortawesome/free-solid-svg-icons'
import { Button, Icon } from '@perfect-design/ui'

import BrandName from '@/layout/BrandName.vue'

defineProps<{ triggerProps: Record<string, string> }>()
const emit = defineEmits<{ toggleSidebar: []; openPalette: [] }>()
</script>

<template>
  <div class="flex w-full items-center gap-2 px-3 py-2 lg:hidden">
    <Button variant="ghost" size="sm" aria-label="Toggle navigation" v-bind="triggerProps" @click="emit('toggleSidebar')">
      <Icon :icon="faBars" size="sm" />
    </Button>
    <BrandName />
    <Button variant="ghost" size="sm" class="ml-auto" aria-label="Search" @click="emit('openPalette')">
      <Icon :icon="faMagnifyingGlass" size="sm" />
    </Button>
  </div>
</template>
