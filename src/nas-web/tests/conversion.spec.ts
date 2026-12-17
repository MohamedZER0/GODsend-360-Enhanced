import { expect, type Page } from '@playwright/test'
import { test } from './server'

// Phase 5C Conversion Workshop. All /conversion endpoints are mocked with
// synthetic data against the agreed backend contract; auth and the embedded
// client are the real server's. Sources stay read-only and existing outputs
// are never overwritten; the tests assert the plan/conflict flow and that a
// reconstructed ISO is never presented as an original disc image.

async function login(page: Page, nas: { origin: string; username: string; password: string }) {
  await page.goto(nas.origin)
  await page.getByLabel('Username', { exact: true }).fill(nas.username)
  await page.getByLabel('Password', { exact: true }).fill(nas.password)
  await page.getByRole('button', { name: 'Sign in', exact: true }).click()
  await expect(page.getByRole('heading', { name: 'Dashboard', level: 1 })).toBeVisible()
}

type MockState = {
  workspaceAvailable: boolean
  outputAvailable: boolean
  downloadsAvailable: boolean
  holdJobs: boolean
  requests: { method: string; path: string; body?: unknown }[]
  jobs: Record<string, any>[]
  outputs: Record<string, any>[]
  imports: Record<string, any>[]
  settings: Record<string, any>
  compressatorium: Record<string, any>
}

const sources = [
  {
    packageId: 101,
    titleId: '4E000100',
    mediaId: 'C4000010',
    name: 'Alpha Quest',
    kind: 'god',
    format: 'god',
    disc: 1,
    discs: 2,
    edition: 'Standard',
    size: 2147483648,
    routes: ['god-to-iso', 'god-to-xex'],
  },
  {
    packageId: 102,
    titleId: '4E000100',
    mediaId: 'C4000010',
    name: 'Alpha Quest (Disc 2)',
    kind: 'god',
    format: 'god',
    disc: 2,
    discs: 2,
    edition: 'Standard',
    size: 1073741824,
    routes: ['god-to-iso', 'god-to-xex'],
  },
  {
    packageId: 103,
    titleId: '4E000101',
    mediaId: 'C4000011',
    name: 'Beta Drift',
    kind: 'iso',
    format: 'iso',
    disc: 1,
    discs: 1,
    edition: 'Standard',
    size: 4294967296,
    routes: ['iso-to-god', 'iso-to-xex'],
  },
  {
    packageId: 104,
    titleId: '4E000102',
    mediaId: 'C4000012',
    name: 'Gamma Vale',
    kind: 'xex',
    format: 'xex',
    disc: 1,
    discs: 1,
    edition: 'Standard',
    size: 536870912,
    routes: ['xex-to-god'],
  },
]

const routes = [
  {
    id: 'god-to-iso',
    label: 'GOD to Reconstructed ISO',
    sourceFormat: 'god',
    targetFormat: 'reconstructed-iso',
    available: true,
    reason: '',
  },
  {
    id: 'god-to-xex',
    label: 'GOD to Extracted XEX',
    sourceFormat: 'god',
    targetFormat: 'extracted-xex',
    available: true,
    reason: '',
  },
  {
    id: 'iso-to-god',
    label: 'ISO to GOD package',
    sourceFormat: 'iso',
    targetFormat: 'god',
    available: true,
    reason: '',
  },
  {
    id: 'iso-to-xex',
    label: 'ISO to Extracted XEX',
    sourceFormat: 'iso',
    targetFormat: 'extracted-xex',
    available: true,
    reason: '',
  },
  {
    id: 'xex-to-god',
    label: 'XEX to GOD package',
    sourceFormat: 'xex',
    targetFormat: 'god',
    available: true,
    reason: '',
  },
  {
    id: 'iso-to-zar',
    label: 'ISO to ZAR',
    sourceFormat: 'iso',
    targetFormat: 'zar',
    available: false,
    reason: 'ZAR writing is not supported yet',
  },
]

const output = (over: Record<string, any>) => ({
  id: 1,
  name: 'Alpha Quest (previous).iso',
  titleId: '4E000100',
  mediaId: 'C4000010',
  disc: 1,
  discs: 2,
  format: 'reconstructed-iso',
  route: 'god-to-iso',
  size: 1610612736,
  sha256: 'a'.repeat(64),
  createdMs: 1700000000000,
  sourceName: 'Alpha Quest',
  ...over,
})

async function mockConversion(page: Page, over: Partial<MockState> = {}): Promise<MockState> {
  const state: MockState = {
    workspaceAvailable: true,
    outputAvailable: true,
    downloadsAvailable: true,
    holdJobs: false,
    requests: [],
    jobs: [],
    outputs: [
      output({}),
      output({
        id: 2,
        name: 'Beta Drift.xiso',
        titleId: '4E000101',
        mediaId: 'C4000011',
        disc: 1,
        discs: 1,
        format: 'trimmed-xiso',
        route: 'iso-to-xiso',
        sha256: 'b'.repeat(64),
        sourceName: 'Beta Drift',
      }),
    ],
    imports: [
      {
        name: 'Beta Drift.iso',
        size: 4294967296,
        detectedFormat: 'original-iso',
        titleId: '4E000101',
        mediaId: 'C4000011',
        disc: 1,
        matched: true,
      },
    ],
    settings: { concurrency: 1, cpuLimit: 0, memoryLimitMB: 0, autoVerify: false },
    compressatorium: {
      configured: false,
      enabled: false,
      hasToken: false,
      baseUrl: '',
      capabilities: [],
      lastTestOk: false,
      lastTestError: '',
    },
    ...over,
  }

  const planFor = (packageIds: number[], route: string) => {
    const items = packageIds.map((packageId) => {
      const source = sources.find((s) => s.packageId === packageId)
      const name = source?.name || 'Verdant Circuit'
      return {
        packageId,
        name,
        titleId: source?.titleId || '4E000100',
        mediaId: source?.mediaId || 'C4000010',
        disc: source?.disc || 1,
        discs: source?.discs || 1,
        route,
        estimatedBytes: Math.floor((source?.size || 2147483648) / 2),
        outputName: name + '.iso',
        conflict: '',
      }
    })
    return {
      items,
      totalEstimatedBytes: items.reduce((sum, item) => sum + item.estimatedBytes, 0),
      destination: 'output/conversions',
      warnings: ['Estimated sizes may differ from the final output size.'],
    }
  }

  const advanceJobs = () => {
    for (const job of state.jobs) {
      if (job.status !== 'running' || state.holdJobs) continue
      job.polls = (job.polls || 0) + 1
      if (job.polls >= 2 && !job.finishedMs) {
        job.status = 'completed'
        job.percent = 100
        job.queued = 0
        job.running = 0
        job.completed = job.total
        job.bytesDone = job.bytesTotal
        job.currentName = ''
        job.finishedMs = 1700000060000
        for (const item of job.items) {
          item.status = 'completed'
          item.bytesDone = item.bytesTotal
          item.speedBps = 0
          item.outputSize = item.bytesTotal
          item.sha256 = 'c'.repeat(64)
        }
        state.outputs = [
          ...job.items.map((item: any, i: number) =>
            output({
              id: 100 + job.id * 10 + i,
              name: item.outputName,
              titleId: item.titleId,
              disc: item.disc,
              discs: 2,
              size: item.outputSize,
              sha256: item.sha256,
              sourceName: item.name,
            }),
          ),
          ...state.outputs,
        ]
      }
    }
  }

  await page.route('**/api/v1/conversion**', (route) => {
    const req = route.request()
    const url = new URL(req.url())
    const path = url.pathname
    const body = req.method() === 'POST' ? req.postDataJSON() : undefined
    state.requests.push({ method: req.method(), path, body })
    const json = (value: unknown, status = 200) => route.fulfill({ json: value, status })

    if (path.endsWith('/summary'))
      return json({
        workspaceAvailable: state.workspaceAvailable,
        outputAvailable: state.outputAvailable,
        downloadsAvailable: state.downloadsAvailable,
        workspaceFreeBytes: 21474836480,
        outputFreeBytes: 10737418240,
        routes,
        settings: state.settings,
        compressatorium: state.compressatorium,
        stats: {
          queued: state.jobs.reduce((n, j) => n + j.queued, 0),
          running: state.jobs.reduce((n, j) => n + j.running, 0),
          completed: state.jobs.reduce((n, j) => n + j.completed, 0),
          failed: 0,
          outputs: state.outputs.length,
          outputBytes: state.outputs.reduce((n, o) => n + o.size, 0),
        },
      })
    if (path.endsWith('/sources')) {
      const search = (url.searchParams.get('search') || '').toLowerCase()
      const format = url.searchParams.get('format') || ''
      return json({
        sources: sources.filter(
          (s) =>
            (!search || s.name.toLowerCase().includes(search)) && (!format || s.format === format),
        ),
      })
    }
    if (path.endsWith('/plan')) return json(planFor(body.packageIds || [], body.route))
    if (path.endsWith('/jobs') && req.method() === 'POST') {
      const plan = planFor(body.packageIds || [], body.route)
      const job: Record<string, any> = {
        id: state.jobs.length + 1,
        kind: 'conversion',
        status: 'running',
        route: body.route,
        total: plan.items.length,
        queued: Math.max(0, plan.items.length - 1),
        running: plan.items.length ? 1 : 0,
        completed: 0,
        failed: 0,
        skipped: 0,
        bytesDone: Math.floor(plan.totalEstimatedBytes / 2),
        bytesTotal: plan.totalEstimatedBytes,
        percent: 50,
        etaSeconds: 30,
        currentName: plan.items[0]?.name || '',
        createdMs: 1700000000000,
        startedMs: 1700000000000,
        finishedMs: 0,
        error: '',
        polls: 0,
        items: plan.items.map((item, i) => ({
          id: i + 1,
          packageId: item.packageId,
          name: item.name,
          titleId: item.titleId,
          disc: item.disc,
          route: item.route,
          status: i === 0 ? 'running' : 'queued',
          bytesDone: i === 0 ? Math.floor(item.estimatedBytes / 2) : 0,
          bytesTotal: item.estimatedBytes,
          speedBps: i === 0 ? 1048576 : 0,
          outputName: item.outputName,
          outputSize: 0,
          sha256: '',
          errorKind: '',
          errorMessage: '',
          attempts: 1,
        })),
      }
      state.jobs = [job, ...state.jobs]
      const { items, polls, ...publicJob } = job
      return json(publicJob, 202)
    }
    if (path.endsWith('/jobs') && req.method() === 'GET') {
      advanceJobs()
      return json({
        jobs: state.jobs.map(({ items, polls, ...job }) => job),
      })
    }
    if (path.includes('/jobs/') && path.endsWith('/items')) {
      const job = state.jobs.find((j) => String(j.id) === path.split('/jobs/')[1].split('/')[0])
      return json({ items: job?.items || [] })
    }
    if (path.includes('/jobs/')) {
      const job = state.jobs.find((j) => String(j.id) === path.split('/jobs/')[1].split('/')[0])
      if (job) {
        if (path.endsWith('/pause')) job.status = 'paused'
        else if (path.endsWith('/cancel')) job.status = 'cancelled'
        else if (path.endsWith('/resume') || path.endsWith('/retry-failed')) job.status = 'running'
      }
      const { items, polls, ...publicJob } = job || {}
      return json(publicJob, 202)
    }
    if (path.endsWith('/outputs')) return json({ outputs: state.outputs })
    if (path.includes('/titles/'))
      return json({
        sources: sources.filter((s) => s.titleId === '4E000100'),
        previousResults: [output({})],
      })
    if (path.endsWith('/imports')) return json({ imports: state.imports })
    if (path.endsWith('/import')) {
      state.imports = state.imports.filter((f) => f.name !== body.name)
      const imported = output({
        id: 50,
        name: body.name,
        titleId: '4E000101',
        mediaId: 'C4000011',
        disc: 1,
        discs: 1,
        format: 'original-iso',
        route: 'import',
        size: 4294967296,
        sha256: 'd'.repeat(64),
        sourceName: body.name,
      })
      state.outputs = [imported, ...state.outputs]
      return json(imported)
    }
    if (path.endsWith('/compressatorium/test')) {
      state.compressatorium = {
        ...state.compressatorium,
        configured: true,
        capabilities: ['iso-to-zar', 'trim-xiso'],
        lastTestOk: true,
        lastTestError: '',
      }
      return json({ ok: true, version: '1.2.3', capabilities: ['iso-to-zar', 'trim-xiso'], error: '' })
    }
    if (path.endsWith('/settings')) {
      state.settings = {
        concurrency: body.concurrency,
        cpuLimit: body.cpuLimit,
        memoryLimitMB: body.memoryLimitMB,
        autoVerify: body.autoVerify,
      }
      state.compressatorium = {
        ...state.compressatorium,
        configured: true,
        enabled: body.compressatoriumEnabled,
        baseUrl: body.compressatoriumBaseUrl,
        // Write-only token: empty keeps the saved one.
        hasToken: body.compressatoriumToken ? true : state.compressatorium.hasToken,
      }
      return json({ settings: state.settings, compressatorium: state.compressatorium })
    }
    return json({ error: 'not_found' }, 404)
  })
  return state
}

test('routes, storage, select-all, plan dialog and job progress to completion', async ({
  page,
  nas,
}) => {
  const state = await mockConversion(page, { holdJobs: true })
  await login(page, nas)
  await page.getByRole('link', { name: 'Conversion Workshop', exact: true }).click()
  await expect(
    page.getByRole('heading', { name: 'Conversion Workshop', level: 1 }),
  ).toBeVisible()

  // Storage and stats.
  await expect(page.getByText('Workspace free space')).toBeVisible()
  await expect(page.getByText('20 GiB')).toBeVisible()
  await expect(page.getByText('Output free space')).toBeVisible()

  // Routes: available enabled, ZAR unavailable with its reason.
  await expect(page.getByLabel(/GOD to Reconstructed ISO/)).toBeChecked()
  await expect(page.getByLabel(/ISO to ZAR/)).toBeDisabled()
  await expect(page.getByText(/ZAR writing is not supported yet/)).toBeVisible()
  await expect(page.getByText(/not the original disc image/)).toBeVisible()

  // Sources with search and format filter.
  await expect(page.getByText('Alpha Quest', { exact: true })).toBeVisible()
  await expect(page.getByText('Beta Drift', { exact: true })).toBeVisible()
  await expect(page.getByLabel('Select Beta Drift for conversion')).toBeDisabled()
  await page.getByLabel('Search sources').fill('Beta')
  await expect(page.getByLabel('Convert sources').getByText('Alpha Quest', { exact: true })).toHaveCount(0)
  await page.getByLabel('Search sources').fill('')
  await page.getByLabel('Source format filter').selectOption('iso')
  await expect(page.getByLabel('Convert sources').getByText('Gamma Vale', { exact: true })).toHaveCount(0)
  await page.getByLabel('Source format filter').selectOption('')

  // Select all matching only adds sources the route can convert.
  await page.getByRole('button', { name: 'Select all matching' }).click()
  await expect(page.getByText('2 sources selected', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: 'Invert selection' }).click()
  await expect(page.getByText('0 sources selected', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: 'Select all matching' }).click()
  await page.getByRole('button', { name: 'Select none' }).click()
  await expect(page.getByText('0 sources selected', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: 'Select all matching' }).click()
  await expect(page.getByText('2 sources selected', { exact: true })).toBeVisible()

  // Plan dialog: items, estimates, destination, warnings, disclaimer.
  await page.getByRole('button', { name: 'Convert selected (2)' }).click()
  const dialog = page.getByRole('alertdialog', { name: 'Confirm conversion' })
  await expect(dialog.getByText(/Alpha Quest\.iso/)).toBeVisible()
  await expect(dialog.getByText('output/conversions')).toBeVisible()
  await expect(dialog.getByText(/Estimated sizes may differ/)).toBeVisible()
  await expect(dialog.getByText(/not bit-identical/)).toBeVisible()
  await dialog.getByLabel(/Verify each output/).check()
  await dialog.getByRole('button', { name: 'Confirm conversion' }).click()
  await expect
    .poll(() => state.requests.find((r) => r.method === 'POST' && r.path.endsWith('/conversion/jobs'))?.body)
    .toEqual({ packageIds: [101, 102], route: 'god-to-iso', verify: true })

  // Job panel: progress, current item, pause/resume, then completion.
  await expect(page.getByText(/Job 1 · conversion · god-to-iso · running/)).toBeVisible()
  await expect(page.getByLabel('Conversion job progress')).toHaveAttribute('aria-valuenow', '50')
  await expect(page.getByText(/Now converting:/)).toBeVisible()
  await expect(page.getByText(/ETA 30s/)).toBeVisible()
  await page.getByRole('button', { name: 'Pause job' }).click()
  await expect(page.getByText(/Job 1 · conversion · god-to-iso · paused/)).toBeVisible()
  await page.getByRole('button', { name: 'Resume job' }).click()
  await expect(page.getByRole('button', { name: 'Pause job' })).toBeVisible()
  state.holdJobs = false
  await expect(page.getByText(/Job 1 · conversion · god-to-iso · completed/)).toBeVisible({
    timeout: 10_000,
  })
  await expect(page.getByLabel('Conversion job progress')).toHaveAttribute('aria-valuenow', '100')
  await expect(page.getByText(/2 completed/)).toBeVisible()

  // New outputs land in the inventory with hash and provenance.
  const outputs = page.getByLabel('Conversion outputs')
  await expect(outputs.getByText('Alpha Quest.iso', { exact: true })).toBeVisible()
  await expect(outputs.getByText('Reconstructed ISO').first()).toBeVisible()
})

test('unavailable workspace and output storage banners block converting', async ({ page, nas }) => {
  await mockConversion(page, { workspaceAvailable: false, outputAvailable: false })
  await login(page, nas)
  await page.getByRole('link', { name: 'Conversion Workshop', exact: true }).click()

  await expect(page.getByText(/Conversion workspace unavailable/)).toBeVisible()
  await expect(page.getByText(/Conversion output area unavailable/)).toBeVisible()
  await page.getByRole('button', { name: 'Select all matching' }).click()
  await expect(page.getByText('2 sources selected', { exact: true })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Convert selected (2)' })).toBeDisabled()
})

test('outputs inventory, original ISO import, settings and Compressatorium test', async ({
  page,
  nas,
}) => {
  const state = await mockConversion(page)
  await login(page, nas)
  await page.getByRole('link', { name: 'Conversion Workshop', exact: true }).click()

  // Outputs inventory: taxonomy labels, short hash, provenance, disc info.
  const outputs = page.getByLabel('Conversion outputs')
  await expect(outputs.getByText('Reconstructed ISO')).toBeVisible()
  await expect(outputs.getByText('Trimmed XISO')).toBeVisible()
  await expect(outputs.getByText('aaaaaaaaaaaa…')).toBeVisible()
  await expect(outputs.getByText('Disc 1 of 2')).toBeVisible()

  // Original ISO import is separate from reconstruction.
  await expect(page.getByText(/does not by itself establish authorization/)).toBeVisible()
  await expect(page.getByText(/Matches a catalog title/)).toBeVisible()
  await page.getByRole('button', { name: 'Import Beta Drift.iso' }).click()
  await expect(page.getByText(/Imported Beta Drift\.iso into the output inventory/)).toBeVisible()
  expect(state.requests.find((r) => r.path.endsWith('/conversion/import'))?.body).toEqual({
    name: 'Beta Drift.iso',
  })
  await expect(page.getByText('No files waiting in the imports folder.')).toBeVisible()
  await expect(outputs.getByText('Original ISO')).toBeVisible()

  // Settings + Compressatorium: external, optional, shared-directory only.
  await expect(page.getByText(/external service you run yourself/)).toBeVisible()
  await expect(page.getByText(/no GOD support/)).toBeVisible()
  await page.getByLabel(/Concurrency/).fill('3')
  await page.getByLabel(/CPU limit/).fill('2')
  await page.getByLabel(/Memory limit/).fill('2048')
  await page.getByLabel(/Verify outputs automatically/).check()
  await page.getByLabel(/Enable Compressatorium/).check()
  await page.getByLabel('Compressatorium base URL').fill('http://compressatorium.local:8080')
  await page.getByLabel(/Compressatorium token/).fill('synthetic-token')
  await page.getByRole('button', { name: 'Add path mapping' }).click()
  await page.getByLabel('Local path', { exact: true }).fill('/output')
  await page.getByLabel('Remote path', { exact: true }).fill('/shared/output')
  await page.getByRole('button', { name: 'Save conversion settings' }).click()
  await expect(page.getByText('Conversion settings saved.')).toBeVisible()
  expect(
    state.requests.filter((r) => r.method === 'POST' && r.path.endsWith('/settings')).at(-1)?.body,
  ).toEqual({
    concurrency: 3,
    cpuLimit: 2,
    memoryLimitMB: 2048,
    autoVerify: true,
    compressatoriumEnabled: true,
    compressatoriumBaseUrl: 'http://compressatorium.local:8080',
    compressatoriumToken: 'synthetic-token',
    compressatoriumPathMappings: [{ local: '/output', remote: '/shared/output' }],
  })
  // Token is write-only: cleared after save, with a saved indicator.
  await expect(page.getByLabel(/Compressatorium token/)).toHaveValue('')
  await expect(page.getByText(/a token is saved; leave blank to keep it/)).toBeVisible()

  await page.getByRole('button', { name: 'Test Compressatorium connection' }).click()
  await expect(page.getByText(/Compressatorium connection OK · version 1\.2\.3/)).toBeVisible()
  await expect(page.getByText(/Compressatorium capabilities: iso-to-zar, trim-xiso/)).toBeVisible()
})

test('game detail convert section', async ({ page, nas }) => {
  const state = await mockConversion(page)
  await login(page, nas)
  await page.getByRole('link', { name: 'Local Library' }).click()
  await page.getByLabel('Search library').fill('Verdant Circuit')
  await page.getByText('Verdant Circuit', { exact: true }).first().click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByRole('heading', { name: 'Convert', exact: true })).toBeVisible()
  await expect(dialog.getByText(/Existing formats:/)).toBeVisible()
  await expect(dialog.getByText(/Previous conversion results/)).toBeVisible()
  await expect(dialog.getByText(/Estimated size/)).toBeVisible()
  await expect(dialog.getByText('output/conversions')).toBeVisible()
  await expect(dialog.getByText(/not the original disc image/)).toBeVisible()

  // Convert opens the shared plan dialog; confirming creates the job.
  await dialog.getByRole('button', { name: 'Convert', exact: true }).click()
  const plan = dialog.getByRole('alertdialog', { name: 'Confirm conversion' })
  await expect(plan.getByText('output/conversions')).toBeVisible()
  await plan.getByRole('button', { name: 'Confirm conversion' }).click()
  await expect
    .poll(() => state.requests.find((r) => r.method === 'POST' && r.path.endsWith('/conversion/jobs'))?.body)
    .toMatchObject({ route: 'god-to-iso', verify: false })
  await expect(dialog.getByText(/Conversion job started/)).toBeVisible()
})
