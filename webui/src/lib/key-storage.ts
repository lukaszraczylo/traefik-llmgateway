// The admin key lives only in this tab's sessionStorage, never in a cookie or localStorage. Every access is
// wrapped: with storage disabled the key is just not kept across a reload.

const KEY_STORAGE = 'llmgwAdminKey'

export function getStoredKey(): string {
  try {
    return sessionStorage.getItem(KEY_STORAGE) ?? ''
  } catch {
    return ''
  }
}

export function setStoredKey(key: string): void {
  try {
    sessionStorage.setItem(KEY_STORAGE, key)
  } catch {
    // Storage unavailable: the key stays in the store for this page load.
  }
}

export function clearStoredKey(): void {
  try {
    sessionStorage.removeItem(KEY_STORAGE)
  } catch {
    // storage unavailable, nothing to clear
  }
}
