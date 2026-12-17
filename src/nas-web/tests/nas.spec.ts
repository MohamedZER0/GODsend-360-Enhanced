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
    fullPage: filename.endsWith('mobile.png'),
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
      await expect(page.getByRole('button', { name: 'Games', exact: true })).toHaveAttribute(
        'aria-pressed',
        'true',
      )
      await expect(page.getByText('Aether Junction', { exact: true }).first()).toBeVisible()
      if (!mobile) await capture(page, 'library.png')
      await search.fill('Verdant Circuit')
      await page.getByText('Verdant Circuit', { exact: true }).first().click()
      const dialog = page.getByRole('dialog')
      await expect(dialog).toBeVisible()
      await expect(dialog.getByText(/Verdant Circuit · Expansion/)).toBeVisible()
      await expect(dialog.getByText('Verdant Circuit · Update', { exact: true })).toBeVisible()
      await expect(dialog.getByText('compatible', { exact: true })).toBeVisible()
      if (!mobile) await capture(page, 'details.png')
      await dialog.getByRole('button', { name: 'Close details' }).click()
      await page.getByRole('button', { name: 'Packages', exact: true }).click()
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
  await page.getByRole('link', { name: 'Xbox 360', exact: true }).click()
  await expect(page.getByRole('heading', { name: 'Console access disabled' })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Read inventory' })).toHaveCount(0)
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
  await expect(page.getByRole('heading', { name: 'Metadata & artwork providers' })).toBeVisible()
  await expect(page.getByRole('heading', { name: 'XboxUnity' })).toBeVisible()
  await expect(page.getByRole('heading', { name: 'RomM' })).toBeVisible()
  await expect(page.getByLabel('Enabled').first()).not.toBeChecked()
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

for (const mobile of [false, true]) {
  test.describe(mobile ? 'Mobile console' : 'Desktop console', () => {
    test.use({
      viewport: mobile ? { width: 390, height: 844 } : { width: 1440, height: 960 },
      isMobile: mobile,
      hasTouch: mobile,
    })
    test('manual inventory and blocked installation preview', async ({ page, nas }) => {
      const endpoint = 'console.example:21'
      const drive = 'Hdd1'
      const comparison = ['missing', 'unknown', 'partial', 'conflict', 'missing', 'unknown'].map(
        (status, i) => ({
          id: i + 1,
          kind: ['god', 'update', 'god', 'dlc', 'xbla', 'avatar'][i],
          name: [
            'Verdant Circuit',
            'Verdant Circuit · Update',
            'Ember Vale',
            'Aether Junction · Expansion',
            'Blue Meridian',
            'Moonlit Run · Outfit',
          ][i],
          titleId: '4E00010' + (i === 1 ? 0 : i),
          mediaId: 'C4000010',
          disc: i === 0 ? 1 : 0,
          discs: i === 0 ? 2 : 0,
          size: [6700, 12, 4210, 135, 832, 2][i] * 1048576,
          validation: 'metadata-validated',
          drive: status === 'missing' ? '' : drive,
          status,
        }),
      )
      const inventory = {
        drives: [{ name: drive, freeBytes: null }],
        items: comparison
          .filter((p) => p.drive)
          .map((p) => ({ ...p, partial: p.status === 'partial' })),
      }
      const actions: string[] = []
      let configured = false,
        connected = false,
        read = false
      await page.route('**/api/v1/xbox**', async (route) => {
        const req = route.request(),
          action = new URL(req.url()).pathname.split('/').pop()!
        if (action !== 'xbox') {
          actions.push(action)
          expect(req.method()).toBe('POST')
          expect(req.headers()['x-csrf-token']).toBeTruthy()
        }
        if (action === 'configure') configured = true
        if (action === 'test') connected = true
        if (action === 'inventory') read = true
        if (action === 'plan') {
          expect(req.postDataJSON()).toEqual({ drive, packageIds: [1, 2] })
          const destination = 'Hdd1/Content/0000000000000000/4E000100/'
          return route.fulfill({
            json: {
              console: endpoint,
              drive,
              freeBytes: null,
              totalBytes: comparison[0].size + comparison[1].size,
              blockers: ['#2 update compatibility unknown'],
              warnings: ['Available capacity unknown.'],
              items: [
                {
                  ...comparison[0],
                  destination: destination + '00007000/Sample1',
                  dataDirectory: destination + '00007000/Sample1.data',
                },
                {
                  ...comparison[1],
                  destination: destination + '000B0000/Sample2',
                  compatibility: 'unknown',
                  reason: 'Insufficient evidence',
                },
              ],
            },
          })
        }
        if (action === 'remove') configured = connected = read = false
        return route.fulfill({
          json: {
            enabled: true,
            endpoint,
            configured,
            status: connected ? 'connected' : configured ? 'configured' : 'unconfigured',
            ...(read ? { inventory, comparison, observed: '2026-01-12T10:32:00Z' } : {}),
          },
        })
      })
      await page.goto(nas.origin)
      await page.getByLabel('Username').fill(nas.username)
      await page.getByLabel('Password').fill(nas.password)
      const button = (name: string) => page.getByRole('button', { name, exact: true })
      const link = (name: string) => page.getByRole('link', { name, exact: true })
      await button('Sign in').click()
      if (mobile) await button('Open navigation').click()
      await link('Xbox 360').click()
      await page.getByLabel('FTP username').fill('fixture')
      await page.getByLabel('FTP password').fill(crypto.randomUUID())
      expect(actions).toEqual([])
      await button('Save credentials').click()
      await expect(page.getByLabel('FTP password')).toHaveValue('')
      await button('Test connection').click()
      await expect(page.getByText('Last check passed')).toBeVisible()
      await button('Read inventory').click()
      await link('Installed Games').click()
      await expect(page.getByText('Partial', { exact: true })).toBeVisible()
      await link('Storage').click()
      await expect(page.getByText('Free space unknown')).toBeVisible()
      await link('Library Comparison').click()
      await expect(
        page.locator('.xbox-row').getByText('Potentially conflicting', { exact: true }),
      ).toBeVisible()
      await capture(page, mobile ? 'xbox-mobile.png' : 'xbox.png')
      await link('Installation Preview').click()
      await expect(button('Build preview')).toBeDisabled()
      await page.getByLabel('Destination drive').selectOption(drive)
      await page.getByLabel('Select Verdant Circuit #1').check()
      await page.getByLabel('Select Verdant Circuit · Update #2').check()
      await button('Build preview').click()
      await expect(page.getByRole('alert')).toContainText('update compatibility unknown')
      await expect(page.getByText(/Sample1.data/)).toBeVisible()
      await expect(page.getByRole('button', { name: /install|transfer/i })).toHaveCount(0)
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(
        true,
      )
      if (!mobile) await capture(page, 'preview.png')
      await link('Connection').click()
      page.once('dialog', (d) => d.accept())
      await button('Remove configuration').click()
      await expect(button('Save credentials')).toBeVisible()
      expect(actions).toEqual(['configure', 'test', 'inventory', 'plan', 'remove'])
    })
  })
}
