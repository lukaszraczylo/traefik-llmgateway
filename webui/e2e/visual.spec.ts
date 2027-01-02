import { mkdirSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'

import { expect, test } from '@playwright/test'
import type { Page } from '@playwright/test'

import { PAGE_IDS } from '../src/lib/pages'
import { collectConsoleErrors, expandPanelViewport, runChecks } from './checks'

const SCENARIOS = ['live', 'empty', 'limits-hot', 'breaker-open', 'redis-down', 'auth-401', 'huge'] as const
const VIEWPORTS = {
  desktop: { width: 1440, height: 900 },
  phone: { width: 390, height: 844 },
} as const
const THEMES = ['light', 'dark'] as const
const KEY_STORAGE = 'llmgwAdminKey'
const OUT = join(import.meta.dirname, '..', '.screenshots')
const SETTLE_MS = 600

interface UsageSample {
  id: string
  requestsPerMinute: number
  limits?: { requestsPerMinute?: number }
  memberLimits?: unknown
}

/** The user closest to its per-minute request limit: under limits-hot this is a paced user. */
function hottestUser(users: UsageSample[]): string {
  const fill = (u: UsageSample) => (u.limits?.requestsPerMinute ? u.requestsPerMinute / u.limits.requestsPerMinute : 0)
  return [...users].sort((a, b) => fill(b) - fill(a))[0].id
}

async function sampleIds(page: Page, scenario: string): Promise<Record<string, string>> {
  const headers = { 'x-api-key': 'e2e-dummy-key', 'x-mock-scenario': scenario }
  const get = async (path: string) => (await page.request.get(`/admin/api/${path}`, { headers })).json()
  const [usage, catalog, targets] = await Promise.all([get('usage'), get('catalog'), get('targets')])
  const memberGroup = usage.groups.find((g: UsageSample) => g.memberLimits) ?? usage.groups[0]
  return {
    user: `user:${encodeURIComponent(scenario === 'limits-hot' ? hottestUser(usage.users) : usage.users[0].id)}`,
    group: `group:${encodeURIComponent(memberGroup.id)}`,
    model: `model:${encodeURIComponent(catalog.providers[0].models[0].id)}`,
    'routed-model': `model:${encodeURIComponent(catalog.routers[0].tiers[0].models[0])}`,
    'provider-degraded': `provider:${encodeURIComponent('amd')}`,
    'provider-open': `provider:${encodeURIComponent('alibaba')}`,
    router: `router:${encodeURIComponent(catalog.routers[0].name)}`,
    'target-callers': `target:${encodeURIComponent('mcp/readitall')}`,
    'router-uni': `router:${encodeURIComponent(catalog.routers[1].name)}`,
    target: `target:${encodeURIComponent(targets.mcpServers[0] ? `mcp/${targets.mcpServers[0].name}` : `agent/${targets.agents[0].name}`)}`,
  }
}

const PANEL_PAGES: Array<{ page: (typeof PAGE_IDS)[number]; kind: string; scenario?: string }> = [
  { page: 'users', kind: 'user' },
  { page: 'users', kind: 'user', scenario: 'limits-hot' },
  { page: 'users', kind: 'group', scenario: 'limits-hot' },
  { page: 'models', kind: 'model' },
  { page: 'models', kind: 'routed-model' },
  { page: 'models', kind: 'provider-degraded' },
  { page: 'models', kind: 'provider-open', scenario: 'breaker-open' },
  { page: 'routers', kind: 'router' },
  { page: 'routers', kind: 'router', scenario: 'router-escalations' },
  { page: 'routers', kind: 'router-uni' },
  { page: 'targets', kind: 'target' },
  { page: 'targets', kind: 'target-callers' },
]

async function visit(page: Page, hash: string, scenario: string, theme: string): Promise<void> {
  await page.addInitScript(
    ([k, t]) => {
      sessionStorage.setItem(k, 'e2e-dummy-key')
      localStorage.setItem('pd-theme', JSON.stringify({ mode: t }))
    },
    [KEY_STORAGE, theme],
  )
  await page.emulateMedia({ colorScheme: theme as 'light' | 'dark' })
  await page.goto(`/admin/?mock=${scenario}${hash}`)
  await page.waitForLoadState('networkidle').catch(() => undefined)
  await page.waitForTimeout(SETTLE_MS)
}

async function exercise(page: Page, label: string, hash: string, scenario: string, viewport: keyof typeof VIEWPORTS, theme: string): Promise<void> {
  const errors = collectConsoleErrors(page, scenario)
  const diag = { navigationsAfterSettle: 0, crashed: false }
  page.on('crash', () => (diag.crashed = true))
  await visit(page, hash, scenario, theme)
  page.on('framenavigated', () => diag.navigationsAfterSettle++)
  mkdirSync(OUT, { recursive: true })
  const name = `${label}-${scenario}-${viewport}-${theme}`
  await page.screenshot({ path: join(OUT, `${name}.png`), fullPage: true })
  // Panels are measured and captured whole: a Sheet scrolls inside the viewport, which fullPage cannot see.
  const hiddenAfterExpand = await expandPanelViewport(page)
  if (hiddenAfterExpand !== null) {
    await page.locator('[data-panel-scroll]').screenshot({ path: join(OUT, `${name}-full.png`) })
    expect.soft(hiddenAfterExpand, `${name}: panel still scrolls after expanding the viewport`).toBe(0)
  }
  const results = await runChecks(page, errors())
  mkdirSync(join(OUT, 'results'), { recursive: true })
  writeFileSync(join(OUT, 'results', `${name}.json`), JSON.stringify({ label, scenario, viewport, theme, results, diag }))
  for (const r of results) expect.soft(r.ok, `${r.name}: ${r.detail}`).toBe(true)
}

for (const id of PAGE_IDS) {
  for (const scenario of SCENARIOS) {
    for (const [vp, size] of Object.entries(VIEWPORTS)) {
      for (const theme of THEMES) {
        test(`${id} ${scenario} ${vp} ${theme}`, async ({ page }) => {
          await page.setViewportSize(size)
          await exercise(page, id, `#${id}`, scenario, vp as keyof typeof VIEWPORTS, theme)
        })
      }
    }
  }
}

for (const { page: pageId, kind, scenario = 'live' } of PANEL_PAGES) {
  for (const [vp, size] of Object.entries(VIEWPORTS)) {
    for (const theme of THEMES) {
      test(`${pageId} panel ${kind} ${scenario} ${vp} ${theme}`, async ({ page }) => {
        await page.setViewportSize(size)
        const sel = (await sampleIds(page, scenario))[kind]
        await exercise(page, `${pageId}-panel-${kind}`, `#${pageId}?sel=${encodeURIComponent(sel)}`, scenario, vp as keyof typeof VIEWPORTS, theme)
      })
    }
  }
}

// The limits snippet form inside the user panel, opened.
for (const [vp, size] of Object.entries(VIEWPORTS)) {
  for (const theme of THEMES) {
    test(`users panel snippet limits-hot ${vp} ${theme}`, async ({ page }) => {
      await page.setViewportSize(size)
      const sel = (await sampleIds(page, 'limits-hot')).user
      await visit(page, `#users?sel=${encodeURIComponent(sel)}`, 'limits-hot', theme)
      await page.getByRole('button', { name: 'Generate limits snippet' }).click()
      await page.getByLabel('Requests/minute').fill('45')
      const snippet = page.locator('pre', { hasText: 'requestsPerMinute' })
      await snippet.scrollIntoViewIfNeeded()
      await expect(snippet).toBeVisible()
      const name = `users-panel-snippet-limits-hot-${vp}-${theme}`
      mkdirSync(OUT, { recursive: true })
      await page.screenshot({ path: join(OUT, `${name}.png`), fullPage: true })
      const results = await runChecks(page, [])
      for (const r of results) expect.soft(r.ok, `${r.name}: ${r.detail}`).toBe(true)
    })
  }
}

// The Change helper sheet, deep-linked onto a form: captured whole like the entity panels.
for (const form of ['router', 'limits', 'provider'] as const) {
  for (const [vp, size] of Object.entries(VIEWPORTS)) {
    for (const theme of THEMES) {
      test(`config helper ${form} live ${vp} ${theme}`, async ({ page }) => {
        await page.setViewportSize(size)
        await exercise(page, `config-helper-${form}`, `#config?sel=helper:${form}`, 'live', vp as keyof typeof VIEWPORTS, theme)
        await expect(page.locator('[data-panel-kind="helper"]')).toHaveAttribute('data-panel-id', form)
        await expect(page.getByRole('button', { name: 'Smart router', pressed: form === 'router' })).toBeVisible()
      })
    }
  }
}

// The two forms that read the running config, filled in: the states an operator actually sees.
for (const [vp, size] of Object.entries(VIEWPORTS)) {
  for (const theme of THEMES) {
    test(`config helper filled ${vp} ${theme}`, async ({ page }) => {
      await page.setViewportSize(size)
      const capture = async (label: string) => {
        await expandPanelViewport(page)
        mkdirSync(OUT, { recursive: true })
        await page.locator('[data-panel-scroll]').screenshot({ path: join(OUT, `${label}-${vp}-${theme}.png`) })
        for (const r of await runChecks(page, [])) expect.soft(r.ok, `${label} ${r.name}: ${r.detail}`).toBe(true)
        await page.setViewportSize(size)
      }

      await visit(page, '#config?sel=helper:router', 'live', theme)
      await page.getByLabel(/Router name/).fill('smartrouter/gx10')
      await expect(page.getByText('This router exists.')).toBeVisible()
      await expect(page.locator('pre', { hasText: 'smartRouters' })).toContainText('calibration')
      await capture('config-helper-router-existing')

      await page.getByRole('button', { name: 'Provider', exact: true }).click()
      const key = page.getByLabel(/API key reference/)
      await page.getByLabel('Provider name').fill('newlocal')
      await key.fill('plain-value-not-a-reference')
      await expect(key).toHaveValue('')
      await expect(page.locator('[data-panel-kind="helper"]').getByRole('alert')).toContainText('env:NAME')
      expect(await page.locator('[data-panel-kind="helper"]').innerHTML()).not.toContain('plain-value-not')
      await expect(page.locator('[data-panel-kind="helper"] pre')).toHaveCount(0)
      await capture('config-helper-provider-refused')

      await key.pressSequentially('env:NEWLOCAL_API_KEY')
      await page.getByLabel(/Base URL/).fill('http://vllm.internal:8000')
      await page.getByLabel(/^Models/).fill('qwen3-32b, org/embed')
      await page.getByLabel('Discover models from the provider').check()
      const snippet = page.locator('pre', { hasText: 'providers' })
      await expect(snippet).toContainText('apiKey: "env:NEWLOCAL_API_KEY"')
      await expect(snippet).toContainText('discovery: true')
      await capture('config-helper-provider-filled')
    })
  }
}

test('config helper router keeps a typed draft around an existing name', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  await visit(page, '#config?sel=helper:router', 'live', 'light')
  await page.getByLabel('Tier 1 name').fill('typed')
  const name = page.getByLabel(/Router name/)
  await name.fill('smartrouter/gx10')
  await expect(page.getByLabel('Tier 1 name')).not.toHaveValue('typed')
  await name.fill('brand-new')
  await expect(page.getByLabel('Tier 1 name')).toHaveValue('typed')
})

test('config helper provider refuses a configured name', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  const headers = { 'x-api-key': 'e2e-dummy-key', 'x-mock-scenario': 'live' }
  const { config } = await (await page.request.get('/admin/api/config', { headers })).json()
  await visit(page, '#config?sel=helper:provider', 'live', 'light')
  await page.getByLabel('Provider name').fill(Object.keys(config.providers)[0])
  await expect(page.locator('[data-panel-kind="helper"]').getByRole('alert')).toContainText('already configured')
  await expect(page.locator('[data-panel-kind="helper"] pre')).toHaveCount(0)
})

for (const form of ['router', 'provider'] as const) {
  test(`config helper ${form} builds no snippet when the config cannot be read`, async ({ page }) => {
    await page.setViewportSize(VIEWPORTS.desktop)
    await page.route('**/admin/api/config', (route) => route.fulfill({ status: 500, body: '{}' }))
    await visit(page, `#config?sel=helper:${form}`, 'live', 'light')
    const panel = page.locator('[data-panel-kind="helper"]')
    await expect(panel.getByRole('alert')).toContainText('No snippet is built')
    await expect(panel.locator('input')).toHaveCount(0)
  })
}

// Config warnings show as callouts above the viewer; the global banner steps aside on this page.
for (const [vp, size] of Object.entries(VIEWPORTS)) {
  for (const theme of THEMES) {
    test(`config warnings config-warnings ${vp} ${theme}`, async ({ page }) => {
      await page.setViewportSize(size)
      await exercise(page, 'config-warnings', '#config', 'config-warnings', vp as keyof typeof VIEWPORTS, theme)
      await expect(page.getByTestId('config-warnings').getByText('Config warning')).toHaveCount(5)
      await expect(page.getByRole('button', { name: /configuration warning details/ })).toHaveCount(0)
    })
  }
}

// Opening and closing the helper from the header moves the hash, and Back closes it.
test('config change helper opens from the header and Back closes it', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  await visit(page, '#config', 'live', 'light')
  await page.getByRole('button', { name: 'Change helper' }).click()
  await expect(page).toHaveURL(/#config\?.*sel=helper(%3A|:)limits/)
  await page.getByRole('button', { name: 'Smart router' }).click()
  await expect(page).toHaveURL(/sel=helper(%3A|:)router/)
  await page.goBack()
  await expect(page.locator('[data-panel-kind="helper"]')).toHaveCount(0)
})

// A toast raised while the helper Sheet is open must be the topmost element at its centre, not hidden behind the overlay.
test('toast stacks above an open sheet', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  await visit(page, '#config', 'live', 'light')
  await page.getByRole('button', { name: 'Change helper' }).click()
  await page.getByRole('button', { name: 'New user' }).click()
  await page.getByRole('button', { name: 'Generate' }).click()
  const toast = page.getByText('Generated a new API key.')
  await expect(toast).toBeVisible()
  const topmost = await toast.evaluate((el) => {
    const r = el.getBoundingClientRect()
    const hit = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2)
    return hit === el || el.contains(hit)
  })
  expect(topmost).toBe(true)
  await expect(page.locator('[data-panel-kind="helper"]')).toBeVisible()
})

test('config page starts compact on desktop', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  await visit(page, '#config', 'live', 'light')
  const height = await page.evaluate(() => document.documentElement.scrollHeight)
  expect(height).toBeLessThan(2500)
})

test('config clears an unknown helper sel with replace', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  await visit(page, '#config', 'live', 'light')
  const before = await page.evaluate(() => history.length)
  await page.goto(page.url().replace(/#.*/, '#config?sel=helper:bogus'))
  await expect(page).not.toHaveURL(/sel=/)
  await expect(page.locator('[data-panel-kind="helper"]')).toHaveCount(0)
  expect(await page.evaluate(() => history.length)).toBeLessThanOrEqual(before + 1)
})

// Smoke check only: the page never renders secret-shaped strings. The real redaction guard is the Go side
// (admin_config_test.go, nonSecretConfigKeys); a fixture that redacts would test the mock, not the product.
test('config sections fold and filter, and the page shows no secret-shaped strings', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  await visit(page, '#config', 'live', 'light')
  const providers = page.getByRole('region', { name: 'providers', exact: true })
  const toggle = providers.getByRole('button', { name: /providers/ }).first()
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await expect(providers.getByText('baseUrl')).toHaveCount(0)
  await toggle.click()
  await expect(providers.getByText('baseUrl').first()).toBeVisible()
  await page.getByRole('button', { name: 'Collapse all' }).click()
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await page.getByRole('button', { name: 'Expand all' }).click()
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  await page.getByLabel('Filter config sections').fill('redis')
  await expect(page.getByRole('region', { name: 'redis', exact: true })).toBeVisible()
  await expect(page.getByRole('region', { name: 'providers', exact: true })).toHaveCount(0)
  const body = await page.locator('main').innerText()
  expect(body).not.toMatch(/sk-[A-Za-z0-9]{8,}/)
})

// Compare mode: tiles show a delta and the chart adds a dashed previous-period series.
for (const theme of THEMES) {
  test(`overview-cmp live desktop ${theme}`, async ({ page }) => {
    await page.setViewportSize(VIEWPORTS.desktop)
    await exercise(page, 'overview-cmp', '#overview?cmp=prev', 'live', 'desktop', theme)
    await expect(page.locator('text=Previous period >> visible=true').first()).toBeVisible()
  })
}

// 48h has no model detail: the page shows the plain ranking.
for (const scenario of ['live', 'empty'] as const) {
  for (const [vp, size] of Object.entries(VIEWPORTS)) {
    for (const theme of THEMES) {
      test(`usage-48h ${scenario} ${vp} ${theme}`, async ({ page }) => {
        await page.setViewportSize(size)
        await exercise(page, 'usage-48h', '#usage?range=48h', scenario, vp as keyof typeof VIEWPORTS, theme)
      })
    }
  }
}

for (const theme of THEMES) {
  test(`usage-cmp live desktop ${theme}`, async ({ page }) => {
    await page.setViewportSize(VIEWPORTS.desktop)
    await exercise(page, 'usage-cmp', '#usage?cmp=prev', 'live', 'desktop', theme)
    await expect(page.locator('text=Previous period >> visible=true').first()).toBeVisible()
  })
}

// Only alibaba at 14d and 30d carries TTFB points in the fixtures: the chart must draw, not fall back to the empty state.
for (const theme of THEMES) {
  test(`reliability-ttfb live desktop ${theme}`, async ({ page }) => {
    await page.setViewportSize(VIEWPORTS.desktop)
    await exercise(page, 'reliability-ttfb', '#reliability?range=30d&provider=alibaba', 'live', 'desktop', theme)
    const chart = page.getByTestId('ttfb-chart')
    await expect(chart).toBeVisible()
    // The fixture has two isolated points, drawn as markers; a line needs adjacent points.
    expect(await chart.locator('svg path, svg circle').count()).toBeGreaterThan(0)
    await expect(page.getByText('No latency samples in this range')).toHaveCount(0)
  })
}

// Month ranges clamp to 30 days; the page says so.
for (const theme of THEMES) {
  test(`reliability-3mo live desktop ${theme}`, async ({ page }) => {
    await page.setViewportSize(VIEWPORTS.desktop)
    await exercise(page, 'reliability-3mo', '#reliability?range=3mo', 'live', 'desktop', theme)
    await expect(page.getByTestId('clamped-range')).toBeVisible()
  })
}

// Events with a filter set in the hash: the chips show and the feed narrows. Also the Reliability handoff param.
const EVENT_FILTER_HASHES = { 'events-filter': '#events?kind=upstream&route=chat', 'events-provider': '#events?provider=alibaba' } as const
for (const [label, hash] of Object.entries(EVENT_FILTER_HASHES)) {
  for (const [vp, size] of Object.entries(VIEWPORTS)) {
    for (const theme of THEMES) {
      test(`${label} live ${vp} ${theme}`, async ({ page }) => {
        await page.setViewportSize(size)
        await exercise(page, label, hash, 'live', vp as keyof typeof VIEWPORTS, theme)
        await expect(page.getByRole('group', { name: /filter/i }).first()).toBeVisible()
        await expect(page.getByText(label === 'events-filter' ? /Kind.*Upstream error/i : /Provider.*alibaba/i).first()).toBeVisible()
      })
    }
  }
}

test('events pause and resume the live tail', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  let polls = 0
  page.on('request', (r) => r.url().includes('/admin/api/events') && polls++)
  await visit(page, '#events', 'live', 'light')
  const status = page.getByTestId('events-live-status')
  await expect(status).toContainText('Live')
  await page.getByRole('button', { name: 'Pause' }).click()
  await expect(status).toContainText('Paused')
  const paused = polls
  await page.waitForTimeout(6500)
  expect(polls, 'no events request while paused').toBe(paused)
  await page.getByRole('button', { name: 'Resume' }).click()
  await expect(status).toContainText('Live')
  await expect.poll(() => polls).toBeGreaterThan(paused)
})

test('events rows are capped and show more', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  // Identical events share a row, so make every message distinct to exceed the row cap.
  await page.route('**/admin/api/events**', async (route) => {
    const res = await route.fetch()
    const body = await res.json()
    body.events = body.events.map((e: { message: string }, i: number) => ({ ...e, message: `${e.message} #${i}` }))
    await route.fulfill({ response: res, json: body })
  })
  await visit(page, '#events', 'huge', 'light')
  const rows = page.getByRole('table', { name: 'Events' }).getByTestId('event-row')
  expect(await rows.count()).toBeLessThanOrEqual(50)
  await page.getByRole('button', { name: /Show \d+ more/ }).click()
  expect(await rows.count()).toBeGreaterThan(50)
})

test('filter-by in a user panel opens usage scoped to that user', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  const sel = (await sampleIds(page, 'live')).user
  await visit(page, `#users?sel=${encodeURIComponent(sel)}`, 'live', 'light')
  await page.getByRole('button', { name: /^Filter usage by user / }).click()
  await expect(page).toHaveURL(/#usage\?.*scope=user%3A/)
})

test('burn-down without spend says so instead of drawing a zero axis', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  await page.route('**/admin/api/overview**', async (route) => {
    const res = await route.fetch()
    const body = await res.json()
    body.groups = body.groups.map((g: { limits: object }) => ({ ...g, limits: { ...g.limits, costPerMonthUSD: 25 } }))
    await route.fulfill({ response: res, json: body })
  })
  await page.route('**/admin/api/usage/series**', async (route) => {
    const res = await route.fetch()
    const body = await res.json()
    body.series = body.series.map((s: { points: number[] }) => ({ ...s, points: s.points.map(() => 0) }))
    await route.fulfill({ response: res, json: body })
  })
  const group = decodeURIComponent((await sampleIds(page, 'live')).group.replace(/^group:/, ''))
  await visit(page, `#usage?scope=group:${encodeURIComponent(group)}`, 'live', 'light')
  await expect(page.getByRole('region', { name: 'Burn-down' })).toContainText('No spend this month')
})

test('user rows show a daily trend', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  await visit(page, '#users', 'live', 'light')
  await expect(page.getByRole('table', { name: 'Users and groups' }).getByRole('img', { name: /last 14 days/ }).first()).toBeVisible()
})

// A caller that is a configured user opens its panel; "gateway-probe" is not a user and stays plain text.
test('target panel callers link only known users', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  const sel = (await sampleIds(page, 'live'))['target-callers']
  await visit(page, `#targets?sel=${encodeURIComponent(sel)}`, 'live', 'light')
  const callers = page.getByRole('list', { name: 'Top callers' })
  await expect(callers.getByText('gateway-probe')).toBeVisible()
  await expect(callers.getByRole('button', { name: /^gateway-probe/ })).toHaveCount(0)
  await callers.getByRole('button', { name: /^user-01/ }).click()
  await expect(page).toHaveURL(/#users\?.*sel=user%3Auser-01/)
})

// The provider picked on Reliability opens its panel on the Models page.
test('reliability provider detail opens the provider panel', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  await visit(page, '#reliability', 'breaker-open', 'light')
  const first = page.getByRole('list', { name: 'Providers' }).getByRole('button').first()
  await first.click()
  await expect(first).toHaveAttribute('aria-current', 'true')
  await page.getByRole('button', { name: 'Provider details' }).click()
  await expect(page).toHaveURL(/#models\?.*sel=provider%3A/)
  await expect(page.locator('[data-panel-kind="provider"]')).toBeVisible()
})

// The group panel's "Show all" link filters the tree to exact members, not a substring match.
test('group member link filters users by exact group', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  const group = decodeURIComponent((await sampleIds(page, 'live')).group.replace(/^group:/, ''))
  await visit(page, `#users?group=${encodeURIComponent(group)}`, 'live', 'light')
  await expect(page.getByRole('button', { name: `Clear group filter ${group}` })).toBeVisible()
  const cells = page.getByRole('table', { name: 'Users and groups' }).getByRole('row')
  expect(await cells.count()).toBeGreaterThan(1)
})

// The group filter chip is a button; an unimported one renders unstyled.
for (const [vp, size] of Object.entries(VIEWPORTS)) {
  for (const theme of THEMES) {
    test(`users group filter ${vp} ${theme}`, async ({ page }) => {
      await page.setViewportSize(size)
      const group = decodeURIComponent((await sampleIds(page, 'live')).group.replace(/^group:/, ''))
      await exercise(page, 'users-group-filter', `#users?group=${encodeURIComponent(group)}`, 'live', vp as keyof typeof VIEWPORTS, theme)
      await expect(page.getByRole('button', { name: `Clear group filter ${group}` })).toHaveAttribute('data-slot', 'button')
    })
  }
}

// Under redis-down the usage counters read "—", never 0.
test('users page shows unavailable usage when the store is down', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  await visit(page, '#users', 'redis-down', 'light')
  const row = page.getByRole('table', { name: 'Users and groups' }).getByRole('row').nth(1)
  await expect(row.locator('[title="usage store unavailable"]').first()).toBeVisible()
})

// Events from earlier days carry a date; the unpriced row links to the models search.
test('events show dates for older rows and unpriced rows are clickable', async ({ page }) => {
  await page.setViewportSize(VIEWPORTS.desktop)
  await visit(page, '#events', 'live', 'light')
  const feed = page.getByRole('table', { name: 'Events' })
  const more = page.getByRole('button', { name: /Show \d+ more/ })
  for (let i = 0; i < 4 && (await more.count()) > 0; i++) await more.click()
  await expect(feed.locator('th[scope="rowgroup"]', { hasText: /^[A-Z][a-z]{2} \d+/ }).first()).toBeVisible()
  await page.goto(page.url().replace(/#events.*/, '#events?kind=unpriced'))
  await feed.getByRole('button').first().press('Enter')
  await expect(feed.getByTestId('event-details')).toContainText('Message')
  await feed.getByRole('button', { name: 'Open related page' }).click()
  await expect(page).toHaveURL(/#models\?/)
})
