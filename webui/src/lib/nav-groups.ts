import {
  faBolt,
  faChartLine,
  faCubes,
  faGaugeHigh,
  faHeartPulse,
  faPlug,
  faRoute,
  faSliders,
  faUsers,
} from '@fortawesome/free-solid-svg-icons'
import type { IconDefinition } from '@fortawesome/free-solid-svg-icons'

import type { PageId } from '@/lib/pages'
import { isProviderInTrouble } from '@/lib/provider-rate'
import type { ProviderTrouble } from '@/lib/provider-rate'

export type NavAlertKey = 'models' | 'targets'

export interface NavItem {
  id: PageId
  label: string
  icon: IconDefinition
  alertKey?: NavAlertKey
}

export interface NavGroup {
  label: string | null
  items: NavItem[]
}

/** Sidebar structure; every PageId appears exactly once. The last group is pinned to the bottom. */
export const NAV_GROUPS: NavGroup[] = [
  {
    label: null,
    items: [
      { id: 'overview', label: 'Overview', icon: faGaugeHigh },
      { id: 'usage', label: 'Usage & spend', icon: faChartLine },
    ],
  },
  {
    label: 'Health',
    items: [
      { id: 'reliability', label: 'Reliability', icon: faHeartPulse },
      { id: 'events', label: 'Events', icon: faBolt },
    ],
  },
  {
    label: 'Gateway',
    items: [
      { id: 'models', label: 'Models & providers', icon: faCubes, alertKey: 'models' },
      { id: 'routers', label: 'Smart routers', icon: faRoute },
      { id: 'targets', label: 'MCP & agents', icon: faPlug, alertKey: 'targets' },
    ],
  },
  {
    label: 'Access',
    items: [{ id: 'users', label: 'Users & groups', icon: faUsers }],
  },
  {
    label: null,
    items: [{ id: 'config', label: 'Config', icon: faSliders }],
  },
]

type OverviewSource = { providers?: Array<ProviderTrouble> } | null
type TargetSource = { mcpServers: Array<TargetState>; agents: Array<TargetState> } | null
type TargetState = { health?: { state?: string } }

/** Sidebar badges: how many providers fail and targets are unhealthy. A key is omitted when nothing is wrong. */
export function navAlerts(overview: OverviewSource, targets: TargetSource): Partial<Record<NavAlertKey, number>> {
  const alerts: Partial<Record<NavAlertKey, number>> = {}
  const providers = (overview?.providers ?? []).filter(isProviderInTrouble).length
  if (providers > 0) alerts.models = providers
  const unhealthy = [...(targets?.mcpServers ?? []), ...(targets?.agents ?? [])].filter((t) => t.health?.state === 'unhealthy').length
  if (unhealthy > 0) alerts.targets = unhealthy
  return alerts
}
