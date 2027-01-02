import { mkdirSync } from 'node:fs'

import { expect, test } from '@playwright/test'
import type { Locator, Page } from '@playwright/test'

const OUT = '.screenshots/panels'
const WIDTHS = [1440, 390] as const

const PANELS = [
  { kind: 'user', page: 'users', opener: /Req today/ },
  { kind: 'model', page: 'models', opener: /Success rate/ },
  { kind: 'provider', page: 'models', opener: /p50 TTFB/ },
  { kind: 'router', page: 'routers', opener: /Escalations/ },
  { kind: 'target', page: 'targets', opener: /This month/ },
] as const

/** Waits out the slide-in, so that boxes and shots show the panel at rest. */
async function settle(panel: Locator): Promise<void> {
  await panel.evaluate((el) => Promise.all(el.getAnimations().map((a) => a.finished)))
}

async function open(page: Page, hash: string, width: number, scenario = 'live'): Promise<void> {
  await page.setViewportSize({ width, height: 900 })
  await page.addInitScript(() => sessionStorage.setItem('llmgwAdminKey', 'e2e-dummy-key'))
  await page.goto(`/admin/?mock=${scenario}${hash}`)
}

/** Ids come from the mock data: the first row of each table that opens a panel. */
async function firstId(page: Page, kind: string): Promise<string> {
  return page.evaluate(async (k) => {
    const get = async (path: string) => (await fetch(`/admin/api/${path}`, { headers: { 'x-api-key': 'e2e-dummy-key' } })).json()
    if (k === 'user') return (await get('usage')).users[0].id
    if (k === 'router') return (await get('catalog')).routers[0].name
    if (k === 'target') return `mcp/${(await get('targets')).mcpServers[0].name}`
    const provider = (await get('overview')).providers.find((p: { models: string[] }) => p.models.length > 0)
    return k === 'provider' ? provider.name : `${provider.name}/${provider.models[0]}`
  }, kind)
}

for (const width of WIDTHS) {
  for (const { kind, page: pageId, opener } of PANELS) {
    test(`${kind} panel at ${width}px shows three figures and keeps the keyboard`, async ({ page }) => {
      await open(page, `#${pageId}`, width)
      await expect(page.locator('h1')).toBeVisible()
      const id = await firstId(page, kind)
      await page.goto(`/admin/?mock=live#${pageId}?sel=${encodeURIComponent(`${kind}:${id}`)}`)
      const panel = page.locator(`[data-panel-kind="${kind}"]`)
      await settle(panel)
      const figures = panel.getByTestId('panel-figures')
      await expect(figures.locator('dd')).toHaveCount(3)
      await expect(figures).toContainText(opener)
      // A phone panel takes the whole screen.
      if (width < 640) expect((await panel.boundingBox())?.width).toBeCloseTo(width, 0)
      for (let i = 0; i < 3; i++) await page.keyboard.press('Tab')
      expect(await panel.evaluate((el) => el.contains(document.activeElement))).toBe(true)
      mkdirSync(OUT, { recursive: true })
      await page.waitForLoadState('networkidle')
      await page.screenshot({ path: `${OUT}/${kind}-${width}.png` })
      await page.keyboard.press('Escape')
      await expect(panel).toHaveCount(0)
    })
  }

  test(`model panel at ${width}px: snippet opens above a fixed footer, partial bucket is text`, async ({ page }) => {
    await open(page, '#models', width)
    await expect(page.locator('h1')).toBeVisible()
    const id = await firstId(page, 'model')
    await page.goto(`/admin/?mock=live#models?sel=${encodeURIComponent(`model:${id}`)}`)
    const panel = page.locator('[data-panel-kind="model"]')
    await settle(panel)
    await expect(panel.getByTestId('spark-partial')).toContainText('Not plotted.')
    await expect(panel.getByTestId('spark-figures')).toContainText(/Total .*Peak /)
    const button = panel.getByRole('button', { name: 'Generate metadata snippet' })
    await expect(button).toBeInViewport()
    await button.focus()
    await page.keyboard.press('Enter')
    const snippet = panel.getByTestId('panel-snippet')
    await expect(snippet).toBeFocused()
    const hide = panel.getByRole('button', { name: 'Hide metadata snippet' })
    await expect(hide).toBeInViewport()
    expect((await snippet.boundingBox())!.y).toBeLessThan((await hide.boundingBox())!.y)
    // The snippet is scrolled up into the panel, not left under the fold.
    const scroll = (await panel.locator('[data-panel-scroll]').boundingBox())!
    await expect.poll(async () => (await snippet.boundingBox())!.y - scroll.y).toBeLessThan(scroll.height / 2)
    mkdirSync(OUT, { recursive: true })
    await page.screenshot({ path: `${OUT}/model-snippet-${width}.png` })
  })
}

test('Escape returns focus to the button that opened a panel', async ({ page }) => {
  await open(page, '#reliability', 1440)
  const opener = page.getByRole('button', { name: 'Provider details' })
  await opener.click()
  await expect(page.getByRole('dialog')).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(opener).toBeFocused()
})

test('a provider panel under redis-down reads dashes, not zero requests', async ({ page }) => {
  await open(page, '#models?sel=provider%3Auni', 1440, 'redis-down')
  const models = page.getByRole('list', { name: 'Provider models' })
  await expect(models.getByRole('listitem').first()).toContainText('— req')
  await expect(models).not.toContainText('0 req')
})
