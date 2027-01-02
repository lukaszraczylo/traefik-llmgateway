<script setup lang="ts">
import { faRoute } from '@fortawesome/free-solid-svg-icons'
import { Icon } from '@perfect-design/ui'
</script>

<template>
  <span class="flex items-center gap-2 text-[15px] font-semibold tracking-tight">
    <Icon :icon="faRoute" size="sm" class="text-primary" />
    LLM Gateway
  </span>
</template>
