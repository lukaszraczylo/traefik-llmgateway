<script setup lang="ts">
import { faMagnifyingGlass } from '@fortawesome/free-solid-svg-icons'
import { AppShell, Button, Icon, Kbd, SidebarNav, ThemeToggle, Toaster } from '@perfect-design/ui'
import type { SidebarNavGroup } from '@perfect-design/ui'
import { useEventListener } from '@vueuse/core'
import { computed, ref } from 'vue'

import AppHeader from '@/layout/AppHeader.vue'
import BrandName from '@/layout/BrandName.vue'
import CommandPalette from '@/layout/CommandPalette.vue'
import { NAV_GROUPS, navAlerts } from '@/lib/nav-groups'
import type { PageId } from '@/lib/pages'
import { useDashboardStore } from '@/stores/dashboard'
import { useNavStore } from '@/stores/nav'

const nav = useNavStore()
const dashboard = useDashboardStore()

const collapsed = ref(false)
const open = ref(false)
const paletteOpen = ref(false)

const alerts = computed(() => navAlerts(dashboard.overview, dashboard.targets))

const groups = computed<SidebarNavGroup[]>(() =>
  NAV_GROUPS.map((g, i) => ({
    id: `group-${i}`,
    label: g.label ?? undefined,
    items: g.items.map((item) => ({
      id: item.id,
      label: item.label,
      icon: item.icon,
      active: nav.page === item.id,
      badge: item.alertKey ? alerts.value[item.alertKey] : undefined,
    })),
  })),
)

useEventListener(window, 'keydown', (e: KeyboardEvent) => {
  if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
    e.preventDefault()
    paletteOpen.value = !paletteOpen.value
  }
})

function openPalette(): void {
  open.value = false
  paletteOpen.value = true
}

function onNavigate(item: { id?: string }, event: MouseEvent): void {
  event.preventDefault()
  if (item.id) nav.goTo(item.id as PageId)
  open.value = false
}
</script>

<template>
  <AppShell v-model:collapsed="collapsed" v-model:open="open" drawer-breakpoint="lg" sidebar-width="lg" sidebar-label="Primary">
    <template #header="{ toggle, triggerProps }">
      <AppHeader :trigger-props="triggerProps" @toggle-sidebar="toggle" @open-palette="openPalette" />
    </template>
    <template #sidebar>
      <!-- The last group (Config) is pinned to the bottom, above the footer. Every nav badge counts failures; SidebarNav
           has no badge tone or slot, so the tone and the screen-reader word come from its data-slot. -->
      <SidebarNav
        v-model:collapsed="collapsed"
        class="flex min-h-full w-full flex-col [&_[data-slot=sidebar-nav-group]:last-of-type]:mt-auto [&_[data-slot=sidebar-nav-footer]]:mt-0 [&_[aria-current=page]_[data-slot=nav-link-icon]]:text-primary [&_[data-slot=nav-link-badge]>*]:text-destructive [&_[data-slot=nav-link-badge]>*]:after:absolute [&_[data-slot=nav-link-badge]>*]:after:size-px [&_[data-slot=nav-link-badge]>*]:after:overflow-hidden [&_[data-slot=nav-link-badge]>*]:after:whitespace-nowrap [&_[data-slot=nav-link-badge]>*]:after:[clip-path:inset(50%)] [&_[data-slot=nav-link-badge]>*]:after:content-['_failing']"
        :groups="groups"
        :current="nav.page"
        label="Primary"
        @navigate="onNavigate"
      >
        <template #header>
          <div class="flex flex-col gap-2 px-2 pb-2">
            <BrandName />
            <Button variant="outline" size="sm" class="w-full justify-start" aria-label="Search" aria-keyshortcuts="Meta+K" @click="openPalette">
              <Icon :icon="faMagnifyingGlass" size="sm" />
              <span>Search</span>
              <!-- shortcut hint is CSS content so it stays out of the visible text axe compares with the aria-label -->
              <Kbd aria-hidden="true" class="ml-auto after:content-['⌘K']" />
            </Button>
          </div>
        </template>
        <template #footer>
          <div class="flex items-center justify-between gap-2 px-2 pt-2">
            <ThemeToggle />
            <span v-if="dashboard.overview?.version" class="text-muted-foreground text-xs">v{{ dashboard.overview.version }}</span>
          </div>
        </template>
      </SidebarNav>
    </template>
    <div class="mx-auto w-full max-w-[1440px] min-w-0 p-[12px] text-[14px] sm:p-[24px]">
      <slot />
    </div>
  </AppShell>
  <CommandPalette v-model:open="paletteOpen" />
  <Toaster />
</template>
