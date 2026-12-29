<script setup lang="ts">
import { faCheck, faCopy, faTriangleExclamation } from '@fortawesome/free-solid-svg-icons'
import { Button } from '@perfect-design/ui'
import { useTemplateRef } from 'vue'

import { useCopyFeedback } from '@/composables/useCopyFeedback'
import { copyText } from '@/lib/clipboard'
import { useToastsStore } from '@/stores/toasts'

/** Text to paste into a file, with a copy button. */
const props = defineProps<{
  /** Shown and copied verbatim, never re-formatted. */
  text: string
  /** A short caption above the block, e.g. "Paste into middleware.yaml" or "Add to the user's users.json line". */
  label?: string
}>()

const preRef = useTemplateRef<HTMLElement>('pre')
const { state, set: setCopyFeedback } = useCopyFeedback()
const toasts = useToastsStore()

async function onCopy(): Promise<void> {
  const result = await copyText(props.text, preRef.value ?? undefined)
  setCopyFeedback(result)
  // Only a failure also raises a toast; success and selection already show on the button.
  if (result === 'failed') toasts.push({ kind: 'error', message: 'Could not copy the snippet.' })
}

const BUTTON_LABEL: Record<typeof state.value, string> = {
  idle: 'Copy',
  copied: 'Copied',
  selected: 'Selected — press ⌘/Ctrl+C',
  failed: 'Copy failed',
}
</script>

<template>
  <div class="flex flex-col gap-1.5">
    <div class="flex items-center justify-between gap-2">
      <span v-if="label" class="text-xs font-medium text-muted-foreground">{{ label }}</span>
      <Button type="button" variant="outline" size="sm" class="ml-auto" @click="onCopy">
        <FontAwesomeIcon
          :icon="state === 'idle' ? faCopy : state === 'failed' ? faTriangleExclamation : faCheck"
          class="size-3.5"
          :class="state === 'failed' ? 'text-destructive' : undefined"
          aria-hidden="true"
        />
        {{ BUTTON_LABEL[state] }}
      </Button>
    </div>
    <pre ref="pre" tabindex="0" class="overflow-x-auto rounded-md border bg-muted p-3 font-mono text-xs select-text whitespace-pre">{{ text }}</pre>
  </div>
</template>
