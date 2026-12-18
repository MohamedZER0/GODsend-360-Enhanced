import { expect, type Page } from '@playwright/test'
import { test } from './server'

// Unified Jobs page. /api/v1/jobs* is mocked with synthetic data against
// the backend contract in src/server/internal/nas/jobs.go; auth and the
// embedded client are the real server's.

async function login(page: Page, nas: { origin: string; username: string; password: string }) {
  await page.goto(nas.origin)
  await page.getByLabel('Username', { exact: true }).fill(nas.username)
  await page.getByLabel('Password', { exact: true }).fill(nas.password)
  await page.getByRole('button', { name: 'Sign in', exact: true }).click()
  await expect(page.getByRole('heading', { name: 'Dashboard', level: 1 })).toBeVisible()
}

type MockJob = Record<string, any>

const job = (over: MockJob): MockJob => ({
  id: 'conversion:1',
  type: 'conversion',
  numericId: 1,
  title: 'Alpha Quest conversion',
  status: 'running',
  total: 4,
  done: 1,
  failed: 0,
  skipped: 0,
  partial: 0,
  percent: 40,
  bytesDone: 1073741824,
  bytesTotal: 2684354560,
  speedBps: 1048576,
  etaSeconds: 90,
  stage: 'converting',
  current: 'Alpha Quest',
  error: '',
  createdMs: 1700000000000,
  startedMs: 1700000000000,
  finishedMs: 0,
  actions: ['pause', 'cancel'],
  ...over,
})

async function mockJobs(page: Page, initial: MockJob[]) {
  const state = {
    jobs: initial,
    requests: [] as { method: string; path: string; search: string; body?: unknown }[],
  }
  const summary = () => ({
    active: state.jobs.filter((j) => ['running', 'paused'].includes(j.status)).length,
    queued: state.jobs.filter((j) => j.status === 'queued').length,
    running: state.jobs.filter((j) => j.status === 'running').length,
    paused: state.jobs.filter((j) => j.status === 'paused').length,
    interrupted: state.jobs.filter((j) => j.status === 'interrupted').length,
    failedRecent: state.jobs.filter((j) => j.status === 'failed').length,
    failedRecentWindowHours: 24,
    heavyActive: state.jobs.filter(
      (j) => j.status === 'running' && ['conversion', 'iso-download'].includes(j.type),
    ).length,
    total: state.jobs.length,
    activeByType: {},
  })
  await page.route('**/api/v1/jobs**', (route) => {
    const req = route.request()
    const url = new URL(req.url())
    const body = req.method() === 'POST' ? req.postDataJSON() : undefined
    state.requests.push({ method: req.method(), path: url.pathname, search: url.search, body })
    const json = (value: unknown, status = 200) => route.fulfill({ json: value, status })

    if (url.pathname.endsWith('/jobs/summary')) return json(summary())
    if (req.method() === 'POST') {
      const [, , , , type, id, action] = url.pathname.split('/')
      const target = state.jobs.find((j) => j.type === type && String(j.numericId) === id)
      if (!target) return json({ error: 'not_found' }, 404)
      if (action === 'pause') {
        target.status = 'paused'
        target.stage = 'paused'
        target.actions = ['resume', 'cancel']
      } else if (action === 'resume' || action === 'retry-failed') {
        target.status = 'running'
        target.stage = 'converting'
        target.error = ''
        target.actions = ['pause', 'cancel']
      } else if (action === 'cancel') {
        target.status = 'cancelled'
        target.stage = 'cancelled'
        target.actions = []
        target.finishedMs = 1700000060000
      }
      return json(target, 202)
    }
    const type = url.searchParams.get('type') || ''
    const status = url.searchParams.get('status') || ''
    const limit = Number(url.searchParams.get('limit') || 50)
    return json({
      jobs: state.jobs
        .filter((j) => (!type || j.type === type) && (!status || j.status === status))
        .slice(0, limit),
      summary: summary(),
    })
  })
  return state
}

test('jobs page sections, progress, filters and actions', async ({ page, nas }) => {
  const state = await mockJobs(page, [
    job({}),
    job({
      id: 'tu-download:2',
      type: 'tu-download',
      numericId: 2,
      title: 'Beta Drift title update',
      status: 'queued',
      stage: 'queued',
      percent: 0,
      done: 0,
      bytesDone: 0,
      speedBps: 0,
      etaSeconds: -1,
      current: '',
      actions: ['cancel'],
    }),
    job({
      id: 'artwork:3',
      type: 'artwork',
      numericId: 3,
      title: 'Artwork batch',
      status: 'failed',
      stage: 'failed',
      percent: 75,
      done: 3,
      failed: 1,
      speedBps: 0,
      etaSeconds: 0,
      current: '',
      error: 'A metadata provider is unavailable.',
      finishedMs: 1700000060000,
      actions: ['retry-failed'],
    }),
    job({
      id: 'scan:4',
      type: 'scan',
      numericId: 4,
      title: 'Library scan',
      status: 'completed',
      stage: 'completed',
      percent: 100,
      done: 4,
      speedBps: 0,
      etaSeconds: 0,
      current: '',
      finishedMs: 1700000060000,
      actions: [],
    }),
  ])
  await login(page, nas)

  // Dashboard summary card + global nav badge (1 active + 1 queued).
  const card = page.getByLabel('Jobs summary')
  await expect(card.getByText(/1 active · 1 queued/)).toBeVisible()
  await expect(page.getByRole('link', { name: /Jobs/ })).toContainText('2')
  await expect(page).toHaveTitle('Dashboard · GODsend 360 Enhanced')

  await page.getByRole('link', { name: /Jobs/ }).click()
  await expect(page.getByRole('heading', { name: 'Jobs', level: 1 })).toBeVisible()
  await expect(page).toHaveTitle('Jobs · GODsend 360 Enhanced')
  await expect(page.getByText('Collections')).toBeVisible()
  await expect(page.getByText('Management')).toBeVisible()
  await expect(page.getByRole('link', { name: 'Title Update Packages' })).toBeVisible()

  // Sections with progress, speed/ETA, stage and failure message.
  const active = page.getByLabel('Active jobs')
  await expect(active.getByText('Alpha Quest conversion')).toBeVisible()
  await expect(active.getByText(/Stage: Converting/)).toBeVisible()
  await expect(active.getByText(/40% complete/)).toBeVisible()
  await expect(active.getByText(/1 MiB\/s/)).toBeVisible()
  await expect(active.getByText(/ETA 1m 30s/)).toBeVisible()
  await expect(active.getByLabel('Progress for Alpha Quest conversion')).toHaveAttribute(
    'aria-valuenow',
    '40',
  )
  await expect(page.getByLabel('Queued jobs').getByText('Beta Drift title update')).toBeVisible()
  const history = page.getByLabel('History jobs')
  await expect(history.getByText('A metadata provider is unavailable.')).toBeVisible()
  await expect(history.getByText('Library scan', { exact: true })).toBeVisible()
  await expect(page.getByText('Failed (last 24h)')).toBeVisible()

  // Type + status filters go to the server as query parameters.
  await page.getByLabel('Filter jobs by type').selectOption('artwork')
  await expect(page.getByText('Artwork batch')).toBeVisible()
  await expect(page.getByText('Alpha Quest conversion')).toHaveCount(0)
  expect(
    state.requests.some(
      (r) => r.method === 'GET' && r.path.endsWith('/jobs') && r.search.includes('type=artwork'),
    ),
  ).toBe(true)
  await page.getByLabel('Filter jobs by type').selectOption('')
  await page.getByLabel('Filter jobs by status').selectOption('queued')
  await expect(page.getByText('Beta Drift title update')).toBeVisible()
  await expect(page.getByText('Artwork batch')).toHaveCount(0)
  await page.getByLabel('Filter jobs by status').selectOption('')

  // Pause from the actions array, then resume appears.
  await page.getByRole('button', { name: 'Pause Alpha Quest conversion' }).click()
  await expect(page.getByText(/Pause requested for Alpha Quest conversion · now paused/)).toBeVisible()
  await expect(page.getByRole('button', { name: 'Resume Alpha Quest conversion' })).toBeVisible()
  expect(
    state.requests.find((r) => r.method === 'POST' && r.path.endsWith('/jobs/conversion/1/pause'))
      ?.body,
  ).toEqual({})

  // Retry a failed job.
  await page.getByRole('button', { name: 'Retry failed Artwork batch' }).click()
  await expect(page.getByText(/Retry failed requested for Artwork batch · now running/)).toBeVisible()
})

test('jobs page empty state', async ({ page, nas }) => {
  await mockJobs(page, [])
  await login(page, nas)
  await expect(page.getByLabel('Jobs summary').getByText('No jobs running right now.')).toBeVisible()
  await page.getByRole('link', { name: 'Jobs', exact: true }).click()
  await expect(page.getByText(/No jobs match these filters yet/)).toBeVisible()
})

test('login uses stored theme and jobs page fits a phone viewport', async ({ page, nas }) => {
  await mockJobs(page, [job({})])
  await page.addInitScript(() =>
    localStorage.setItem('display', JSON.stringify({ theme: 'light' })),
  )
  await page.setViewportSize({ width: 390, height: 844 })
  await login(page, nas)
  await expect(page.locator('html')).toHaveAttribute('data-theme', 'light')
  await page.getByRole('button', { name: 'Open navigation' }).click()
  await page.getByRole('link', { name: /Jobs/ }).click()
  await expect(page.getByRole('heading', { name: 'Jobs', level: 1 })).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
})
