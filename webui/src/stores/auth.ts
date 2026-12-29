import { defineStore } from 'pinia'

import { clearStoredKey, getStoredKey, setStoredKey } from '@/lib/key-storage'

/** Owns the admin key gate. Only the /admin/api/* JSON routes need the key; the GET /admin shell does not. */
export const useAuthStore = defineStore('auth', {
  state: () => ({
    apiKey: getStoredKey(),
    /** Set after a 401/403 (lib/api.ts) or on a still-empty submit. */
    error: '',
  }),
  getters: {
    isAuthenticated: (state): boolean => state.apiKey !== '',
  },
  actions: {
    /** submit stores a newly entered key and clears any prior error. */
    submit(key: string): void {
      if (!key) return
      this.apiKey = key
      this.error = ''
      setStoredKey(key)
    },
    /**
     * Called on 401/403. The caller passes only a failure of the key still stored, so a late request with
     * an old key cannot clear a newer one.
     */
    reject(message: string): void {
      this.apiKey = ''
      this.error = message
      clearStoredKey()
    },
  },
})
