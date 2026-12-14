import { expect, type Page } from '@playwright/test'
import { mkdirSync } from 'node:fs'
import { join } from 'node:path'
import { test } from './server'
import { hostileTitle } from './inventory'

async function capture(page: Page, filename: string) {
  const dir = process.env.SCREENSHOT_DIR
  if (!dir) return
  mkdirSync(dir, { recursive: true })
  await page.mouse.move(0, 0)
  await page.screenshot({
    path: join(dir, filename),
    animations: 'disabled',
    fullPage: filename === 'mobile.png',
  })
}

for (const mobile of [false, true]) {
  test.describe(mobile ? 'Mobile' : 'Desktop', () => {
    test.use({
      viewport: mobile ? { width: 390, height: 844 } : { width: 1440, height: 960 },
      isMobile: mobile,
      hasTouch: mobile,
    })
    test('browse the offline inventory', async ({ page, nas }) => {
      const external: string[] = []
      await page.context().route('**/*', (route) => {
        const url = new URL(route.request().url())
        if (url.origin === nas.origin) return route.continue()
        external.push(url.origin)
        return route.abort()
      })
      await page.context().routeWebSocket('**/*', (ws) => {
        external.push(new URL(ws.url()).origin)
        return ws.close()
      })
      await page.goto(nas.origin)
      await page.getByLabel('Username', { exact: true }).fill(nas.username)
      await page.getByLabel('Password', { exact: true }).fill(nas.password)
      const dashboard = page.waitForResponse(nas.origin + '/api/v1/dashboard')
      await page.getByRole('button', { name: 'Sign in', exact: true }).click()
      const response = await dashboard
      expect(response.status()).toBe(200)
      expect((await response.json()).stats.packages).toBe(nas.count)
      await expect(page.getByRole('heading', { name: 'Dashboard', level: 1 })).toBeVisible()
      await expect(page.getByText(String(nas.count), { exact: true }).first()).toBeVisible()
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(
        true,
      )
      await capture(page, mobile ? 'mobile.png' : 'dashboard.png')

      if (mobile) await page.getByRole('button', { name: 'Open navigation' }).click()
      await page.getByRole('link', { name: 'Local Library' }).click()
      const search = page.getByLabel('Search library')
      await expect(page.getByText('Aether Junction', { exact: true }).first()).toBeVisible()
      if (!mobile) await capture(page, 'library.png')
      await search.fill('Verdant Circuit')
      await page.getByText('Verdant Circuit', { exact: true }).first().click()
      const dialog = page.getByRole('dialog')
      await expect(dialog).toBeVisible()
      await expect(dialog.getByText(/Verdant Circuit · Expansion/)).toBeVisible()
      await expect(dialog.getByText(/Verdant Circuit · Update/)).toBeVisible()
      await expect(dialog.getByText('compatible', { exact: true })).toBeVisible()
      if (!mobile) await capture(page, 'details.png')
      await dialog.getByRole('button', { name: 'Close details' }).click()
      await search.fill('Zircon')
      await expect(page.getByText(hostileTitle, { exact: true })).toBeVisible()
      await expect(page.locator('img[src="x"]')).toHaveCount(0)
      expect(await page.evaluate(() => 'injected' in window)).toBe(false)
      expect(external).toEqual([])
    })
  })
}

test('administrator runs a full scan, reviews issues, changes presentation and signs out', async ({
  page,
  nas,
}) => {
  await page.goto(nas.origin)
  await page.getByLabel('Username').fill(nas.username)
  await page.getByLabel('Password').fill(nas.password)
  await page.getByRole('button', { name: 'Sign in' }).click()
  await page.getByRole('button', { name: 'Scan library' }).click()
  await page.getByLabel('Scan mode').selectOption('full')
  await page.getByRole('button', { name: 'Start scan' }).click()
  await expect(page.getByRole('heading', { name: 'Scan History' })).toBeVisible()
  const full = page.getByRole('row').filter({ hasText: 'Full rescan' }).first()
  await expect(full).toContainText('completed', { timeout: 16000 })
  await page.getByRole('link', { name: 'Library Verification' }).click()
  await expect(page.getByText('Read-only findings')).toBeVisible()
  await expect(page.getByText('Missing GOD data').first()).toBeVisible()
  await page.getByRole('link', { name: 'Logs', exact: true }).click()
  await expect(page.getByText('Start scan').first()).toBeVisible()
  await page.getByRole('link', { name: 'Settings' }).click()
  await page.getByLabel('Default library view').selectOption('table')
  await page.getByLabel('Packages per page').selectOption('12')
  await page.getByLabel('Appearance').selectOption('light')
  await page.getByRole('link', { name: 'Local Library' }).click()
  await expect(page.getByRole('button', { name: 'Table view' })).toHaveAttribute(
    'aria-pressed',
    'true',
  )
  await page.getByRole('button', { name: 'Next page' }).click()
  await expect(page.getByText(/Page 2 of/)).toBeVisible()
  await page.getByRole('link', { name: 'Settings' }).click()
  await page.getByRole('button', { name: 'Sign out other sessions' }).click()
  await expect(page.getByText('Other sessions revoked.')).toBeVisible()
  await page.getByRole('button', { name: 'Sign out', exact: true }).click()
  await expect(page.getByLabel('Username')).toBeVisible()
  expect((await page.request.get(nas.origin + '/api/v1/dashboard')).status()).toBe(401)
})
