import { expect, type Page } from '@playwright/test'
import { test } from './server'

// Phase 5B Title Update Manager. All /title-updates endpoints are mocked
// with synthetic data against the agreed backend contract; auth and the
// embedded client are the real server's. Downloads are staging-only: the
// tests assert there is no install/activate action anywhere.

async function login(page: Page, nas: { origin: string; username: string; password: string }) {
  await page.goto(nas.origin)
  await page.getByLabel('Username', { exact: true }).fill(nas.username)
  await page.getByLabel('Password', { exact: true }).fill(nas.password)
  await page.getByRole('button', { name: 'Sign in', exact: true }).click()
  await expect(page.getByRole('heading', { name: 'Dashboard', level: 1 })).toBeVisible()
}

type MockState = {
  downloadsAvailable: boolean
  xboxUnityProviderEnabled: boolean
  requests: { method: string; path: string; body?: unknown }[]
  jobs: Record<string, unknown>[]
  settings: Record<string, unknown>
  imports: { filename: string; size: number }[]
  verified: boolean
  // Phase 5B.1: generate this many synthetic games instead of the default two.
  gamesTotal: number
  planHash: string
  failNextConfirmPlanChanged: boolean
  nothingToDownload: boolean
}

const update = (over: Record<string, unknown>) => ({
  id: 1,
  provider: 'xboxunity',
  mediaId: 'C4000010',
  baseVersion: 1,
  tuNumber: 2,
  rawVersion: 200,
  name: 'Alpha Quest TU2',
  size: 1048576,
  contentId: 'ABCDEF0123456789ABCDEF0123456789ABCDEF01',
  filename: 'tu00000002_00000000',
  status: 'available',
  verification: '',
  compatibility: 'compatible',
  compatibilityReason: 'Media ID and base version match',
  errorKind: '',
  sourceHost: 'xboxunity.example',
  discoveredMs: 1700000000000,
  downloadedMs: 0,
  verifiedMs: 0,
  sha256: '',
  ...over,
})

async function mockTitleUpdates(page: Page, over: Partial<MockState> = {}): Promise<MockState> {
  const state: MockState = {
    downloadsAvailable: true,
    xboxUnityProviderEnabled: true,
    requests: [],
    jobs: [],
    settings: {
      xboxUnityTitleUpdatesEnabled: false,
      internetArchiveEnabled: false,
      archiveItems: [],
      autoDownloadCompatible: false,
    },
    imports: [{ filename: 'tu00000003_00000000', size: 2097152 }],
    verified: false,
    gamesTotal: 0,
    planHash: 'plan-hash-1',
    failNextConfirmPlanChanged: false,
    nothingToDownload: false,
    ...over,
  }
  const defaultGames = [
    {
      titleId: '4E000100',
      name: 'Alpha Quest',
      mediaIds: ['C4000010'],
      editions: [{ name: 'Standard', mediaId: 'C4000010', disc: 1, discs: 1, version: 1 }],
      localUpdateCount: 1,
      remoteUpdateCount: 4,
      compatibleCount: 2,
      unknownCount: 1,
      incompatibleCount: 1,
      downloadedCount: 1,
      checkedMs: 1700000000000,
      checkStatus: 'completed',
    },
    {
      titleId: '4E000101',
      name: 'Beta Drift',
      mediaIds: ['C4000011'],
      editions: [{ name: 'Standard', mediaId: 'C4000011', disc: 1, discs: 2, version: 1 }],
      localUpdateCount: 0,
      remoteUpdateCount: 1,
      compatibleCount: 0,
      unknownCount: 1,
      incompatibleCount: 0,
      downloadedCount: 0,
      checkedMs: 0,
      checkStatus: '',
    },
  ]
  const games = state.gamesTotal
    ? Array.from({ length: state.gamesTotal }, (_, i) => ({
        titleId: (0x4e010000 + i).toString(16).toUpperCase().padStart(8, '0'),
        name: 'Synthetic Game ' + (i + 1),
        mediaIds: ['C4000010'],
        editions: [{ name: 'Standard', mediaId: 'C4000010', disc: 1, discs: 1, version: 1 }],
        localUpdateCount: 0,
        remoteUpdateCount: 1,
        compatibleCount: 1,
        unknownCount: 0,
        incompatibleCount: 0,
        downloadedCount: 0,
        checkedMs: 1700000000000,
        checkStatus: 'completed',
      }))
    : defaultGames
  const job = (kind: string) => ({
    id: state.jobs.length + 1,
    kind,
    status: 'running',
    total: 2,
    pending: 1,
    running: 1,
    success: 0,
    failed: 0,
    skipped: 0,
    bytesDone: 524288,
    bytesTotal: 1048576,
    speedBps: 262144,
    percent: 50,
    etaSeconds: 2,
    unknownSizeItems: 0,
    createdMs: 1700000000000,
    startedMs: 1700000000000,
    finishedMs: 0,
    error: '',
  })

  await page.route('**/api/v1/title-updates**', (route) => {
    const req = route.request()
    const url = new URL(req.url())
    const path = url.pathname
    const body = req.method() === 'POST' ? req.postDataJSON() : undefined
    state.requests.push({ method: req.method(), path, body })
    const json = (value: unknown, status = 200) => route.fulfill({ json: value, status })

    if (path.endsWith('/summary'))
      return json({
        downloadsAvailable: state.downloadsAvailable,
        downloadsFreeBytes: 10737418240,
        gamesChecked: 12,
        gamesWithLocalUpdates: 3,
        gamesWithCompatibleUpdates: 2,
        gamesWithUnknownCompatibility: 1,
        pendingDownloads: 1,
        failedDownloads: 1,
        activeJobId: state.jobs.find((j) => j.status === 'running')?.id ?? null,
      })
    if (path.endsWith('/games')) {
      const filter = url.searchParams.get('filter') || 'all'
      const search = (url.searchParams.get('search') || '').toLowerCase()
      const items = games.filter(
        (g) =>
          (!search || g.name.toLowerCase().includes(search)) &&
          (filter === 'all' ||
            (filter === 'compatible' && g.compatibleCount > 0) ||
            (filter === 'unknown' && g.unknownCount > 0) ||
            (filter === 'local' && g.localUpdateCount > 0) ||
            (filter === 'unchecked' && !g.checkedMs)),
      )
      return json({ games: items })
    }
    if (path.includes('/titles/') && req.method() === 'GET') {
      const titleId = decodeURIComponent(path.split('/titles/')[1])
      return json({
        titleId,
        name: 'Alpha Quest',
        bases: [{ mediaId: 'C4000010', edition: 'Standard', disc: 1, discs: 1, version: 1, baseVersion: 1 }],
        localUpdates: [
          {
            packageId: 9,
            name: 'Alpha Quest TU1',
            mediaId: 'C4000010',
            tuNumber: 1,
            rawVersion: 100,
            baseVersion: 1,
            compatibility: 'compatible',
            confirmed: true,
            legacyCache: false,
          },
        ],
        updates: [
          update({}),
          update({
            id: 2,
            tuNumber: 3,
            rawVersion: 300,
            name: 'Alpha Quest TU3',
            compatibility: 'unknown',
            compatibilityReason: 'Media ID not reported by provider',
            provider: 'internet-archive',
            sourceHost: 'archive.example',
          }),
          update({
            id: 3,
            tuNumber: 4,
            rawVersion: 400,
            name: 'Alpha Quest TU4',
            compatibility: 'incompatible',
            compatibilityReason: 'Base version mismatch',
          }),
          update({
            id: 4,
            tuNumber: 1,
            rawVersion: 100,
            name: 'Alpha Quest TU1 staged',
            status: state.verified ? 'verified' : 'downloaded',
            verification: state.verified ? 'verified' : 'unverified',
            downloadedMs: 1700000000000,
            sha256: state.verified ? 'a'.repeat(64) : '',
          }),
        ],
        checkedMs: 1700000000000,
        checkStatus: 'completed',
        checkError: '',
      })
    }
    if (path.endsWith('/download-plan/confirm')) {
      if (state.failNextConfirmPlanChanged) {
        state.failNextConfirmPlanChanged = false
        state.planHash = 'plan-hash-2'
        return json({ error: 'plan_changed' }, 409)
      }
      if (body.planHash !== state.planHash) return json({ error: 'plan_changed' }, 409)
      if (state.nothingToDownload) return json({ error: 'nothing_to_download' }, 409)
      const created = job('download')
      state.jobs = [created, ...state.jobs]
      return json(created, 202)
    }
    if (path.endsWith('/download-plan')) {
      if (state.nothingToDownload) return json({ error: 'nothing_to_download' }, 409)
      const chosen =
        body.scope === 'selected'
          ? games.filter((g) => (body.titleIds || []).includes(g.titleId))
          : games
      const planGames = chosen.map((g) => ({
        titleId: g.titleId,
        name: g.name,
        updates: [
          {
            id: 1,
            tuNumber: 2,
            mediaId: 'C4000010',
            provider: 'xboxunity',
            size: 1048576,
            filename: 'tu00000002_00000000',
          },
          ...(body.mode === 'all-compatible'
            ? [
                {
                  id: 6,
                  tuNumber: 1,
                  mediaId: 'C4000010',
                  provider: 'xboxunity',
                  size: 0,
                  filename: 'tu00000001_00000000',
                },
              ]
            : []),
        ],
      }))
      const updateCount = planGames.reduce((sum, g) => sum + g.updates.length, 0)
      return json({
        planHash: state.planHash,
        mode: body.mode,
        scope: body.scope,
        gameCount: planGames.length,
        updateCount,
        totalBytes: planGames.length * 1048576,
        unknownSizeCount: body.mode === 'all-compatible' ? planGames.length : 0,
        destination: 'downloads/title-updates',
        skipped: {
          alreadyDownloaded: 1,
          alreadyLocal: 2,
          unknown: 3,
          incompatible: 1,
          duplicate: 0,
          noCompatible: 1,
        },
        games: planGames,
      })
    }
    if (path.endsWith('/retry-failed-downloads')) {
      if (state.nothingToDownload) return json({ error: 'nothing_to_download' }, 409)
      const created = job('download')
      state.jobs = [created, ...state.jobs]
      return json(created, 202)
    }
    if (path.endsWith('/check') || path.endsWith('/download')) {
      const created = job(path.endsWith('/download') ? 'download' : 'check')
      state.jobs = [created, ...state.jobs]
      return json(created, 202)
    }
    if (path.endsWith('/jobs') && req.method() === 'GET') return json({ jobs: state.jobs })
    if (path.includes('/jobs/') && path.endsWith('/items')) {
      const jobId = path.split('/jobs/')[1].split('/')[0]
      if (jobId === '1' && state.jobs.some((j) => String(j.id) === '1' && j.status === 'failed'))
        return json({
          items: [
            {
              itemKey: '4E000101/7',
              titleId: '4E000101',
              updateId: 7,
              status: 'failed',
              bytesDone: 0,
              bytesTotal: 1048576,
              speedBps: 0,
              attempts: 3,
              errorKind: 'network_timeout',
              name: 'Beta Drift',
              tuNumber: 5,
              provider: 'xboxunity',
              filename: 'tu00000005_00000000',
              errorMessage: 'Connection to the provider timed out.',
            },
          ],
        })
      return json({
        items: [
          {
            itemKey: '4E000100/1',
            titleId: '4E000100',
            updateId: 1,
            status: 'running',
            bytesDone: 524288,
            bytesTotal: 1048576,
            speedBps: 262144,
            attempts: 1,
            errorKind: '',
            name: 'Alpha Quest',
            tuNumber: 2,
            provider: 'xboxunity',
            filename: 'tu00000002_00000000',
            errorMessage: '',
          },
        ],
      })
    }
    if (path.includes('/jobs/')) {
      const current = state.jobs[0]
      if (path.endsWith('/pause')) current.status = 'paused'
      else if (path.endsWith('/cancel')) current.status = 'cancelled'
      else if (path.endsWith('/resume') || path.endsWith('/retry-failed')) current.status = 'running'
      return json(current, 202)
    }
    if (path.includes('/updates/') && path.endsWith('/verify')) {
      state.verified = true
      return json({ id: 4, verification: 'verified', sha256: 'a'.repeat(64), errorKind: '' })
    }
    if (path.endsWith('/imports'))
      return json({ imports: state.imports, available: state.downloadsAvailable })
    if (path.endsWith('/import')) {
      state.imports = state.imports.filter((f) => f.filename !== body.filename)
      return json(update({ id: 5, filename: body.filename, status: 'downloaded' }))
    }
    if (path.endsWith('/settings')) {
      if (req.method() === 'POST') state.settings = { ...state.settings, ...body }
      return json({
        ...state.settings,
        downloadsAvailable: state.downloadsAvailable,
        downloadsFreeBytes: 10737418240,
        xboxUnityProviderEnabled: state.xboxUnityProviderEnabled,
      })
    }
    return json({ error: 'not_found' }, 404)
  })
  return state
}

test('manager stats, games, compatibility, check and download gating', async ({ page, nas }) => {
  const state = await mockTitleUpdates(page)
  await login(page, nas)

  // Dashboard summary section.
  const dashboard = page.getByLabel('Title updates', { exact: true })
  await expect(dashboard.getByText('Games checked')).toBeVisible()
  await expect(dashboard.getByText('never installs or activates')).toBeVisible()

  await page.getByRole('link', { name: 'Title Update Manager', exact: true }).click()
  await expect(page.getByRole('heading', { name: 'Title Update Manager', level: 1 })).toBeVisible()
  await expect(page.getByText('never installs or activates a title update on a console').first()).toBeVisible()
  for (const label of [
    'Games checked',
    'Games with local updates',
    'Compatible updates available',
    'Unknown compatibility',
    'Pending downloads',
    'Failed downloads',
  ])
    await expect(page.locator('.tu-stat', { hasText: label }).first()).toBeVisible()
  await expect(page.getByText('Alpha Quest', { exact: true })).toBeVisible()
  await expect(page.getByText('Beta Drift', { exact: true })).toBeVisible()
  await expect(page.getByText('C4000010').first()).toBeVisible()

  // Filter and search hit the endpoint with the contract parameters.
  await page.getByLabel('Title update filter').selectOption('compatible')
  await expect(page.getByText('Beta Drift', { exact: true })).toHaveCount(0)
  await page.getByLabel('Title update filter').selectOption('all')
  await page.getByLabel('Search games').fill('Beta')
  await expect(page.getByText('Alpha Quest', { exact: true })).toHaveCount(0)
  await page.getByLabel('Search games').fill('')
  await expect(page.getByText('Alpha Quest', { exact: true })).toBeVisible()

  // Check selected.
  await page.getByLabel('Select Alpha Quest for checking').check()
  await page.getByRole('button', { name: 'Check selected (1)' }).click()
  await expect(page.getByText(/XboxUnity checks are slow and run sequentially/)).toBeVisible()
  expect(state.requests.find((r) => r.path.endsWith('/title-updates/check'))?.body).toEqual({
    titleIds: ['4E000100'],
  })
  await expect(page.getByText('Job 1 · check · running', { exact: true })).toBeVisible()

  // Expand the game: compatibility badges and selection rules.
  await page.getByRole('button', { name: 'View updates' }).first().click()
  await expect(page.getByText('Compatible', { exact: true }).first()).toBeVisible()
  await expect(page.locator('.tu-badge.tu-unknown')).toBeVisible()
  await expect(page.locator('.tu-badge.tu-incompatible')).toBeVisible()
  await expect(page.getByText('Base version mismatch')).toBeVisible()
  await expect(page.getByText('archive.example')).toBeVisible()
  await expect(page.getByLabel(/Select TU4/)).toBeDisabled()
  await page.getByLabel(/Select TU2/).check()
  await page.getByLabel(/Select TU3/).check()
  await page.getByRole('button', { name: 'Download selected updates (2)' }).click()

  // Unknown compatibility requires the explicit override before confirming.
  const confirm = page.getByRole('button', { name: 'Confirm download' })
  await expect(page.getByText(/Warning: 1 of these updates has unknown compatibility/)).toBeVisible()
  await expect(confirm).toBeDisabled()
  await page.getByLabel(/I understand the risk/).check()
  await expect(confirm).toBeEnabled()
  await confirm.click()
  await expect
    .poll(() => state.requests.find((r) => r.path.endsWith('/title-updates/download'))?.body)
    .toEqual({ updateIds: [1, 2], confirm: true, allowUnknown: true })
  await expect(page.getByText(/nothing is installed or activated on a console/)).toBeVisible()

  // Job panel controls for the download job.
  await expect(page.getByText('Job 2 · download · running', { exact: true })).toBeVisible()
  await expect(page.getByLabel('Title update job progress')).toHaveAttribute('aria-valuenow', '50')
  await page.getByRole('button', { name: 'Pause job' }).click()
  await expect(page.getByText('Job 2 · download · paused', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: 'Resume job' }).click()
  await expect(page.getByRole('button', { name: 'Pause job' })).toBeVisible()
  state.jobs[0].status = 'completed'
  state.jobs[0].failed = 1
  state.jobs[0].success = 1
  await expect(page.getByRole('button', { name: 'Retry failed', exact: true })).toBeVisible({ timeout: 10_000 })
  await page.getByRole('button', { name: 'Retry failed', exact: true }).click()
  await expect
    .poll(() => state.requests.some((r) => r.path.endsWith('/jobs/2/retry-failed')))
    .toBe(true)

  // Verify a downloaded update.
  await page.getByRole('button', { name: 'Verify downloaded update' }).click()
  await expect(page.getByText(/Verification: verified/)).toBeVisible()

  // No install/activate affordance anywhere on the page.
  await expect(page.getByRole('button', { name: /install|activate/i })).toHaveCount(0)
})

test('settings toggles, local import and downloads-unavailable banner', async ({ page, nas }) => {
  const state = await mockTitleUpdates(page, {
    downloadsAvailable: false,
    xboxUnityProviderEnabled: false,
  })
  await login(page, nas)
  await page.getByRole('link', { name: 'Title Update Manager', exact: true }).click()

  await expect(page.getByText(/Downloads area unavailable/)).toBeVisible()
  await expect(page.getByText(/local imports cannot be listed/).first()).toBeVisible()

  // XboxUnity toggle is gated on the provider being enabled in Settings.
  const xboxUnity = page.getByLabel(/Check XboxUnity for title updates/)
  await expect(xboxUnity).toBeDisabled()
  await expect(page.getByText(/XboxUnity provider is disabled in Settings/)).toBeVisible()

  await page.getByLabel(/Allow downloads from allowlisted Internet Archive/).check()
  await page
    .getByLabel('Internet Archive item identifiers')
    .fill('synthetic-item-one\nsynthetic-item-two\n')
  await page.getByRole('button', { name: 'Save title update settings' }).click()
  await expect(page.getByText('Title update settings saved.')).toBeVisible()
  expect(
    state.requests.filter((r) => r.method === 'POST' && r.path.endsWith('/settings')).at(-1)?.body,
  ).toEqual({
    xboxUnityTitleUpdatesEnabled: false,
    internetArchiveEnabled: true,
    archiveItems: ['synthetic-item-one', 'synthetic-item-two'],
    autoDownloadCompatible: false,
  })
})

test('local import from the manager page', async ({ page, nas }) => {
  const state = await mockTitleUpdates(page)
  await login(page, nas)
  await page.getByRole('link', { name: 'Title Update Manager', exact: true }).click()
  await page.getByRole('button', { name: 'Import tu00000003_00000000' }).click()
  await expect(page.getByText(/Imported tu00000003_00000000 into staging/)).toBeVisible()
  expect(state.requests.find((r) => r.path.endsWith('/title-updates/import'))?.body).toEqual({
    filename: 'tu00000003_00000000',
  })
  await expect(page.getByText('No files waiting in the imports folder.')).toBeVisible()
})

test('game detail title update section', async ({ page, nas }) => {
  const state = await mockTitleUpdates(page)
  await login(page, nas)
  await page.getByRole('link', { name: 'Local Library' }).click()
  await page.getByLabel('Search library').fill('Verdant Circuit')
  await page.getByText('Verdant Circuit', { exact: true }).first().click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByRole('heading', { name: 'Title Updates', exact: true })).toBeVisible()
  await expect(dialog.getByText('Alpha Quest TU2')).toBeVisible()
  await expect(dialog.getByText('never installs or activates')).toBeVisible()

  // Compatible-only toggle hides unknown/incompatible rows.
  await dialog.getByRole('button', { name: 'View compatible updates' }).click()
  await expect(dialog.getByText('Alpha Quest TU3')).toHaveCount(0)
  await expect(dialog.getByText('Alpha Quest TU4')).toHaveCount(0)
  await dialog.getByRole('button', { name: 'View compatible updates' }).click()
  await expect(dialog.getByText('Alpha Quest TU3')).toBeVisible()

  // Check, import list and verify from the dialog.
  await dialog.getByRole('button', { name: 'Check for updates' }).click()
  await expect
    .poll(() =>
      state.requests.some((r) => r.path.endsWith('/titles/4E000100/check') && r.method === 'POST'),
    )
    .toBe(true)
  await dialog.getByRole('button', { name: 'Import local update' }).click()
  await expect(dialog.getByText(/tu00000003_00000000 · 2 MiB/)).toBeVisible()
  await dialog.getByRole('button', { name: 'Verify downloaded update' }).click()
  await expect(dialog.getByText(/Verification: verified/)).toBeVisible()
  await expect(dialog.getByRole('button', { name: /install|activate/i })).toHaveCount(0)
})

test('bulk selection across pages, select all/none/invert and count', async ({ page, nas }) => {
  await mockTitleUpdates(page, { gamesTotal: 120 })
  await login(page, nas)
  await page.getByRole('link', { name: 'Title Update Manager', exact: true }).click()

  await expect(page.getByText('Page 1 of 3', { exact: true })).toBeVisible()
  await expect(page.getByText('0 games selected', { exact: true })).toBeVisible()
  await expect(page.getByText(/Selection is kept when you change pages/)).toBeVisible()
  await expect(page.getByRole('button', { name: 'Previous page' })).toBeDisabled()
  await expect(page.getByText('Synthetic Game 1', { exact: true })).toBeVisible()
  await expect(page.getByText('Synthetic Game 51', { exact: true })).toHaveCount(0)

  // Selection is preserved across paging.
  await page.getByLabel('Select Synthetic Game 1 for checking', { exact: true }).check()
  await expect(page.getByText('1 game selected', { exact: true })).toBeVisible()
  const header = page.getByLabel(/Select all games matching/)
  await expect
    .poll(() => header.evaluate((el: HTMLInputElement) => el.indeterminate))
    .toBe(true)
  await page.getByRole('button', { name: 'Next page' }).click()
  await expect(page.getByText('Page 2 of 3', { exact: true })).toBeVisible()
  await expect(page.getByText('Synthetic Game 51', { exact: true })).toBeVisible()
  await page.getByLabel('Select Synthetic Game 51 for checking', { exact: true }).check()
  await expect(page.getByText('2 games selected', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: 'Previous page' }).click()
  await expect(page.getByLabel('Select Synthetic Game 1 for checking', { exact: true })).toBeChecked()

  // Select all matching covers every page; invert toggles matching; none clears.
  await page.getByRole('button', { name: 'Select all matching' }).click()
  await expect(page.getByText('120 games selected', { exact: true })).toBeVisible()
  await expect(header).toBeChecked()
  await page.getByRole('button', { name: 'Invert selection' }).click()
  await expect(page.getByText('0 games selected', { exact: true })).toBeVisible()
  await header.check()
  await expect(page.getByText('120 games selected', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: 'Select none' }).click()
  await expect(page.getByText('0 games selected', { exact: true })).toBeVisible()

  // Search resets to page 1 and selection survives clearing the search.
  await page.getByRole('button', { name: 'Next page' }).click()
  await expect(page.getByText('Page 2 of 3', { exact: true })).toBeVisible()
  await page.getByLabel('Search games').fill('Synthetic Game 12')
  await expect(page.getByText('Page 1 of 1', { exact: true })).toBeVisible()
  await expect(page.getByText('2 matching games', { exact: false })).toBeVisible()
  await page.getByRole('button', { name: 'Select all matching' }).click()
  await expect(page.getByText('2 games selected', { exact: true })).toBeVisible()
  await page.getByLabel('Search games').fill('')
  await expect(page.getByText('Page 1 of 3', { exact: true })).toBeVisible()
  await expect(page.getByText('2 games selected', { exact: true })).toBeVisible()
  // Invert with a filter active only toggles the matching games.
  await page.getByLabel('Search games').fill('Synthetic Game 12')
  await expect(page.getByText('Page 1 of 1', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: 'Invert selection' }).click()
  await expect(page.getByText('0 games selected', { exact: true })).toBeVisible()

  // A huge plan is capped in the dialog with a "+N more" summary.
  await page.getByLabel('Search games').fill('')
  await page.getByRole('button', { name: 'Download latest compatible for all games' }).click()
  const dialog = page.getByRole('alertdialog', { name: 'Confirm bulk title update download' })
  await expect(dialog.getByText(/\+20 more games \(20 more updates\) not shown/)).toBeVisible()
  await dialog.getByRole('button', { name: 'Cancel' }).click()
})

test('bulk download plan dialog, confirm and plan_changed refresh', async ({ page, nas }) => {
  const state = await mockTitleUpdates(page)
  await login(page, nas)
  await page.getByRole('link', { name: 'Title Update Manager', exact: true }).click()

  const latestSelected = page.getByRole('button', {
    name: 'Download latest compatible for selected',
  })
  await expect(latestSelected).toBeDisabled()
  await expect(
    page.getByRole('button', { name: 'Download all compatible for selected' }),
  ).toBeDisabled()
  await expect(
    page.getByRole('button', { name: 'Download latest compatible for all games' }),
  ).toBeEnabled()
  await expect(page.getByRole('button', { name: 'Retry failed downloads' })).toBeEnabled()

  await page.getByLabel('Select Alpha Quest for checking').check()
  await latestSelected.click()
  const dialog = page.getByRole('alertdialog', { name: 'Confirm bulk title update download' })
  await expect(dialog).toBeVisible()
  await expect(dialog.getByText(/latest compatible update for 1 game \(1 update, 1 MiB\)/)).toBeVisible()
  await expect(dialog.getByText('Alpha Quest (4E000100)')).toBeVisible()
  await expect(dialog.getByText(/TU2 · tu00000002_00000000 · xboxunity/)).toBeVisible()
  await expect(dialog.getByText(/Destination:/)).toBeVisible()
  await expect(dialog.getByText('downloads/title-updates')).toBeVisible()
  await expect(dialog.getByText(/Skipped: 1 already downloaded · 2 already have a local update · 3 unknown compatibility/)).toBeVisible()
  await expect(dialog.getByText(/never installs or activates/)).toBeVisible()
  expect(
    state.requests.find((r) => r.path.endsWith('/title-updates/download-plan'))?.body,
  ).toEqual({ mode: 'latest-compatible', scope: 'selected', titleIds: ['4E000100'] })

  // A stale plan is refreshed in place instead of failing the download.
  state.failNextConfirmPlanChanged = true
  await dialog.getByRole('button', { name: 'Confirm bulk download' }).click()
  await expect(dialog.getByText(/The plan changed since it was created/)).toBeVisible()
  await dialog.getByRole('button', { name: 'Confirm bulk download' }).click()
  await expect(page.getByText(/Bulk download started/)).toBeVisible()
  const confirms = state.requests.filter((r) =>
    r.path.endsWith('/title-updates/download-plan/confirm'),
  )
  expect(confirms.map((r) => r.body)).toEqual([
    {
      mode: 'latest-compatible',
      scope: 'selected',
      titleIds: ['4E000100'],
      planHash: 'plan-hash-1',
    },
    {
      mode: 'latest-compatible',
      scope: 'selected',
      titleIds: ['4E000100'],
      planHash: 'plan-hash-2',
    },
  ])
  await expect(page.getByText('Job 1 · download · running', { exact: true })).toBeVisible()

  // All-compatible plan shows the unknown-size note; cancelling downloads nothing.
  await page.getByRole('button', { name: 'Download all compatible for selected' }).click()
  await expect(dialog.getByText(/all compatible updates for 1 game \(2 updates/)).toBeVisible()
  await expect(dialog.getByText(/1 update of unknown size/)).toBeVisible()
  await dialog.getByRole('button', { name: 'Cancel' }).click()
  await expect(dialog).toHaveCount(0)

  // All-games plan covers every game and sends no titleIds.
  await page.getByRole('button', { name: 'Download latest compatible for all games' }).click()
  await expect(dialog.getByText(/latest compatible update for 2 games \(2 updates, 2 MiB\)/)).toBeVisible()
  expect(
    state.requests.filter((r) => r.path.endsWith('/title-updates/download-plan')).at(-1)?.body,
  ).toEqual({ mode: 'latest-compatible', scope: 'all' })
  await dialog.getByRole('button', { name: 'Cancel' }).click()
})

test('nothing to download and retry failed downloads', async ({ page, nas }) => {
  const state = await mockTitleUpdates(page)
  await login(page, nas)
  await page.getByRole('link', { name: 'Title Update Manager', exact: true }).click()

  state.nothingToDownload = true
  await page.getByLabel('Select Beta Drift for checking').check()
  await page.getByRole('button', { name: 'Download latest compatible for selected' }).click()
  await expect(page.getByText(/There is nothing to download/)).toBeVisible()
  await expect(page.getByRole('alertdialog')).toHaveCount(0)

  await page.getByRole('button', { name: 'Retry failed downloads' }).click()
  await expect(page.getByText('There are no failed downloads to retry.')).toBeVisible()

  state.nothingToDownload = false
  await page.getByRole('button', { name: 'Retry failed downloads' }).click()
  await expect(page.getByText(/Retrying failed downloads/)).toBeVisible()
  expect(
    state.requests.filter((r) => r.path.endsWith('/retry-failed-downloads')).at(-1)?.body,
  ).toEqual({})
  await expect(page.getByText('Job 1 · download · running', { exact: true })).toBeVisible()
})

test('download manager progress, ETA, current item and history', async ({ page, nas }) => {
  const base = {
    kind: 'download',
    total: 4,
    pending: 1,
    running: 1,
    success: 1,
    failed: 1,
    skipped: 0,
    bytesDone: 524288,
    bytesTotal: 1048576,
    speedBps: 262144,
    percent: 50,
    etaSeconds: 90,
    unknownSizeItems: 0,
    createdMs: 1700000000000,
    startedMs: 1700000000000,
    finishedMs: 0,
    error: '',
  }
  const state = await mockTitleUpdates(page, {
    jobs: [
      { ...base, id: 2, status: 'running' },
      {
        ...base,
        id: 1,
        status: 'failed',
        pending: 0,
        running: 0,
        success: 0,
        finishedMs: 1700000060000,
      },
    ],
  })
  await login(page, nas)
  await page.getByRole('link', { name: 'Title Update Manager', exact: true }).click()

  const manager = page.getByLabel('Download manager', { exact: true })
  await expect(manager.getByRole('heading', { name: 'Download manager' })).toBeVisible()
  await expect(manager.getByText('Job 2 · download · running', { exact: true })).toBeVisible()
  await expect(manager.getByText(/50% complete/)).toBeVisible()
  await expect(manager.getByLabel('Title update job progress')).toHaveAttribute(
    'aria-valuenow',
    '50',
  )
  await expect(manager.getByText(/1 queued · 1 running · 1 completed · 1 failed · 0 skipped/)).toBeVisible()
  await expect(manager.getByText(/512 KiB of 1 MiB downloaded · 256 KiB\/s · ETA 1m 30s/)).toBeVisible()
  await expect(manager.getByText(/Now downloading:/)).toBeVisible()
  await expect(manager.getByText('Alpha Quest · TU2').first()).toBeVisible()
  await expect(manager.getByLabel('Progress for Alpha Quest · TU2')).toHaveAttribute(
    'aria-valuenow',
    '50',
  )

  // Indeterminate progress while sizes are unknown.
  state.jobs[0].percent = -1
  state.jobs[0].etaSeconds = -1
  state.jobs[0].unknownSizeItems = 1
  state.jobs[0].bytesTotal = 0
  await expect(manager.getByText(/Calculating…/)).toBeVisible({ timeout: 10_000 })
  await expect(manager.getByLabel('Title update job progress')).not.toHaveAttribute(
    'aria-valuenow',
    /.+/,
  )
  await expect(manager.getByText(/ETA unknown/)).toBeVisible()

  // History: clicking a past job loads its items with the failure explanation.
  await manager.getByRole('button', { name: 'View job 1' }).click()
  await expect(manager.getByText('Job 1 · download · failed', { exact: true })).toBeVisible()
  await expect(manager.getByText('Beta Drift · TU5')).toBeVisible()
  await expect(manager.getByText(/The connection timed out/)).toBeVisible()
  await expect(manager.getByText(/Connection to the provider timed out/)).toBeVisible()
  await manager.getByRole('button', { name: 'Back to latest job' }).click()
  await expect(manager.getByText('Job 2 · download · running', { exact: true })).toBeVisible()

  // Search and filter stay usable while a job is running.
  await page.getByLabel('Search games').fill('Beta')
  await expect(page.getByText('Beta Drift', { exact: true })).toBeVisible()
  await expect(page.getByText('Alpha Quest', { exact: true })).toHaveCount(0)
})

test('auto-download compatible setting is saved', async ({ page, nas }) => {
  const state = await mockTitleUpdates(page)
  await login(page, nas)
  await page.getByRole('link', { name: 'Title Update Manager', exact: true }).click()

  const toggle = page.getByLabel(
    'Automatically download missing compatible Title Updates after checking for updates',
    { exact: true },
  )
  await expect(toggle).not.toBeChecked()
  await expect(
    page.getByText(/unknown or incompatible updates are never downloaded this way/),
  ).toBeVisible()
  await toggle.check()
  await page.getByRole('button', { name: 'Save title update settings' }).click()
  await expect(page.getByText('Title update settings saved.')).toBeVisible()
  expect(
    state.requests.filter((r) => r.method === 'POST' && r.path.endsWith('/settings')).at(-1)?.body,
  ).toEqual({
    xboxUnityTitleUpdatesEnabled: false,
    internetArchiveEnabled: false,
    archiveItems: [],
    autoDownloadCompatible: true,
  })
  await expect(toggle).toBeChecked()
})
