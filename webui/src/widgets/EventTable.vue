<script setup lang="ts">
import { faChevronDown, faChevronRight } from '@fortawesome/free-solid-svg-icons'
import { Button, StatusDot, Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@perfect-design/ui'
import { computed, ref } from 'vue'

import { useEntityLinks } from '@/composables/useEntityLinks'
import { eventLink } from '@/lib/event-link'
import { eventDetails, eventSubject, formatEventTime } from '@/lib/event-feed'
import type { EventGroup } from '@/lib/event-feed'
import { kindLabel } from '@/lib/events-filter'
import { useNavStore } from '@/stores/nav'
import type { AdminEventView } from '@/types/api'

type Tone = 'danger' | 'warning' | 'info' | 'neutral'
const TONE: Record<string, Tone> = {
  rate_limit: 'warning',
  budget: 'warning',
  timeout: 'warning',
  capacity: 'warning',
  store_down: 'danger',
  upstream: 'danger',
  unpriced: 'info',
  paced: 'info',
  router_escalation: 'info',
  router_timeout_fallback: 'warning',
}

const props = defineProps<{ groups: EventGroup[] }>()
const nav = useNavStore()
const { openLink } = useEntityLinks()

const opened = ref(new Set<string>())
function toggle(key: string): void {
  if (!opened.value.delete(key)) opened.value.add(key)
}

// A link back to the page already showing, with nothing to open, would do nothing.
function linkOf(e: AdminEventView) {
  const link = eventLink(e)
  return link && !(link.page === nav.page && !link.sel && !link.params) ? link : null
}

const rows = computed(() => {
  const now = new Date()
  return props.groups.map((g) => ({ ...g, time: formatEventTime(g.event.time, now), link: linkOf(g.event) }))
})
</script>

<template>
  <Table aria-label="Events" class="w-full table-fixed text-sm">
    <TableHeader>
      <TableRow>
        <TableHead class="text-muted-foreground w-24 text-xs font-medium sm:w-32">Time</TableHead>
        <TableHead class="text-muted-foreground hidden w-48 text-xs font-medium sm:table-cell">Type</TableHead>
        <TableHead class="text-muted-foreground text-xs font-medium sm:w-56">Subject</TableHead>
        <TableHead class="text-muted-foreground w-14 text-right text-xs font-medium">Count</TableHead>
        <TableHead class="text-muted-foreground hidden text-xs font-medium lg:table-cell">Detail</TableHead>
      </TableRow>
    </TableHeader>
    <TableBody>
      <template v-for="r in rows" :key="r.key">
        <TableRow class="hover:bg-accent cursor-pointer" data-testid="event-row" @click="toggle(r.key)">
          <TableCell class="text-muted-foreground tabular-nums">{{ r.time }}</TableCell>
          <TableCell class="hidden sm:table-cell">
            <span class="flex items-center gap-2"><StatusDot class="shrink-0" :tone="TONE[r.event.kind] ?? 'neutral'" size="md" />{{ kindLabel(r.event.kind) }}</span>
          </TableCell>
          <TableCell>
            <button
              type="button"
              class="focus-visible:ring-ring flex w-full min-w-0 items-center gap-2 rounded text-left focus-visible:ring-2 focus-visible:outline-none"
              :aria-expanded="opened.has(r.key)"
              :title="`${kindLabel(r.event.kind)}: ${r.event.message}`"
              @click.stop="toggle(r.key)"
            >
              <FontAwesomeIcon :icon="opened.has(r.key) ? faChevronDown : faChevronRight" class="text-muted-foreground size-3 shrink-0" aria-hidden="true" />
              <StatusDot class="shrink-0 sm:hidden" :tone="TONE[r.event.kind] ?? 'neutral'" size="md" />
              <span class="min-w-0 truncate">{{ eventSubject(r.event) }}</span>
            </button>
          </TableCell>
          <TableCell class="text-right tabular-nums" data-numeric>{{ r.count }}</TableCell>
          <TableCell class="text-muted-foreground hidden truncate lg:table-cell">{{ r.event.message }}</TableCell>
        </TableRow>
        <TableRow v-if="opened.has(r.key)" data-testid="event-details">
          <TableCell colspan="5" class="whitespace-normal">
            <div class="flex flex-col gap-2 py-1 pl-5">
              <dl class="m-0 grid grid-cols-[6rem_minmax(0,1fr)] gap-x-3 gap-y-1">
                <template v-for="d in eventDetails(r.event)" :key="d.label">
                  <dt class="text-muted-foreground">{{ d.label }}</dt>
                  <dd class="m-0 min-w-0 break-words whitespace-pre-wrap" :class="d.copyable ? 'font-mono break-all select-all' : ''">{{ d.value }}</dd>
                </template>
              </dl>
              <div v-if="r.link">
                <Button variant="outline" size="sm" @click="openLink(r.link)">Open related page</Button>
              </div>
            </div>
          </TableCell>
        </TableRow>
      </template>
    </TableBody>
  </Table>
</template>
