<script setup lang="ts">
defineProps<{ title: string }>()
</script>

<template>
  <section class="flex flex-col gap-2 py-3" :aria-label="title">
    <h3 class="text-foreground m-0 text-[13px] font-semibold">{{ title }}</h3>
    <slot />
  </section>
</template>
