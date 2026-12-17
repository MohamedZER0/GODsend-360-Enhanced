import { expect, type Page } from '@playwright/test'
import { test } from './server'

// Phase 5A.1: collection filtering in Games mode, portrait covers, batch
// artwork jobs and provider priority/health. The games, artwork-job and
// provider endpoints are mocked with synthetic data; auth and the embedded
// client are the real server's.

async function login(page: Page, nas: { origin: string; username: string; password: string }) {
  await page.goto(nas.origin)
  await page.getByLabel('Username', { exact: true }).fill(nas.username)
  await page.getByLabel('Password', { exact: true }).fill(nas.password)
  await page.getByRole('button', { name: 'Sign in', exact: true }).click()
  await expect(page.getByRole('heading', { name: 'Dashboard', level: 1 })).toBeVisible()
}

const group = (name: string, titleId: string, kinds: string[], coverArtworkId?: number) => ({
  key: titleId,
  titleId,
  name,
  originalName: name,
  ambiguous: false,
  ambiguity: [],
  discCount: 1,
  totalDiscs: 1,
  missingDiscs: [],
  incomplete: false,
  size: 1024,
  formats: kinds.map((k) => k.toUpperCase()),
  kinds,
  dlcCount: 0,
  titleUpdateCount: 0,
  relatedCount: 0,
  relatedShared: false,
  coverArtworkId,
  discs: [
    {
      id: Number(titleId.slice(-2)),
      name,
      originalName: name,
      kind: kinds[0],
      contentType: '00007000',
      titleId,
      mediaId: 'C4000010',
      contentId: '',
      publisher: 'Synthetic',
      format: kinds[0].toUpperCase(),
      validation: 'metadata-validated',
      disc: 1,
      discs: 1,
      version: 0,
      baseVersion: 0,
      size: 1024,
      modifiedAt: '',
      issues: [],
      legacyCache: false,
      updateConfirmed: false,
      missing: false,
      titleHint: '',
      typeHint: '',
    },
  ],
})

test('collection filter, portrait cover and batch artwork job', async ({ page, nas }) => {
  const gameRequests: URL[] = []
  const jobRequests: { method: string; path: string; body?: unknown }[] = []
  let coverReady = false
  let job: Record<string, unknown> | null = null

  await page.route('**/api/v1/library/games?*', (route) => {
    const url = new URL(route.request().url())
    gameRequests.push(url)
    const all = [
      group('Alpha Quest', '4E000100', ['god'], coverReady ? 42 : undefined),
      group('Beta Drift', '4E000101', ['iso']),
      group('Gamma Vale', '4E000102', ['xex']),
      group('Delta Arcade', '4E000103', ['xbla']),
    ]
    const collection = url.searchParams.get('collection') || 'all'
    const search = (url.searchParams.get('search') || '').toLowerCase()
    const items = all.filter(
      (g) =>
        (collection === 'all' || g.kinds.includes(collection)) &&
        (!search || g.name.toLowerCase().includes(search)),
    )
    return route.fulfill({ json: { items, total: items.length } })
  })
  await page.route('**/api/v1/library/artwork/*', (route) =>
    route.fulfill({
      contentType: 'image/png',
      body: Buffer.from(
        'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8Xw8AAwMCAO+ip1sAAAAASUVORK5CYII=',
        'base64',
      ),
    }),
  )
  await page.route('**/api/v1/library/metadata-jobs**', (route) => {
    const req = route.request()
    const path = new URL(req.url()).pathname
    const body = req.method() === 'POST' ? req.postDataJSON() : undefined
    jobRequests.push({ method: req.method(), path, body })
    if (req.method() === 'GET' && path.endsWith('/metadata-jobs'))
      return route.fulfill({ json: { items: job ? [job] : [] } })
    if (req.method() === 'GET' && path.endsWith('/items')) {
      const status = new URL(req.url()).searchParams.get('status')
      const failures = (job?.failures as unknown[]) || []
      return route.fulfill({
        json: { items: status === 'partial' ? failures : [], total: failures.length },
      })
    }
    if (req.method() === 'POST' && path.endsWith('/metadata-jobs')) {
      job = {
        id: 7,
        status: 'running',
        mode: body.mode,
        total: 2,
        done: 0,
        success: 0,
        failed: 0,
        remaining: 2,
        currentTitle: 'Alpha Quest',
      }
      return route.fulfill({ json: job })
    }
    if (path.endsWith('/pause')) job = { ...job, status: 'paused' }
    else if (path.endsWith('/cancel')) job = { ...job, status: 'cancelled' }
    else if (path.endsWith('/resume') || path.endsWith('/retry-failed')) job = { ...job, status: 'running' }
    return route.fulfill({ json: job })
  })

  await login(page, nas)
  await page.getByRole('link', { name: 'Local Library' }).click()
  await expect(page.getByText('4 games', { exact: true })).toBeVisible()
  await expect(page.getByText('Alpha Quest', { exact: true })).toBeVisible()
  // Placeholder only: no cover image until artwork exists.
  await expect(page.locator('.lib-art-img img')).toHaveCount(0)

  const collection = page.getByLabel('Collection', { exact: true })
  for (const [value, name] of [
    ['god', 'Alpha Quest'],
    ['iso', 'Beta Drift'],
    ['xex', 'Gamma Vale'],
    ['xbla', 'Delta Arcade'],
  ] as const) {
    await collection.selectOption(value)
    await expect(page.getByText('1 game', { exact: true })).toBeVisible()
    await expect(page.getByText(name, { exact: true })).toBeVisible()
    await expect
      .poll(() => gameRequests.at(-1)?.searchParams.get('collection'))
      .toBe(value)
  }
  // Search and collection combine; totals follow the filtered response.
  await collection.selectOption('god')
  await page.getByLabel('Search library').fill('Alpha')
  await expect
    .poll(() => {
      const last = gameRequests.at(-1)
      return [last?.searchParams.get('collection'), last?.searchParams.get('search')]
    })
    .toEqual(['god', 'Alpha'])
  await page.getByLabel('Search library').fill('')
  await collection.selectOption('all')
  await expect(page.getByText('4 games', { exact: true })).toBeVisible()

  // Select a title and force-refresh just that selection.
  await page.getByRole('button', { name: 'Select titles', exact: true }).click()
  await page.getByRole('button', { name: 'Select Alpha Quest', exact: true }).click()
  await expect(page.getByText('Selected for refresh')).toBeVisible()
  await page.getByLabel('Artwork job mode').selectOption('selected')
  await page.getByRole('button', { name: 'Start artwork job' }).click()
  await expect(page.getByText(/0 of 2 processed/)).toBeVisible()
  expect(jobRequests.find((r) => r.method === 'POST' && r.path.endsWith('/metadata-jobs'))?.body)
    .toEqual({ mode: 'selected', force: true, titleIds: ['4E000100'] })

  await page.getByRole('button', { name: 'Pause job' }).click()
  await expect(page.getByText(/Paused — resume/)).toBeVisible()
  await page.getByRole('button', { name: 'Resume job' }).click()
  await expect(page.getByRole('button', { name: 'Pause job' })).toBeVisible()

  // Job finishes partially: metadata for one title, artwork failed. The UI
  // must not claim complete success, and the new cover appears in place.
  coverReady = true
  job = {
    id: 7,
    status: 'completed',
    mode: 'selected',
    total: 2,
    done: 2,
    success: 1,
    partial: 1,
    failed: 0,
    remaining: 0,
    failures: [
      {
        titleId: '4E000101',
        name: 'Beta Drift',
        status: 'partial',
        errorKind: 'provider_unavailable',
        provider: 'xbox-cdn',
        metadataOk: true,
        artworkOk: false,
      },
    ],
  }
  await expect(page.getByText(/Partially complete/)).toBeVisible({ timeout: 10_000 })
  await expect(page.getByText(/metadata retrieved, artwork failed/)).toBeVisible()
  await expect(page.getByText(/provider unavailable/)).toBeVisible()
  const cover = page.locator('.lib-art-img img')
  await expect(cover).toHaveCount(1)
  expect(await cover.evaluate((img) => getComputedStyle(img).objectFit)).toBe('contain')
  const box = await page.locator('.lib-art').first().boundingBox()
  expect(box).not.toBeNull()
  expect(Math.abs(box!.width / box!.height - 5 / 7)).toBeLessThan(0.05)

  await page.getByRole('button', { name: 'Retry failed titles' }).click()
  await expect
    .poll(() => jobRequests.some((r) => r.path.endsWith('/metadata-jobs/7/retry-failed')))
    .toBe(true)
  job = { ...job, status: 'completed', success: 2, partial: 0, failed: 0, failures: [] }
  await expect(page.getByText(/Complete — all 2 titles succeeded/)).toBeVisible({
    timeout: 10_000,
  })
})

test('provider priority, auto-retrieve opt-in and health messaging', async ({ page, nas }) => {
  const settings: { body?: unknown } = {}
  let providerState = {
    providers: [
      { name: 'xboxunity', enabled: true, baseUrl: '', username: '', hasSecret: false },
      { name: 'romm', enabled: false, baseUrl: '', username: '', hasSecret: false },
      {
        name: 'xbox-cdn',
        enabled: true,
        baseUrl: '',
        username: '',
        hasSecret: false,
        health: 'unavailable',
      },
    ],
    cache: { bytesUsed: 0, entries: 0, limitBytes: 1048576 },
    providerPriority: ['romm', 'xboxunity', 'xbox-cdn'],
    autoRetrieveMissing: false,
  }
  await page.route('**/api/v1/providers**', (route) => route.fulfill({ json: providerState }))
  await page.route('**/api/v1/library/metadata-settings', (route) => {
    const req = route.request()
    if (req.method() === 'POST') {
      settings.body = req.postDataJSON()
      providerState = { ...providerState, ...(settings.body as object) }
    }
    return route.fulfill({
      json: {
        providerPriority: providerState.providerPriority,
        autoRetrieveMissing: providerState.autoRetrieveMissing,
      },
    })
  })
  await page.route('**/api/v1/library/metadata-jobs**', (route) =>
    route.fulfill({ json: { items: [] } }),
  )

  await login(page, nas)
  await page.getByRole('link', { name: 'Settings' }).click()
  await expect(page.getByRole('heading', { name: 'Provider health' })).toBeVisible()
  await expect(page.getByText(/Xbox CDN is reported unavailable/).first()).toBeVisible()
  await expect(page.getByText(/may have been discontinued/).first()).toBeVisible()

  const order = page.locator('.provider-priority li span')
  await expect(order.nth(0)).toContainText('RomM')
  const auto = page.getByLabel(/Automatically retrieve/)
  await expect(auto).not.toBeChecked()
  await page.getByRole('button', { name: 'Move XboxUnity up' }).click()
  await expect(order.nth(0)).toContainText('XboxUnity')
  await auto.check()
  await page.getByRole('button', { name: 'Save priority & auto-retrieve' }).click()
  await expect(page.getByText('Provider priority and auto-retrieve settings saved.')).toBeVisible()
  expect(settings.body).toEqual({
    providerPriority: ['xboxunity', 'romm', 'xbox-cdn'],
    autoRetrieveMissing: true,
  })

  // Batch job section is present here too, without a selection mode.
  await expect(page.getByRole('heading', { name: 'Batch metadata & artwork' })).toBeVisible()
  await expect(page.getByLabel('Artwork job mode').locator('option[value="selected"]'))
    .toHaveCount(0)
})
