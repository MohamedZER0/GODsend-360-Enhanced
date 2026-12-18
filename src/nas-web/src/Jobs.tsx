import { useCallback, useEffect, useRef, useState } from 'react'
import { ArrowRight } from 'lucide-react'
import { api, bytes } from './api'
import './jobs.css'

// Unified Jobs (v1.0.0): one list/summary/control surface over scans,
// artwork batch, title-update check/download and conversion/ISO-download
// jobs. Backend contract (all under /api/v1, authenticated):
//   GET  /jobs?type=&status=&limit= -> {jobs, summary}
//   GET  /jobs/summary -> summary
//   POST /jobs/{type}/{numericId}/{pause|resume|cancel|retry-failed} {}
//        -> 202 unified job (post-action state; scan cancel is async)
// Job starts stay on the per-engine pages; this page only reports and
// controls. Buttons render only from each job's `actions` array, so the
// UI never offers a transition the owning engine would reject.

export type UnifiedJob = {
  id: string // "type:numericId"
  type: string
  numericId: number
  title: string
  status: string
  total: number
  done: number
  failed: number
  skipped: number
  partial: number
  percent: number // 0-100, -1 indeterminate
  bytesDone: number
  bytesTotal: number
  speedBps: number
  etaSeconds: number // -1 unknown, 0 no work left
  stage: string
  current?: string
  error?: string
  createdMs: number
  startedMs: number
  finishedMs: number
  actions: string[]
}
export type JobsSummary = {
  active: number // running + paused
  queued: number
  running: number
  paused: number
  interrupted: number
  failedRecent: number
  failedRecentWindowHours: number
  heavyActive: number
  total: number
  activeByType: Record<string, number>
}

export const jobTypeLabels: Record<string, string> = {
  scan: 'Library scan',
  artwork: 'Artwork',
  'tu-check': 'Title update check',
  'tu-download': 'Title update download',
  conversion: 'Conversion',
  'iso-download': 'Original ISO download',
  verification: 'Verification',
}
const typeOptions: [string, string][] = [
  ['', 'All job types'],
  ...Object.entries(jobTypeLabels),
]
const statusOptions: [string, string][] = [
  ['', 'All statuses'],
  ['queued', 'Queued'],
  ['running', 'Running'],
  ['paused', 'Paused'],
  ['completed', 'Completed'],
  ['failed', 'Failed'],
  ['cancelled', 'Cancelled'],
  ['interrupted', 'Interrupted'],
]
const actionLabels: Record<string, string> = {
  pause: 'Pause',
  resume: 'Resume',
  cancel: 'Cancel',
  'retry-failed': 'Retry failed',
}
const stageLabels: Record<string, string> = {
  queued: 'Queued',
  preparing: 'Preparing',
  validating: 'Validating',
  converting: 'Converting',
  downloading: 'Downloading',
  checking: 'Checking',
  scanning: 'Scanning',
  verifying: 'Verifying',
  publishing: 'Publishing',
  completed: 'Completed',
  failed: 'Failed',
  cancelled: 'Cancelled',
  paused: 'Paused',
  interrupted: 'Interrupted',
  running: 'Running',
}
export const stageLabel = (stage: string) =>
  stageLabels[(stage || '').toLowerCase()] ||
  (stage ? stage.charAt(0).toUpperCase() + stage.slice(1).replace(/[_-]+/g, ' ') : '')

const fmt = (n: number) => (n || 0).toLocaleString('en')
const whenMs = (ms: number) =>
  ms
    ? new Date(ms).toLocaleString('en', {
        month: 'short',
        day: 'numeric',
        hour: 'numeric',
        minute: '2-digit',
      })
    : ''
const errorText = (e: unknown) => (e instanceof Error ? e.message : 'Request failed.')
export const fmtEta = (seconds?: number) => {
  if (seconds === undefined || seconds === null || seconds < 0) return 'unknown'
  const total = Math.round(seconds)
  if (total < 60) return total + 's'
  const minutes = Math.floor(total / 60)
  if (minutes < 60) return minutes + 'm ' + (total % 60) + 's'
  return Math.floor(minutes / 60) + 'h ' + (minutes % 60) + 'm'
}

const isActive = (j: UnifiedJob) => j.status === 'running' || j.status === 'paused'
const isQueued = (j: UnifiedJob) => j.status === 'queued'

function JobCard({
  job,
  busy,
  onAction,
}: {
  job: UnifiedJob
  busy: boolean
  onAction: (job: UnifiedJob, action: string) => void
}) {
  const indeterminate = job.percent < 0
  // Never sit at 100% before completion (verifying/publishing included).
  const percent = indeterminate
    ? 0
    : Math.max(0, Math.min(job.status === 'completed' ? 100 : 99, Math.round(job.percent)))
  const live = isActive(job) || isQueued(job)
  const counts = [
    job.total ? fmt(job.done) + ' of ' + fmt(job.total) + ' done' : '',
    job.failed ? fmt(job.failed) + ' failed' : '',
    job.skipped ? fmt(job.skipped) + ' skipped' : '',
    job.partial ? fmt(job.partial) + ' partial' : '',
  ].filter(Boolean)
  return (
    <article className="panel jobs-card" aria-label={job.title || jobTypeLabels[job.type] || job.type}>
      <header>
        <div>
          <b>{job.title || jobTypeLabels[job.type] || job.type}</b>
          <small>
            {jobTypeLabels[job.type] || job.type} · Job {fmt(job.numericId)}
            {job.stage ? ' · Stage: ' + stageLabel(job.stage) : ''}
          </small>
        </div>
        <span className={'badge ' + job.status}>{job.status}</span>
      </header>
      <div
        className={'jobs-progress' + (indeterminate && live ? ' jobs-progress-indeterminate' : '')}
        role="progressbar"
        aria-label={'Progress for ' + (job.title || job.type)}
        aria-valuemin={0}
        aria-valuemax={100}
        {...(indeterminate ? {} : { 'aria-valuenow': percent })}
      >
        <span style={indeterminate ? undefined : { width: percent + '%' }} />
      </div>
      <p aria-live={live ? 'polite' : undefined}>
        {indeterminate ? 'Calculating…' : percent + '% complete'}
        {counts.length ? ' · ' + counts.join(' · ') : ''}
      </p>
      {(job.bytesTotal > 0 || job.bytesDone > 0 || live) && (
        <p>
          {job.bytesTotal
            ? bytes(job.bytesDone) + ' of ' + bytes(job.bytesTotal)
            : bytes(job.bytesDone) + ' processed (total size unknown)'}
          {live && job.speedBps ? ' · ' + bytes(job.speedBps) + '/s' : ''}
          {live ? ' · ETA ' + fmtEta(job.etaSeconds) : ''}
        </p>
      )}
      {job.current && (
        <p>
          Current: <b>{job.current}</b>
        </p>
      )}
      <p className="jobs-meta">
        {job.createdMs ? 'Created ' + whenMs(job.createdMs) : ''}
        {job.startedMs ? ' · Started ' + whenMs(job.startedMs) : ''}
        {job.finishedMs ? ' · Finished ' + whenMs(job.finishedMs) : ''}
      </p>
      {job.error && (
        <p className="jobs-error" role="alert">
          {job.error}
        </p>
      )}
      {!!job.actions?.length && (
        <div className="jobs-actions">
          {job.actions.map((action) => (
            <button
              key={action}
              type="button"
              disabled={busy}
              aria-label={(actionLabels[action] || action) + ' ' + (job.title || job.type)}
              onClick={() => onAction(job, action)}
            >
              {actionLabels[action] || action}
            </button>
          ))}
        </div>
      )}
    </article>
  )
}

export function JobsPage() {
  const [jobs, setJobs] = useState<UnifiedJob[]>([])
  const [summary, setSummary] = useState<JobsSummary>()
  const [loaded, setLoaded] = useState(false)
  const [error, setError] = useState('')
  const [note, setNote] = useState('')
  const [type, setType] = useState('')
  const [status, setStatus] = useState('')
  const [limit, setLimit] = useState(50)
  const [busyId, setBusyId] = useState('')
  const request = useRef(0)

  const load = useCallback(async () => {
    const id = ++request.current
    const params = new URLSearchParams()
    if (type) params.set('type', type)
    if (status) params.set('status', status)
    params.set('limit', String(limit))
    try {
      const res = await api<{ jobs: UnifiedJob[]; summary: JobsSummary }>('/jobs?' + params)
      if (request.current !== id) return
      setJobs(res.jobs || [])
      setSummary(res.summary)
      setError('')
    } catch (e) {
      if (request.current === id) setError(errorText(e))
    } finally {
      if (request.current === id) setLoaded(true)
    }
  }, [type, status, limit])

  useEffect(() => {
    void load()
  }, [load])

  const anyLive =
    jobs.some((j) => isActive(j) || isQueued(j)) ||
    !!summary && summary.active + summary.queued > 0
  useEffect(() => {
    if (!anyLive) return
    const timer = setInterval(() => void load(), 2000)
    return () => clearInterval(timer)
  }, [anyLive, load])

  const act = (job: UnifiedJob, action: string) => {
    setBusyId(job.id)
    setNote('')
    api<UnifiedJob>(
      '/jobs/' +
        encodeURIComponent(job.type) +
        '/' +
        encodeURIComponent(String(job.numericId)) +
        '/' +
        encodeURIComponent(action),
      {},
    )
      .then(async (next) => {
        setNote(
          (actionLabels[action] || action) +
            ' requested for ' +
            (job.title || job.type) +
            (next?.status ? ' · now ' + next.status : '') +
            '.',
        )
        await load()
      })
      .catch((e) => setNote(errorText(e)))
      .finally(() => setBusyId(''))
  }

  const sections: [string, UnifiedJob[]][] = [
    ['Active', jobs.filter(isActive)],
    ['Queued', jobs.filter(isQueued)],
    ['History', jobs.filter((j) => !isActive(j) && !isQueued(j))],
  ]
  const stats: [string, string][] = summary
    ? [
        ['Active', fmt(summary.active)],
        ['Queued', fmt(summary.queued)],
        ['Running', fmt(summary.running)],
        ['Paused', fmt(summary.paused)],
        ['Interrupted', fmt(summary.interrupted)],
        [
          'Failed (last ' + fmt(summary.failedRecentWindowHours) + 'h)',
          fmt(summary.failedRecent),
        ],
        ['Heavy jobs active', fmt(summary.heavyActive)],
        ['Total jobs', fmt(summary.total)],
      ]
    : []

  return (
    <div className="jobs">
      <p className="jobs-intro">
        Every background job on this server in one place: scans, artwork, title updates,
        conversions and original ISO downloads. Start jobs from their own pages; pause, resume,
        cancel or retry them here.
      </p>
      {!!stats.length && (
        <div className="jobs-stats">
          {stats.map(([label, value]) => (
            <div key={label} className="panel jobs-stat">
              <span>{label}</span>
              <b>{value}</b>
            </div>
          ))}
        </div>
      )}
      <div className="jobs-bar">
        <label>
          Type
          <select
            aria-label="Filter jobs by type"
            value={type}
            onChange={(e) => setType(e.target.value)}
          >
            {typeOptions.map(([value, label]) => (
              <option key={value} value={value}>
                {label}
              </option>
            ))}
          </select>
        </label>
        <label>
          Status
          <select
            aria-label="Filter jobs by status"
            value={status}
            onChange={(e) => setStatus(e.target.value)}
          >
            {statusOptions.map(([value, label]) => (
              <option key={value} value={value}>
                {label}
              </option>
            ))}
          </select>
        </label>
        <label>
          Show
          <select
            aria-label="Jobs to show"
            value={limit}
            onChange={(e) => setLimit(Number(e.target.value))}
          >
            {[25, 50, 100, 200].map((n) => (
              <option key={n} value={n}>
                {n} jobs
              </option>
            ))}
          </select>
        </label>
        <button type="button" onClick={() => void load()}>
          Refresh jobs
        </button>
      </div>
      {note && <p role="status">{note}</p>}
      {error ? (
        <div className="notice" role="alert">
          Jobs are unavailable. {error}
          <button type="button" onClick={() => void load()}>
            Retry
          </button>
        </div>
      ) : !loaded ? (
        <p role="status">Loading jobs…</p>
      ) : !jobs.length ? (
        <section className="panel">
          <p className="empty">
            No jobs match these filters yet. Start a scan, artwork batch, title update check or
            conversion and it will appear here.
          </p>
        </section>
      ) : (
        sections
          .filter(([, list]) => list.length)
          .map(([label, list]) => (
            <section key={label} aria-label={label + ' jobs'} className="jobs-section">
              <h2>
                {label} <span className="jobs-count">({fmt(list.length)})</span>
              </h2>
              <div className="jobs-list">
                {list.map((job) => (
                  <JobCard key={job.id} job={job} busy={busyId === job.id} onAction={act} />
                ))}
              </div>
            </section>
          ))
      )}
    </div>
  )
}

// Dashboard card; summary is polled once by the workspace shell (it also
// drives the nav badge), so this stays presentational.
export function JobsSummaryCard({ summary }: { summary?: JobsSummary }) {
  const stats: [string, string][] = summary
    ? [
        ['Active', fmt(summary.active)],
        ['Queued', fmt(summary.queued)],
        ['Paused', fmt(summary.paused)],
        ['Interrupted', fmt(summary.interrupted)],
        ['Failed (recent)', fmt(summary.failedRecent)],
        ['Heavy jobs active', fmt(summary.heavyActive)],
      ]
    : []
  return (
    <section className="panel jobs-dashboard" aria-label="Jobs summary">
      <header>
        <h2>Jobs</h2>
        <a href="#jobs">
          View jobs <ArrowRight />
        </a>
      </header>
      {summary ? (
        summary.active + summary.queued > 0 ? (
          <p role="status">
            {fmt(summary.active)} active · {fmt(summary.queued)} queued
            {summary.heavyActive ? ' · ' + fmt(summary.heavyActive) + ' heavy' : ''}
          </p>
        ) : (
          <p role="status">No jobs running right now.</p>
        )
      ) : (
        <p role="status">Loading job summary…</p>
      )}
      {!!stats.length && (
        <div className="jobs-stats">
          {stats.map(([label, value]) => (
            <div key={label} className="jobs-stat">
              <span>{label}</span>
              <b>{value}</b>
            </div>
          ))}
        </div>
      )}
    </section>
  )
}
