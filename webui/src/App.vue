<script setup lang="ts">
import type { Component } from 'vue'
import { computed, defineAsyncComponent, onMounted, watch } from 'vue'

import AuthGate from '@/components/AuthGate.vue'
import ConfigWarningsBanner from '@/components/ConfigWarningsBanner.vue'
import PageLoadError from '@/components/PageLoadError.vue'
import ToastViewport from '@/components/ToastViewport.vue'
import { useHashState } from '@/composables/useHashState'
import AppLayout from '@/layout/AppLayout.vue'
import type { PageId } from '@/lib/pages'
import { useAuthStore } from '@/stores/auth'
import { useCatalogStore } from '@/stores/catalog'
import { useConfigStore } from '@/stores/config'
import { useDashboardStore } from '@/stores/dashboard'
import { useNavStore } from '@/stores/nav'
import { resetSessionData } from '@/stores/session'

const auth = useAuthStore()
const catalog = useCatalogStore()
const config = useConfigStore()
const dashboard = useDashboardStore()
const nav = useNavStore()

// useHashState() syncs nav.page/params and the global filters with the URL hash. Call it before the auth gate
// renders: its store writes are safe without a key, so the selection is restored once the reader signs in.
useHashState()

/** One lazily loaded component per PageId, so a session ships only the pages it opens. */
function lazyPage(loader: () => Promise<Component>): Component {
  return defineAsyncComponent({ loader, errorComponent: PageLoadError, timeout: 30_000 })
}

const PAGES: Record<PageId, Component> = {
  overview: lazyPage(() => import('@/pages/OverviewPage.vue')),
  usage: lazyPage(() => import('@/pages/UsagePage.vue')),
  reliability: lazyPage(() => import('@/pages/ReliabilityPage.vue')),
  users: lazyPage(() => import('@/pages/UsersPage.vue')),
  models: lazyPage(() => import('@/pages/ModelsPage.vue')),
  routers: lazyPage(() => import('@/pages/RoutersPage.vue')),
  targets: lazyPage(() => import('@/pages/TargetsPage.vue')),
  events: lazyPage(() => import('@/pages/EventsPage.vue')),
  config: lazyPage(() => import('@/pages/ConfigPage.vue')),
}

const currentPage = computed<Component>(() => PAGES[nav.page])

// A different key may carry different privileges, so never keep the previous key's data on screen.
watch(
  () => auth.apiKey,
  (next, prev) => {
    if (next !== prev) resetSessionData()
  },
)

// Every model-id cell marks an alias from the catalog's alias list, so load it once per key.
watch(
  () => auth.apiKey,
  () => {
    if (auth.isAuthenticated) void catalog.ensureLoaded()
  },
  { immediate: true },
)

onMounted(() => {
  dashboard.startPolling()
})
</script>

<template>
  <div v-if="!auth.isAuthenticated" class="px-4 py-6 sm:px-6 lg:px-8">
    <AuthGate />
  </div>
  <AppLayout v-else>
    <ConfigWarningsBanner v-if="nav.page !== 'config' || (config.error !== '' && !config.data)" :warnings="dashboard.overview?.warnings ?? []" :warnings-dropped="dashboard.overview?.warningsDropped" />
    <component :is="currentPage" />
  </AppLayout>
  <ToastViewport />
</template>
