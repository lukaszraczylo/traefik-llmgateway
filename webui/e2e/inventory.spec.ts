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
