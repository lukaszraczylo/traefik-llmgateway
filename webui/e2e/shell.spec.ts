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

for (const name of ['overview', 'reliability']) {
  test(`${name} toolbar sits on the title row, at the right`, async ({ page }) => {
    await open(page, `#${name}`)
    const title = await page.locator('h1').boundingBox()
    const toolbar = await page.getByRole('toolbar', { name: 'Page filters' }).boundingBox()
    expect(Math.abs(toolbar!.y - title!.y)).toBeLessThan(16)
    expect(toolbar!.x).toBeGreaterThan(title!.x + title!.width)
  })
}

test('a tabbed page keeps its toolbar under the tabs', async ({ page }) => {
  await open(page, '#usage')
  const tabs = await page.getByRole('tablist').boundingBox()
  const toolbar = await page.getByRole('toolbar', { name: 'Page filters' }).boundingBox()
  expect(toolbar!.y).toBeGreaterThanOrEqual(tabs!.y + tabs!.height)
})

test('leaving a page takes its header toolbar with it', async ({ page }) => {
  await open(page, '#overview')
  const toolbar = page.getByRole('toolbar', { name: 'Page filters' })
  await expect(toolbar).toHaveCount(1)
  const nav = page.getByRole('navigation', { name: 'Primary' })
  await nav.getByRole('button', { name: 'Config' }).click()
  await expect(toolbar).toHaveCount(0)
  await nav.getByRole('button', { name: 'Reliability' }).click()
  await expect(toolbar).toHaveCount(1)
})

for (const theme of ['light', 'dark'] as const) {
  test(`pressed toggle and failing badge are visibly marked ${theme}`, async ({ page }) => {
    await open(page, '#overview', 1440, theme)
    const compare = page.getByRole('button', { name: 'vs previous' })
    const border = () => compare.evaluate((el) => getComputedStyle(el).borderTopColor)
    const resting = await border()
    await compare.click()
    await expect(compare).toHaveAttribute('aria-pressed', 'true')
    await expect.poll(border).not.toBe(resting)
    const primary = await page.evaluate(() => {
      const probe = document.body.appendChild(document.createElement('i'))
      probe.style.color = 'var(--primary)'
      return getComputedStyle(probe).color
    })
    await expect(compare).toHaveCSS('border-top-color', primary)

    const link = page.getByRole('button', { name: /Models & providers.*failing/ })
    await expect(link).toBeVisible()
  })
}

test('phone range select and buttons share height and text size', async ({ browser }) => {
  const context = await browser.newContext({ hasTouch: true, isMobile: true })
  const page = await context.newPage()
  await open(page, '#overview', 390)
  const range = page.getByRole('combobox', { name: 'Time range' })
  const compare = page.getByRole('button', { name: 'vs previous' })
  await expect(range).toHaveCSS('font-size', '14px')
  await expect(compare).toHaveCSS('font-size', '14px')
  expect((await range.boundingBox())!.height).toBe((await compare.boundingBox())!.height)
  await context.close()
})

test('page padding and section gap are the spec pixel values', async ({ page }) => {
  await open(page, '#overview')
  const content = page.locator('h1').locator('xpath=ancestor::div[contains(@class,"max-w-")][1]')
  await expect(content).toHaveCSS('padding-left', '24px')
  await expect(content.locator('> *').first()).toHaveCSS('row-gap', '24px')
  await page.setViewportSize({ width: 390, height: 900 })
  await expect(content).toHaveCSS('padding-left', '12px')
})
