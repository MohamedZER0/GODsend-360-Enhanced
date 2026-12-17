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
  candidates: Record<string, any>[]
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
    providers: [
      { provider: 'native', available: true, state: 'available', reasonKind: '', reason: '' },
      {
        provider: 'compressatorium',
        available: true,
        state: 'connected',
        reasonKind: '',
        reason: '',
      },
    ],
  },
  {
    id: 'iso-to-xiso',
    label: 'ISO to Trimmed XISO',
    sourceFormat: 'iso',
    targetFormat: 'xiso-trimmed',
    available: true,
    reason: '',
    providers: [
      { provider: 'native', available: true, state: 'available', reasonKind: '', reason: '' },
      {
        provider: 'compressatorium',
        available: false,
        state: 'configured',
        reasonKind: 'missing_binary',
        reason: 'The external tool is not installed.',
      },
    ],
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
    providers: [
      {
        provider: 'native',
        available: false,
        state: 'unsupported',
        reasonKind: 'unsupported_version',
        reason: 'No native ZAR writer.',
      },
      {
        provider: 'compressatorium',
        available: false,
        state: 'configured',
        reasonKind: 'missing_binary',
        reason: 'The external tool is not installed.',
      },
    ],
  },
]

const output = (over: Record<string, any>) => ({
  id: 1,
  name: 'Alpha Quest (previous).iso',
  gameName: 'Alpha Quest',
  edition: 'Standard',
  region: 'PAL',
  state: 'present',
  verified: true,
  verifiedMs: 1700000000000,
  routes: ['iso-to-god', 'iso-to-xex'],
  sourceFormat: 'god',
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
        gameName: 'Beta Drift',
        titleId: '4E000101',
        mediaId: 'C4000011',
        disc: 1,
        discs: 1,
        format: 'xiso-trimmed',
        route: 'iso-to-xiso',
        sha256: 'b'.repeat(64),
        sourceName: 'Beta Drift',
        verified: false,
        verifiedMs: 0,
        routes: ['xex-to-god'],
      }),
      output({
        id: 3,
        name: 'Gamma Vale (missing).iso',
        gameName: 'Gamma Vale',
        titleId: '4E000102',
        mediaId: 'C4000012',
        disc: 1,
        discs: 1,
        format: 'iso-reconstructed',
        route: 'god-to-iso',
        sha256: 'e'.repeat(64),
        sourceName: 'Gamma Vale',
        state: 'missing',
        verified: false,
        verifiedMs: 0,
      }),
    ],
    candidates: [
      {
        id: 11,
        titleId: '4E000100',
        mediaId: 'C4000010',
        edition: 'Standard',
        region: 'PAL',
        disc: 1,
        discs: 2,
        provider: 'internet-archive',
        name: 'Alpha Quest (original).iso',
        size: 4294967296,
        sha256: 'f'.repeat(64),
        trustedHash: true,
        matchStatus: 'matched',
        discoveredMs: 1700000000000,
      },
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
    settings: {
      concurrency: 1,
      cpuLimit: 0,
      memoryLimitMB: 0,
      autoVerify: false,
      humanReadableNames: false,
      isoArchiveEnabled: true,
      isoArchiveItems: ['synthetic-archive-item'],
    },
    compressatorium: {
      configured: false,
      enabled: false,
      hasToken: false,
      baseUrl: '',
      version: '',
      state: 'configured',
      capabilities: [],
      capabilityDetails: [
        {
          route: 'iso-to-zar',
          tool: 'zar-tool',
          mode: 'external',
          available: false,
          reasonKind: 'missing_binary',
          reason: 'The external tool is not installed.',
        },
        {
          route: 'iso-to-xiso-external',
          tool: 'xiso-tool',
          mode: 'external',
          available: true,
          reasonKind: '',
          reason: '',
        },
      ],
      lastTestOk: false,
      lastTestError: '',
      pathMappings: [],
      mappingStatuses: [],
    },
    ...over,
  }

  const planFor = (
    packageIds: number[],
    route: string,
    outputIds: number[] = [],
    provider = '',
  ) => {
    const outputItems = outputIds.map((outputId) => {
      const source = state.outputs.find((o) => o.id === outputId)
      const name = source?.gameName || source?.name || 'Previous output'
      return {
        packageId: 0,
        outputId,
        provider: provider || 'native',
        sourceFormat: source?.format || '',
        gameName: name,
        name,
        titleId: source?.titleId || '4E000100',
        mediaId: source?.mediaId || 'C4000010',
        disc: source?.disc || 1,
        discs: source?.discs || 1,
        route,
        estimatedBytes: Math.floor((source?.size || 2147483648) / 2),
        outputName: name + ' (again).iso',
        conflict: '',
      }
    })
    const items = [...outputItems, ...packageIds.map((packageId) => {
      const source = sources.find((s) => s.packageId === packageId)
      const name = source?.name || 'Verdant Circuit'
      return {
        packageId,
        outputId: 0,
        provider: provider || 'native',
        sourceFormat: source?.format || '',
        gameName: name,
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
    })]
    return {
      items,
      totalEstimatedBytes: items.reduce((sum, item) => sum + item.estimatedBytes, 0),
      destination: 'output/conversions',
      warnings: ['Estimated sizes may differ from the final output size.'],
      provider: provider || 'native',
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
          item.stage = 'completed'
          item.percent = 100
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
      if (url.searchParams.get('filter') === 'god-without-original')
        return json({ sources: sources.filter((s) => s.format === 'god') })
      const search = (url.searchParams.get('search') || '').toLowerCase()
      const format = url.searchParams.get('format') || ''
      return json({
        sources: sources.filter(
          (s) =>
            (!search || s.name.toLowerCase().includes(search)) && (!format || s.format === format),
        ),
      })
    }
    if (path.endsWith('/iso-candidates/discover')) return json({ candidates: state.candidates })
    if (path.endsWith('/iso-candidates/plan'))
      return json({
        items: (body.candidateIds || []).map((candidateId: number) => {
          const candidate = state.candidates.find((c) => c.id === candidateId)
          return {
            candidateId,
            name: candidate?.name || 'Candidate',
            titleId: candidate?.titleId || '',
            mediaId: candidate?.mediaId || '',
            disc: candidate?.disc || 1,
            size: candidate?.size || 0,
            matchStatus: candidate?.matchStatus || 'matched',
            outputName: 'originals/' + (candidate?.name || 'candidate.iso'),
            conflict: '',
          }
        }),
        totalBytes: 4294967296,
        warnings: [
          'Owning a game is not authorization to download it. Only download original ISOs from items you are authorized to obtain.',
        ],
      })
    if (path.endsWith('/iso-candidates/confirm')) {
      state.candidates = state.candidates.map((c) => ({ ...c, matchStatus: 'downloaded' }))
      return json({ id: 99, kind: 'iso-download', status: 'running', route: 'iso-download' }, 202)
    }
    if (path.endsWith('/iso-candidates')) return json({ candidates: state.candidates })
    if (path.endsWith('/plan'))
      return json(planFor(body.packageIds || [], body.route, body.outputIds || [], body.provider))
    if (path.endsWith('/jobs') && req.method() === 'POST') {
      const plan = planFor(body.packageIds || [], body.route, body.outputIds || [], body.provider)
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
          sourceOutputId: item.outputId || 0,
          provider: item.provider || 'native',
          name: item.name,
          titleId: item.titleId,
          mediaId: item.mediaId,
          disc: item.disc,
          discs: item.discs,
          route: item.route,
          status: i === 0 ? 'running' : 'queued',
          stage: i === 0 ? 'converting' : 'preparing',
          percent: i === 0 ? 55 : 2,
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
    if (path.includes('/outputs/') && path.endsWith('/verify')) {
      const target = state.outputs.find(
        (o) => String(o.id) === path.split('/outputs/')[1].split('/')[0],
      )
      if (target) {
        target.verified = target.state === 'present'
        target.verifiedMs = 1700000060000
      }
      return json(target || { error: 'not_found' }, target ? 200 : 404)
    }
    if (path.includes('/outputs/') && path.endsWith('/delete')) {
      const target = state.outputs.find(
        (o) => String(o.id) === path.split('/outputs/')[1].split('/')[0],
      )
      if (!target || !body.confirm || target.format === 'iso-original')
        return json({ error: 'invalid_request' }, 400)
      state.outputs = state.outputs.filter((o) => o.id !== target.id)
      return json({ removed: true, id: target.id })
    }
    if (path.endsWith('/outputs')) {
      const search = (url.searchParams.get('search') || '').toLowerCase()
      const format = url.searchParams.get('format') || ''
      const outputState = url.searchParams.get('state') || ''
      return json({
        outputs: state.outputs.filter(
          (o) =>
            (!search ||
              [o.name, o.gameName, o.titleId, o.mediaId, o.edition]
                .join(' ')
                .toLowerCase()
                .includes(search)) &&
            (!format || o.format === format) &&
            (!outputState || o.state === outputState),
        ),
      })
    }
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
      return json({
        ok: true,
        version: '1.2.3',
        capabilities: ['iso-to-zar', 'trim-xiso'],
        capabilityDetails: state.compressatorium.capabilityDetails,
        mappingStatuses: [
          { local: '/output', remote: '/shared/output', ok: true, reasonKind: '', reason: '' },
        ],
        state: 'connected',
        error: '',
      })
    }
    if (path.endsWith('/settings')) {
      state.settings = {
        concurrency: body.concurrency,
        cpuLimit: body.cpuLimit,
        memoryLimitMB: body.memoryLimitMB,
        autoVerify: body.autoVerify,
        humanReadableNames: body.humanReadableNames,
        isoArchiveEnabled: body.isoArchiveEnabled,
        isoArchiveItems: body.isoArchiveItems,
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
  await expect(page.getByLabel('Conversion stage: Converting')).toBeVisible()
  await expect(page.getByText('Publishing', { exact: true })).toBeVisible()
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
  await expect(outputs.locator('table').getByText('Reconstructed ISO').first()).toBeVisible()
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
  await expect(outputs.locator('table').getByText('Reconstructed ISO').first()).toBeVisible()
  await expect(outputs.locator('table').getByText('Trimmed XISO')).toBeVisible()
  await expect(outputs.locator('table').getByText('Present').first()).toBeVisible()
  await expect(outputs.locator('table').getByText('Missing', { exact: true })).toBeVisible()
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
  await expect(outputs.locator('table').getByText('Original ISO')).toBeVisible()

  // Settings + Compressatorium: external, optional, shared-directory only.
  await expect(page.getByText(/external service you run yourself/)).toBeVisible()
  await expect(page.getByText(/no GOD support/)).toBeVisible()
  await page.getByLabel(/Concurrency/).fill('3')
  await page.getByLabel(/CPU limit/).fill('2')
  await page.getByLabel(/Memory limit/).fill('2048')
  await page.getByLabel(/Verify outputs automatically/).check()
  await page.getByLabel(/Human-readable output filenames/).check()
  await expect(page.getByLabel(/Enable original ISO acquisition/)).toBeChecked()
  await page.getByLabel(/Allowlisted archive items/).fill('synthetic-archive-item\nsecond-item')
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
    humanReadableNames: true,
    isoArchiveEnabled: true,
    isoArchiveItems: ['synthetic-archive-item', 'second-item'],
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
  await expect(page.getByLabel('Compressatorium capability details')).toContainText(
    'The external tool is not installed.',
  )
  await expect(page.getByText('Compressatorium state:')).toContainText('Connected')
})

test('provider selection, outputs inventory actions and ISO acquisition', async ({ page, nas }) => {
  const state = await mockConversion(page)
  await login(page, nas)
  await page.getByRole('link', { name: 'Conversion Workshop', exact: true }).click()

  // Capability details + provider states are visible before choosing.
  await expect(page.getByLabel('Compressatorium capability details')).toContainText('iso-to-zar')
  await expect(page.getByText(/Compressatorium: unavailable \(Configured\)/).first()).toBeVisible()

  // Choose a route with both providers and pick Compressatorium.
  await page.getByLabel(/ISO to Extracted XEX/).check()
  const providerPicker = page.getByRole('group', { name: 'Conversion provider' })
  await expect(providerPicker.getByText('Native (this server)')).toBeVisible()
  await expect(providerPicker.getByText('Connected')).toBeVisible()
  await providerPicker.getByLabel(/Compressatorium/).check()
  await page.getByLabel('Select Beta Drift for conversion').check()
  await page.getByRole('button', { name: 'Convert selected (1)' }).click()
  const dialog = page.getByRole('alertdialog', { name: 'Confirm conversion' })
  await expect(dialog.getByText(/using Compressatorium/)).toBeVisible()
  await dialog.getByRole('button', { name: 'Confirm conversion' }).click()
  await expect
    .poll(
      () =>
        state.requests.filter((r) => r.method === 'POST' && r.path.endsWith('/conversion/jobs'))
          .at(-1)?.body,
    )
    .toMatchObject({ packageIds: [103], route: 'iso-to-xex', provider: 'compressatorium' })

  // Outputs: search/filter, state badges, re-verify, convert again, removal.
  const outputs = page.getByLabel('Conversion outputs')
  await outputs.getByLabel('Search outputs').fill('Gamma')
  await expect(outputs.getByText('Gamma Vale (missing).iso')).toBeVisible()
  await expect(outputs.getByText('Alpha Quest (previous).iso')).toHaveCount(0)
  await outputs.getByLabel('Search outputs').fill('')
  await outputs.getByLabel('Output state filter').selectOption('missing')
  await expect(outputs.locator('table').getByText('Missing', { exact: true })).toBeVisible()
  await expect(outputs.getByText('Beta Drift.xiso')).toHaveCount(0)
  await outputs.getByLabel('Output state filter').selectOption('')
  await outputs.getByRole('button', { name: 'Re-verify Beta Drift.xiso' }).click()
  await expect(outputs.getByText(/Re-verified Beta Drift\.xiso: Present/)).toBeVisible()

  await outputs.getByRole('button', { name: 'Convert Alpha Quest (previous).iso again' }).click()
  await expect(page.getByText(/selected as a conversion source/)).toBeVisible()
  await expect(page.getByText(/1 output source/)).toBeVisible()
  await page.getByRole('button', { name: /Convert selected/ }).first().click()
  const againDialog = page.getByRole('alertdialog', { name: 'Confirm conversion' })
  await expect(againDialog.getByText(/from previous output/)).toBeVisible()
  await againDialog.getByRole('button', { name: 'Confirm conversion' }).click()
  await expect
    .poll(
      () =>
        state.requests.filter((r) => r.method === 'POST' && r.path.endsWith('/conversion/jobs'))
          .at(-1)?.body,
    )
    .toMatchObject({ outputIds: [1] })

  await outputs.getByRole('button', { name: 'Remove Beta Drift.xiso' }).click()
  const removal = page.getByRole('alertdialog', { name: 'Confirm output removal' })
  await expect(removal.getByText(/Only generated outputs can be removed/)).toBeVisible()
  await removal.getByRole('button', { name: 'Confirm removal' }).click()
  await expect(outputs.getByText(/Removed generated output Beta Drift\.xiso/)).toBeVisible()
  expect(
    state.requests.find((r) => r.path.endsWith('/outputs/2/delete'))?.body,
  ).toEqual({ confirm: true })

  // ISO acquisition: candidates, GOD-without-original filter, plan + confirm.
  const iso = page.getByLabel('Original ISO acquisition')
  await expect(iso.getByText('Alpha Quest (original).iso')).toBeVisible()
  await expect(iso.getByText(/Matches a library edition/).first()).toBeVisible()
  await iso.getByLabel(/Only GOD games without an original ISO/).check()
  await expect(iso.getByText(/GOD sources without an original ISO/)).toBeVisible()
  await iso.getByRole('button', { name: 'Discover candidates' }).click()
  await expect(iso.getByText(/Discovery finished: 1 candidate/)).toBeVisible()
  await iso.getByLabel('Select ISO candidate Alpha Quest (original).iso').check()
  await iso.getByRole('button', { name: /Preview download plan/ }).click()
  const isoPlan = page.getByRole('alertdialog', { name: 'Confirm ISO download' })
  await expect(isoPlan.getByText(/originals\/Alpha Quest \(original\)\.iso/)).toBeVisible()
  await expect(isoPlan.getByText(/not authorization to download/)).toBeVisible()
  await isoPlan.getByRole('button', { name: 'Confirm download' }).click()
  await expect(iso.getByText(/Original ISO download started/)).toBeVisible()
  expect(
    state.requests.find((r) => r.path.endsWith('/iso-candidates/confirm'))?.body,
  ).toEqual({ candidateIds: [11], confirm: true })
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
