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

test('phone tables stay tables with 44px rows', async ({ page }) => {
  await open(page, '#users', 390)
  const table = page.getByRole('table', { name: 'Users and groups' })
  await expect(table.getByRole('columnheader').first()).toBeVisible()
  const row = table.locator('tbody tr').first()
  await expect(row).toHaveCSS('display', 'table-row')
  expect((await row.boundingBox())?.height).toBeCloseTo(44, 0)
})

test('a missing limit reads as a dash named "no limit", and a zero share has no bar', async ({ page }) => {
  await open(page, '#users')
  const table = page.getByRole('table', { name: 'Users and groups' })
  await expect(table.locator('[data-limit="none"]').first()).toHaveText('—no limit')
  const zero = table.locator('td.wb-share', { hasText: /^\s*0%\s*$/ }).first()
  await expect(zero).toBeVisible()
  await expect(zero.getByRole('meter')).toHaveCount(0)
})

for (const theme of ['light', 'dark'] as const) {
  test(`chart tones are five distinct colours ${theme}`, async ({ page }) => {
    await open(page, '#overview', 1440, theme)
    await expect(page.locator('h1')).toBeVisible()
    const colours = await page.evaluate(() => {
      const probe = document.body.appendChild(document.createElement('i'))
      return [1, 2, 3, 4, 5].map((n) => {
        probe.style.color = `var(--chart-${n})`
        return getComputedStyle(probe).color
      })
    })
    expect(new Set(colours).size).toBe(5)
  })
}

test('model names stay visible on a phone', async ({ page }) => {
  await open(page, '#models', 390)
  const name = page.locator('.wb-model-name').first()
  await expect(name).toBeVisible()
  expect(await name.evaluate((el) => el.clientWidth)).toBeGreaterThan(40)
})
