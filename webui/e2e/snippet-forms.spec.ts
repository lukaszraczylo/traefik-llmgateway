import { mkdirSync } from 'node:fs'
import { join } from 'node:path'

import { expect, test } from '@playwright/test'
import type { Page } from '@playwright/test'

import { expandPanelViewport } from './checks'

const OUT = join(import.meta.dirname, '..', '.screenshots')
const DESKTOP = { width: 1440, height: 900 }
const PRICE = { inputPerM: 1, outputPerM: 2, cachedInputPerM: 0, cacheWritePerM: 0.5 }

async function open(page: Page, hash: string, theme: 'light' | 'dark' = 'light'): Promise<void> {
  await page.setViewportSize(DESKTOP)
  await page.addInitScript((mode) => {
    sessionStorage.setItem('llmgwAdminKey', 'e2e-dummy-key')
    localStorage.setItem('pd-theme', JSON.stringify({ mode }))
  }, theme)
  await page.emulateMedia({ colorScheme: theme })
  await page.goto(`/admin/?mock=live${hash}`)
}

// The mock config has no pricing map, so these tests add one entry.
async function addPrice(page: Page): Promise<void> {
  await page.route('**/admin/api/config', async (route) => {
    const response = await route.fetch()
    const body = await response.json()
    body.config.pricing = { 'p/priced': PRICE }
    await route.fulfill({ response, json: body })
  })
}

const panel = (page: Page) => page.locator('[data-panel-kind="helper"]')
const snippet = (page: Page) => panel(page).locator('pre')

for (const theme of ['light', 'dark'] as const) {
  test(`snippet forms start from the running entry ${theme}`, async ({ page }) => {
    const capture = async (label: string) => {
      await expandPanelViewport(page)
      mkdirSync(OUT, { recursive: true })
      await page.locator('[data-panel-scroll]').screenshot({ path: join(OUT, `snippet-${label}-${theme}.png`) })
      await page.setViewportSize(DESKTOP)
    }
    await addPrice(page)
    await open(page, '#config?sel=helper:grant', theme)
    await page.getByLabel('Group name').selectOption('friends')
    await expect(page.getByLabel(/^Providers/)).toHaveValue('minimax, uni')
    await page.getByLabel(/^Models/).fill('uni/*')
    await expect(snippet(page)).toContainText('providers: [minimax, uni]')
    await expect(snippet(page)).toContainText('requestsPerDay: 3000')
    await expect(panel(page).getByRole('alert')).toHaveCount(0)
    await page.getByLabel(/^Providers/).fill('')
    await expect(panel(page).getByRole('alert')).toContainText('allows everything')
    await expect(panel(page).getByText('to build a snippet')).toHaveCount(0)
    await capture('group')

    await panel(page).getByRole('button', { name: 'Limits', exact: true }).click()
    await page.getByLabel('Group name').selectOption('friends')
    await page.getByLabel(/Per member/).check()
    await expect(page.getByLabel('Requests/day')).toHaveValue('3000')
    await page.getByLabel('Requests/minute').fill('60')
    await expect(snippet(page)).toContainText('requestsPerDay: 3000')
    await expect(snippet(page)).toContainText('startPct: 80')
    await expect(panel(page).getByText('to build a snippet')).toHaveCount(0)
    await capture('limits')

    await panel(page).getByRole('button', { name: 'Pricing', exact: true }).click()
    await page.getByLabel(/Model id/).fill('p/priced')
    await expect(page.getByLabel(/Input price/)).toHaveValue('1')
    await page.getByLabel(/Input price/).fill('4')
    await expect(snippet(page)).toContainText('cachedInputPerM: 0')
    await capture('pricing')

    await panel(page).getByRole('button', { name: 'Smart router' }).click()
    await page.getByLabel(/Router name/).fill('smartrouter/gx10')
    await expect(page.getByLabel(/Target top share/)).toBeVisible()
    await page.getByLabel(/Max attempts/).fill('abc')
    await expect(panel(page).getByRole('alert')).toContainText('Max attempts')
    await capture('router')
  })
}

test('a user from a users file gets a note about what the block replaces', async ({ page }) => {
  await open(page, '#config?sel=helper:limits')
  await page.getByLabel('Target', { exact: true }).selectOption('user')
  await page.getByLabel('User name').selectOption({ index: 1 })
  await page.getByLabel('Requests/day').fill('5')
  await expect(page.getByTestId('replaces-note')).toContainText('whole limits object')
})

test('a new router has no target top share field', async ({ page }) => {
  await open(page, '#config?sel=helper:router')
  await expect(page.getByLabel(/Router name/)).toBeVisible()
  await expect(page.getByLabel(/Target top share/)).toHaveCount(0)
})

test('the user form refuses a name that exists', async ({ page }) => {
  await open(page, '#config?sel=helper:user')
  const headers = { 'x-api-key': 'e2e-dummy-key', 'x-mock-scenario': 'live' }
  const { users } = await (await page.request.get('/admin/api/consumers', { headers })).json()
  await page.getByLabel('Name', { exact: true }).fill(users[0].name)
  await expect(panel(page).getByRole('alert')).toContainText('exists')
})

test('the routers page recovers after a later poll succeeds', async ({ page }) => {
  let broken = true
  await page.route('**/admin/api/catalog*', (route) => (broken ? route.fulfill({ status: 500, body: '{}' }) : route.fallback()))
  await open(page, '#routers')
  await expect(page.getByRole('button', { name: 'Refresh' })).toBeVisible()
  await expect(page.getByRole('table', { name: 'Smart routers' })).toHaveCount(0)
  broken = false
  await page.getByRole('button', { name: 'Refresh' }).click()
  await expect(page.getByRole('table', { name: 'Smart routers' })).toBeVisible()
})
