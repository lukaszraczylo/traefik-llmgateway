import { onMounted, ref } from 'vue'

import { useConfigStore } from '@/stores/config'

type Lookup = (name: string) => unknown

/**
 * useRunningSection loads one map of the running config for a snippet form, or
 * the whole config when `section` is null, so a form reads it only once.
 * `ready` stays false when the config cannot be read, so no snippet can
 * replace an entry the form never saw. `onLoaded` returns an error or ''.
 */
export function useRunningSection(section: 'providers' | 'smartRouters' | 'pricing' | 'modelMeta' | null, onLoaded?: (entry: Lookup) => string) {
  const config = useConfigStore()
  const entries = ref<Record<string, unknown>>({})
  const ready = ref(false)
  const loadError = ref('')
  const entry: Lookup = (name) => (Object.hasOwn(entries.value, name) ? entries.value[name] : undefined)

  onMounted(async () => {
    await config.fetchConfig()
    if (config.error || !config.data) {
      loadError.value = config.error || 'The running config could not be read.'
      return
    }
    entries.value = ((section ? config.data.config[section] : config.data.config) ?? {}) as Record<string, unknown>
    loadError.value = onLoaded?.(entry) ?? ''
    ready.value = !loadError.value
  })

  return { entries, entry, ready, loadError }
}
