import { reactive, shallowRef, watch } from 'vue'
import type { Ref } from 'vue'

import { retarget } from '@/lib/retarget'
import type { Target } from '@/lib/retarget'

/**
 * usePrefill keeps a small snippet form in step with the running entry it replaces:
 * `name` says which entry, `current` returns it, or undefined when the form cannot know it.
 * Edit the fields through `target.value.form`, which is deeply reactive.
 */
export function usePrefill<F extends object>(name: () => string, current: () => unknown, fromConfig: (current: unknown) => F, blank: F): Ref<Target<F>> {
  const fresh = (current: unknown) => reactive(fromConfig(current)) as F
  const target = shallowRef<Target<F>>({ form: reactive(blank) as F, draft: null })
  watch(
    () => JSON.stringify([name(), current()]),
    () => (target.value = retarget(target.value, current(), fresh)),
    { immediate: true },
  )
  return target
}
