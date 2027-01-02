import { expect, test } from '@playwright/test'
import type { Page } from '@playwright/test'

async function open(page: Page, hash: string, width = 1440, theme: 'light' | 'dark' = 'light'): Promise<void> {
  await page.setViewportSize({ width, height: 900 })
  await page.addInitScript((mode) => {
    sessionStorage.setItem('llmgwAdminKey', 'e2e-dummy-key')
    localStorage.setItem('pd-theme', JSON.stringify({ mode }))
  }, theme)
  await page.emulateMedia({ colorScheme: theme })
  await page.goto(`/admin/?mock=live${hash}`)
}

test('events are grouped by day, with the type named on a phone', async ({ page }) => {
  await open(page, '#events', 390)
  const table = page.getByRole('table', { name: 'Events' })
  await expect(table.getByRole('rowheader').or(table.locator('th[scope="rowgroup"]')).first()).toHaveText(/^(Today|[A-Z][a-z]{2} \d)/)
  const first = table.getByTestId('event-row').first()
  await expect(first.locator('td').first()).toHaveText(/^\d\d:\d\d$/)
  await expect(first.getByRole('button').locator('span.sm\\:hidden').last()).toBeVisible()
  // The subject takes the width the hidden columns leave.
  expect((await first.getByRole('button').boundingBox())?.width).toBeGreaterThan(180)
})

test('config shows one-line sections as rows and jumps from the index', async ({ page }) => {
  await open(page, '#config')
  await expect(page.getByTestId('config-line').first()).toContainText(':')
  const index = page.getByRole('navigation', { name: 'Config sections' })
  await index.getByRole('button', { name: /^providers/ }).click()
  await expect(page.getByRole('region', { name: 'providers', exact: true }).getByRole('button')).toHaveAttribute('aria-expanded', 'true')
})

test('config index is a select on a phone', async ({ page }) => {
  await open(page, '#config', 390)
  await page.getByLabel('Jump to section').selectOption('providers')
  await expect(page.getByRole('region', { name: 'providers', exact: true }).getByRole('button')).toHaveAttribute('aria-expanded', 'true')
})

test('usage folds zero-value models and names the bucket that is not plotted', async ({ page }) => {
  await open(page, '#usage')
  await expect(page.getByTestId('partial-note')).toHaveText(/^Today so far: .+\. Not plotted\.$/)
  const toggle = page.getByRole('button', { name: /^Show [\d,]+ with no cost$/ })
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await toggle.click()
  await expect(page.getByRole('button', { name: /^Hide [\d,]+ with no cost$/ })).toHaveAttribute('aria-expanded', 'true')
})

test('reliability keeps the events button beside the provider details', async ({ page }) => {
  await open(page, '#reliability')
  const detail = page.getByRole('region', { name: 'Provider detail' })
  await expect(detail.getByRole('button', { name: /^Events for / })).toBeVisible()
  // A troubled provider is selected by default, so the busy healthy ones sit behind the toggle.
  await page.getByRole('button', { name: /^Show all \d+ providers$/ }).click()
  await expect(page.getByRole('list', { name: 'Providers' }).getByText(/% of [\d,]+ failed today/).first()).toBeVisible()
})

test('event rows are 36px high on desktop', async ({ page }) => {
  await open(page, '#events')
  const row = page.getByRole('table', { name: 'Events' }).getByTestId('event-row').first()
  await expect(row).toBeVisible()
  expect((await row.boundingBox())?.height).toBeCloseTo(36, 0)
})
