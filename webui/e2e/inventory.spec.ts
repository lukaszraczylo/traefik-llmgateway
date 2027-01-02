import { expect, test } from '@playwright/test'
import type { Page } from '@playwright/test'

const PHONE = 390

async function open(page: Page, hash: string, width = 1440, scenario = 'live'): Promise<void> {
  await page.setViewportSize({ width, height: 900 })
  await page.addInitScript(() => sessionStorage.setItem('llmgwAdminKey', 'e2e-dummy-key'))
  await page.goto(`/admin/?mock=${scenario}${hash}`)
}

const headers = (page: Page, table: string) => page.getByRole('table', { name: table }).getByRole('columnheader').filter({ visible: true })

test('idle users fold behind a toggle, and a sort shows them', async ({ page }) => {
  await open(page, '#users')
  const table = page.getByRole('table', { name: 'Users and groups' })
  const toggle = table.getByRole('button', { name: /\d+ idle today/ }).first()
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await expect(table.getByRole('row', { name: /idle today/ }).first()).not.toContainText('—')
  const folded = await table.locator('tbody tr').count()
  await toggle.press('Enter')
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  expect(await table.locator('tbody tr').count()).toBeGreaterThan(folded)
  await table.getByRole('columnheader', { name: 'Req today' }).getByRole('button').click()
  await expect(table.getByRole('button', { name: /idle today/ })).toHaveCount(0)
})

for (const [hash, table, wanted] of [
  ['#users', 'Users and groups', ['Group / user', 'Req today', 'Limit']],
  ['#targets', 'MCP servers and agents', ['Name', 'Health']],
  ['#routers', 'Smart routers', ['Router', 'Requests']],
  ['#models?tab=prices', 'Pricing health by model', ['Model', 'Requests', 'Cost']],
] as const) {
  test(`phone columns ${hash}`, async ({ page }) => {
    await open(page, hash, PHONE, hash === '#targets' ? 'targets-healthy' : 'live')
    await expect(headers(page, table)).toHaveText([...wanted])
  })
}

test('phone model tables keep model, requests and health', async ({ page }) => {
  await open(page, '#models', PHONE)
  await expect(page.getByRole('table').first().getByRole('columnheader').filter({ visible: true })).toHaveText(['Model', 'Requests', 'Health'])
})

test('providers without models collapse into one last row', async ({ page }) => {
  await page.route('**/admin/api/overview**', async (route) => {
    const res = await route.fetch()
    const body = await res.json()
    body.providers.push({ ...body.providers[0], name: 'zz-empty', health: 'closed', modelRates: {} })
    await route.fulfill({ response: res, json: body })
  })
  await open(page, '#models')
  const provider = page.getByRole('button', { name: 'Open provider zz-empty' })
  const row = page.getByRole('button', { name: /providers? with no models/ })
  await expect(row).toBeVisible()
  await expect(provider).toHaveCount(0)
  await row.click()
  await expect(provider).toBeVisible()
})

test('routers show a tier share', async ({ page }) => {
  await open(page, '#routers')
  const table = page.getByRole('table', { name: 'Smart routers' })
  const cell = table.locator('tbody tr').first().locator('td', { has: page.getByRole('meter') })
  await expect(cell.getByRole('meter')).toHaveCount(3)
  expect(await cell.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(0)
})

test('targets list counters and latency', async ({ page }) => {
  await open(page, '#targets', 1440, 'targets-healthy')
  await expect(headers(page, 'MCP servers and agents')).toHaveText(['Name', 'Kind', 'Health', 'Today', 'This month', 'Latency', 'Host'])
})

test('targets nobody has checked drop the health column and say so', async ({ page }) => {
  await page.route('**/admin/api/targets**', async (route) => {
    const res = await route.fetch()
    const body = await res.json()
    for (const t of [...body.mcpServers, ...body.agents]) t.health = { state: 'unknown', consecutiveFailures: 0 }
    await route.fulfill({ response: res, json: body })
  })
  await open(page, '#targets')
  await expect(page.getByText('No health check has run for these targets yet.')).toBeVisible()
  await expect(headers(page, 'MCP servers and agents').filter({ hasText: 'Health' })).toHaveCount(0)
})

test('model column heads stay in view inside an open group', async ({ page }) => {
  await open(page, '#models', 1280)
  await page.setViewportSize({ width: 1280, height: 500 })
  const head = page.getByRole('table').first().getByRole('columnheader').first()
  await expect(head).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(1280)
  await page.mouse.move(700, 300)
  await page.mouse.wheel(0, 300)
  await expect.poll(async () => (await head.boundingBox())?.y).toBeCloseTo(0, 0)
})

for (const [hash, name] of [
  ['#users', /^Collapse /],
  ['#models', / models$/],
] as const) {
  test(`group chevrons are 24px targets ${hash}`, async ({ page }) => {
    await open(page, hash)
    const box = await page.getByRole('button', { name }).first().boundingBox()
    expect(box?.width).toBeGreaterThanOrEqual(24)
    expect(box?.height).toBeGreaterThanOrEqual(24)
  })
}

test('a sort keeps every user under its own group', async ({ page }) => {
  await open(page, '#users')
  const table = page.getByRole('table', { name: 'Users and groups' })
  // Each row as "g:name" or "u:name", in table order.
  const order = () =>
    table.locator('tbody tr').evaluateAll((rows) =>
      rows.map((r) => {
        const name = r.querySelector('span[title]')?.getAttribute('title') ?? ''
        return `${r.querySelector('button[aria-label^="Collapse"], button[aria-label^="Expand"]') ? 'g' : 'u'}:${name}`
      }),
    )
  const byGroup = (rows: string[]) => {
    const out: Record<string, string[]> = {}
    let group = ''
    // The idle toggle rows carry no title.
    for (const row of rows.filter((r) => r !== 'u:')) {
      if (row.startsWith('g:')) out[(group = row.slice(2))] = []
      else out[group].push(row.slice(2))
    }
    return out
  }
  const idle = table.getByRole('button', { name: /idle today/, expanded: false })
  await expect(idle.first()).toBeVisible()
  while ((await idle.count()) > 0) await idle.first().click()
  const members = (rows: string[]) => Object.fromEntries(Object.entries(byGroup(rows)).map(([g, u]) => [g, [...u].sort()]))
  const unsorted = members(await order())
  for (const header of ['Req today', 'Tokens today', 'Group / user']) {
    const button = table.getByRole('columnheader', { name: header }).getByRole('button')
    for (let click = 0; click < 2; click++) {
      await button.click()
      const rows = await order()
      expect(rows[0].startsWith('g:'), header).toBe(true)
      expect(members(rows), header).toEqual(unsorted)
    }
    await button.click()
  }
  await table.getByRole('columnheader', { name: 'Group / user' }).getByRole('button').click()
  for (const names of Object.values(byGroup(await order()))) expect(names).toEqual([...names].sort((a, b) => a.localeCompare(b, undefined, { numeric: true })))
})

for (const width of [768, 1024]) {
  test(`model names are readable at ${width}`, async ({ page }) => {
    await open(page, '#models', width)
    const names = page.locator('.wb-models .wb-model-name')
    await expect(names.first()).toBeVisible()
    expect(await names.evaluateAll((els) => els.filter((e) => e.scrollWidth > e.clientWidth).length)).toBe(0)
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width)
  })
}

for (const width of [768, 1024]) {
  test(`share and limit are on screen at ${width}`, async ({ page }) => {
    await open(page, '#users', width)
    const table = page.getByRole('table', { name: 'Users and groups' })
    await expect(table).toBeVisible()
    expect(await table.evaluate((t) => t.scrollWidth - t.parentElement!.clientWidth)).toBeLessThanOrEqual(0)
  })
}

test('model tables do not scroll at 320', async ({ page }) => {
  await open(page, '#models', 320)
  const table = page.getByRole('table').first()
  await expect(table).toBeVisible()
  expect(await table.evaluate((t) => t.scrollWidth - t.parentElement!.clientWidth)).toBeLessThanOrEqual(0)
})

for (const [hash, table] of [
  ['#users', 'Users and groups'],
  ['#targets', 'MCP servers and agents'],
] as const) {
  test(`redis down says the counts are unknown ${hash}`, async ({ page }) => {
    await open(page, hash, 1440, 'redis-down')
    await expect(page.getByRole('table', { name: table })).toBeVisible()
    await expect(page.getByText('Usage store unavailable. Counts are unknown.')).toBeVisible()
  })
}

test('redis down keeps the catalogue, ends the usage skeleton and shows no zero attempts', async ({ page }) => {
  await open(page, '#models', 1440, 'redis-down')
  await expect(page.getByRole('table').first()).toBeVisible()
  await expect(page.getByText(/^Usage data is unavailable/)).toBeVisible()
  await expect(page.getByText(/^[1-9]\d* models ·/)).toBeVisible()

  await open(page, '#usage', 1440, 'redis-down')
  const chart = page.getByRole('region', { name: 'Cost over time' })
  await expect(chart.getByRole('alert')).toBeVisible()
  await expect(page.getByRole('group', { name: 'Spend summary' })).toContainText('usage history unavailable')
  await expect(page.getByRole('group', { name: 'Spend summary' })).toContainText('usage store unavailable')
  await expect(page.getByRole('group', { name: 'Spend summary' })).not.toContainText('$0.0000')

  await open(page, '#reliability', 1440, 'redis-down')
  await expect(page.getByRole('region', { name: 'Failure rate' })).toContainText('— attempts')
  await expect(page.getByRole('region', { name: 'Time to first byte' })).not.toContainText('No latency samples')
})

test('a target panel under redis-down reads dashes, not zero', async ({ page }) => {
  await open(page, '#targets?sel=target%3Amcp%2Freaditall', 1440, 'redis-down')
  await expect(page.getByTestId('panel-figures').locator('dd').first()).toHaveText('—')
})

test('the events count survives a filter that matches nothing', async ({ page }) => {
  await open(page, '#events?user=nobody-at-all')
  await expect(page.getByTestId('events-footer')).toContainText(/^0 of \d+ events/)
})

test('a panel opens with focus on itself and returns it to the row', async ({ page }) => {
  await open(page, '#users')
  const row = page.getByRole('table', { name: 'Users and groups' }).locator('tbody tr').nth(1)
  await row.focus()
  await page.keyboard.press('Enter')
  await expect(page.locator('[data-panel-kind="user"]')).toBeFocused()
  await page.keyboard.press('Escape')
  await expect(row).toBeFocused()
})

test('every usage tab is on screen at 320', async ({ page }) => {
  await open(page, '#usage', 320)
  await expect(page.getByRole('tab', { name: 'Savings' })).toBeInViewport({ ratio: 1 })
})
