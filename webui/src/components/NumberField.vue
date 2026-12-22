<script setup lang="ts">
import { inputVariants } from '@perfect-design/ui'

// Not type="number": it reports text that is not a number as '', which the helper forms read as blank.
defineProps<{ modelValue: string }>()
const emit = defineEmits<{ 'update:modelValue': [value: string] }>()
const classes = inputVariants()

function onInput(event: Event): void {
  emit('update:modelValue', (event.target as HTMLInputElement).value)
}
</script>

<template>
  <input type="text" inputmode="decimal" :value="modelValue" :class="classes" @input="onInput" />
</template>
