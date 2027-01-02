import { expect, test } from '@playwright/test'
import type { Page } from '@playwright/test'

async function open(page: Page, scenario: string, width = 1440, height = 900): Promise<void> {
  await page.setViewportSize({ width, height })
  await page.addInitScript(() => sessionStorage.setItem('llmgwAdminKey', 'e2e-dummy-key'))
  await page.goto(`/admin/?mock=${scenario}#overview`)
  await expect(page.getByRole('region', { name: 'Traffic by model' }).locator('svg').first()).toBeVisible()
}

test('verdict panel shows three rows, the rest on demand, in keyboard order', async ({ page }) => {
  await open(page, 'breaker-open')
  const list = page.getByRole('list', { name: 'Needs attention' })
  const rows = list.getByRole('button')
  await expect(rows).toHaveCount(3)
  expect((await rows.first().boundingBox())?.height).toBeCloseTo(36, 0)
  const toggle = page.getByRole('button', { name: /^Show all \d+$/ })
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  const total = Number((await toggle.innerText()).replace(/\D/g, ''))
  await toggle.click()
  await expect(rows).toHaveCount(total)
  await expect(page.getByRole('button', { name: 'Show fewer' })).toHaveAttribute('aria-expanded', 'true')
  await expect(rows.last()).toHaveAttribute('data-severity', 'info')
  await rows.first().focus()
  await page.keyboard.press('Tab')
  await expect(rows.nth(1)).toBeFocused()
})

test('verdict, tiles and chart top are above the fold', async ({ page }) => {
  await open(page, 'breaker-open')
  const chart = await page.getByRole('region', { name: 'Traffic by model' }).locator('svg').first().boundingBox()
  expect(chart!.y).toBeLessThan(900 - 100)
})

test('tiles are equal, sparklines span them and the errors tile has none', async ({ page }) => {
  await open(page, 'live')
  const tiles = page.getByRole('group', { name: 'Key metrics' }).locator('[data-slot=kpi-tile]')
  await expect(tiles).toHaveCount(4)
  const boxes = await Promise.all([0, 1, 2, 3].map(async (i) => (await tiles.nth(i).boundingBox())!))
  expect(new Set(boxes.map((b) => Math.round(b.height))).size).toBe(1)
  const spark = (await tiles.first().locator('[data-slot=sparkline]').boundingBox())!
  expect(Math.abs(spark.width - boxes[0].width)).toBeLessThanOrEqual(2)
  expect(Math.abs(spark.y + spark.height - (boxes[0].y + boxes[0].height))).toBeLessThanOrEqual(2)
  await expect(tiles.nth(3).locator('[data-slot=sparkline]')).toHaveCount(0)
})

test('the current day is noted, not plotted', async ({ page }) => {
  await open(page, 'live')
  await expect(page.getByRole('region', { name: 'Traffic by model' }).getByText(/^Today so far: .+\. Not plotted\.$/)).toBeVisible()
})

test('a phone shows two tile columns, no share column and no horizontal scroll', async ({ page }) => {
  await open(page, 'breaker-open', 390, 844)
  const tiles = page.getByRole('group', { name: 'Key metrics' }).locator('[data-slot=kpi-tile]')
  const [a, b] = [(await tiles.nth(0).boundingBox())!, (await tiles.nth(1).boundingBox())!]
  expect(Math.round(a.y)).toBe(Math.round(b.y))
  expect((await page.getByRole('list', { name: 'Needs attention' }).getByRole('button').first().boundingBox())?.height).toBeCloseTo(44, 0)
  await expect(page.getByRole('table', { name: 'Top users by requests' }).getByRole('columnheader', { name: 'Share' })).toBeHidden()
  await page.setViewportSize({ width: 320, height: 700 })
  expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBe(0)
})
