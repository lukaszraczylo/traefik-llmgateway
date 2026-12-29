<script setup lang="ts">
import { faCheck, faEye, faEyeSlash, faKey } from '@fortawesome/free-solid-svg-icons'
import { Button, Callout, Card, CardContent, CardDescription, CardHeader, CardTitle, Input } from '@perfect-design/ui'
import { computed, nextTick, onMounted, ref, watch } from 'vue'

import { useAuthStore } from '@/stores/auth'
import { useDashboardStore } from '@/stores/dashboard'

const auth = useAuthStore()
const dashboard = useDashboardStore()
const keyInput = ref('')
const showKey = ref(false)
const keyInputEl = ref<InstanceType<typeof Input> | null>(null)

/** Refuses blank input here: the store's submit() ignores only an empty string. */
const canSubmit = computed(() => keyInput.value.trim() !== '')

function submit(): void {
  const value = keyInput.value
  keyInput.value = ''
  auth.submit(value)
  // Fetch now: without this the dashboard stays blank until the next 5s poll tick.
  void dashboard.refresh()
}

function focusKeyInput(): void {
  void nextTick(() => keyInputEl.value?.$el?.focus())
}

onMounted(focusKeyInput)

// A rejected key remounts AuthGate (submit sets apiKey optimistically), which refocuses as a side effect.
// Watching auth.error keeps refocus if optimistic auth is removed.
watch(() => auth.error, (err) => {
  if (err) focusKeyInput()
})
</script>

<template>
  <div class="mx-auto flex min-h-[70vh] max-w-md flex-col justify-center px-4">
    <Card>
      <CardHeader class="flex flex-col items-center gap-3 text-center">
        <div class="flex size-12 items-center justify-center rounded-full bg-primary/10 text-primary">
          <FontAwesomeIcon :icon="faKey" class="size-5" aria-hidden="true" />
        </div>
        <div class="flex flex-col items-center gap-1">
          <span class="text-xs font-medium text-muted-foreground">LLM Gateway</span>
          <CardTitle class="text-lg font-semibold">Admin key required</CardTitle>
        </div>
        <CardDescription>Enter an admin API key to continue.</CardDescription>
      </CardHeader>
      <CardContent class="flex flex-col gap-4">
        <h2 id="authgate-security-heading" class="sr-only">
          How this key is handled
        </h2>
        <ul aria-labelledby="authgate-security-heading" class="flex flex-col gap-1.5 text-xs text-muted-foreground">
          <li class="flex items-start gap-1.5">
            <FontAwesomeIcon :icon="faCheck" class="mt-0.5 size-3 shrink-0" aria-hidden="true" />
            <span>Kept only in this tab's session storage</span>
          </li>
          <li class="flex items-start gap-1.5">
            <FontAwesomeIcon :icon="faCheck" class="mt-0.5 size-3 shrink-0" aria-hidden="true" />
            <span>Never written to disk</span>
          </li>
          <li class="flex items-start gap-1.5">
            <FontAwesomeIcon :icon="faCheck" class="mt-0.5 size-3 shrink-0" aria-hidden="true" />
            <span>Sent only to this page's own /admin/api/* requests</span>
          </li>
        </ul>
        <form class="flex flex-col gap-3" @submit.prevent="submit">
          <div class="relative">
            <!-- The shake replays because a failed submit remounts this element (see the auth.error
                 watcher). Without the remount it stops silently. -->
            <Input
              ref="keyInputEl"
              v-model="keyInput"
              :type="showKey ? 'text' : 'password'"
              autocomplete="off"
              placeholder="API key"
              aria-label="Admin API key"
              :aria-invalid="!!auth.error"
              :aria-describedby="auth.error ? 'authgate-error' : undefined"
              class="h-10 pr-10"
              :class="{ 'authgate-shake': auth.error }"
            />
            <Button
              type="button"
              variant="ghost"
              size="icon-xs"
              class="absolute top-1/2 right-1.5 -translate-y-1/2 text-muted-foreground hover:text-foreground"
              :aria-label="showKey ? 'Hide key' : 'Show key'"
              @click="showKey = !showKey"
            >
              <FontAwesomeIcon :icon="showKey ? faEyeSlash : faEye" class="size-3.5" aria-hidden="true" />
            </Button>
          </div>
          <Button type="submit" class="h-10 w-full" :disabled="!canSubmit">
            Continue
          </Button>
        </form>
        <Callout v-if="auth.error" id="authgate-error" type="danger" role="alert" title="Authentication failed">{{ auth.error }}</Callout>
      </CardContent>
    </Card>
  </div>
</template>

<style scoped>
/* Applied only while auth.error is set. Scoped CSS because Tailwind ships no shake keyframe. */
@keyframes authgate-shake {
  10%, 90% { transform: translateX(-1px); }
  20%, 80% { transform: translateX(2px); }
  30%, 50%, 70% { transform: translateX(-4px); }
  40%, 60% { transform: translateX(4px); }
}

@media (prefers-reduced-motion: no-preference) {
  .authgate-shake {
    animation: authgate-shake 0.4s ease-in-out;
  }
}
</style>
