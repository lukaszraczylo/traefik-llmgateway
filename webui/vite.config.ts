import { fileURLToPath, URL } from 'node:url'

import tailwindcss from '@tailwindcss/vite'
import vue from '@vitejs/plugin-vue'
// defineConfig from vitest/config (not 'vite') types the `test` block below.
import { defineConfig } from 'vitest/config'

import { mockAdminApi } from './mock/server.ts'
import { themeBoot } from './vite-plugins/theme-boot.ts'

// MOCK=1 serves /admin/api/* from webui/mock (dev server only; apply: 'serve' keeps it out of vite build).
const useMock = process.env.MOCK === '1'

// Keep identical to adminCSP in ../admin.go: `vite preview` serves the built dist under it so a CSP violation shows up in the browser console.
const ADMIN_CSP =
  "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"

// https://vite.dev/config/
export default defineConfig({
  // admin.go serves this build under /admin, so index.html's asset URLs need this base.
  base: '/admin/',
  plugins: [vue(), tailwindcss(), themeBoot(), ...(useMock ? [mockAdminApi()] : [])],
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url)),
    },
  },
  build: {
    // admin.go's CSP (script-src 'self') blocks the inline module-preload polyfill that Vite adds otherwise.
    modulePreload: { polyfill: false },
  },
  preview: { headers: { 'Content-Security-Policy': ADMIN_CSP } },
  server: {
    // Dev server only: proxy just the API ('/admin' stays with Vite) to a running gateway. Set
    // ADMIN_API_PROXY_TARGET; the default is run-local's port.
    proxy: useMock
      ? undefined
      : {
          '/admin/api': {
            target: process.env.ADMIN_API_PROXY_TARGET ?? 'http://localhost:8080',
            changeOrigin: true,
          },
        },
  },
  test: {
    // No DOM, component or snapshot tests: pure modules and Pinia stores need only 'node'.
    environment: 'node',
    include: ['src/**/*.spec.ts'],
  },
})
