import { useCallback, useEffect, useRef, useState } from 'react'
import { api } from './api'

// Phase 5A.1 batch metadata/artwork jobs.
//
// Backend contract (src/server/internal/nas/batch.go):
//   POST /library/metadata-jobs {mode, titleIds?, force?} -> job (202)
//   GET  /library/metadata-jobs -> {items: job[]} (newest first)
//   GET  /library/metadata-jobs/{id} -> job
//   GET  /library/metadata-jobs/{id}/items?status=failed|partial -> {items,total}
//   POST /library/metadata-jobs/{id}/pause|resume|cancel|retry-failed -> job
//   job = {id, mode, status, force, trigger, total, done, success, partial,
//          failed, skipped, remaining, running, error?}
//   item = {titleId, name, status, metadataOk, artworkOk, artworkStored,
//           attempts, errorKind?, provider?}
//   modes: all | missing-covers | metadata-only | artwork-only | selected
//   statuses: running | paused | interrupted | completed | cancelled
// Aliases from the original assumed contract (state, failures, ...) are
// still tolerated when reading responses.
// Until the endpoints exist the panel reports itself unavailable instead of
// breaking the surrounding page.

export type ArtworkJobMode = 'all' | 'missing-covers' | 'metadata-only' | 'artwork-only' | 'selected'

export type ArtworkJobFailure = {
  titleId?: string
  title?: string
  name?: string
  status?: string
  error?: string
  errorKind?: string
  message?: string
  provider?: string
  metadataOk?: boolean
  artworkOk?: boolean
  metadataRetrieved?: boolean
  artworkRetrieved?: boolean
}

export type ArtworkJob = {
  id: string | number
  state: string
  mode: string
  total: number
  done: number
  success: number
  failed: number
  remaining: number
  partial?: number
  skipped?: number
  running?: number
  error?: string
  currentTitle?: string
  failures?: ArtworkJobFailure[]
}

const modes: { value: ArtworkJobMode; label: string }[] = [
  { value: 'all', label: 'All titles' },
  { value: 'missing-covers', label: 'Missing covers only' },
  { value: 'metadata-only', label: 'Metadata only' },
  { value: 'artwork-only', label: 'Artwork only' },
  { value: 'selected', label: 'Selected titles (force refresh)' },
]

const activeStates = ['queued', 'running', 'pausing', 'cancelling']
const terminalStates = ['completed', 'complete', 'failed', 'cancelled', 'canceled', 'interrupted']

const failureText: Record<string, string> = {
  provider_unavailable:
    'provider unavailable (the provider may be discontinued or unreachable; other enabled providers still run)',
  provider_disabled: 'no metadata provider is enabled',
  malformed_response: 'provider returned a malformed response',
  not_found: 'not found at any enabled provider',
  untrusted_destination: 'provider destination was not trusted',
  invalid_artwork: 'provider artwork was not a valid image within size limits',
}

function normalizeJob(raw: unknown): ArtworkJob | undefined {
  if (!raw || typeof raw !== 'object') return undefined
  const job = (raw as { job?: unknown }).job ?? raw
  if (!job || typeof job !== 'object') return undefined
  const j = job as Partial<ArtworkJob> & { state?: string; status?: string }
  if (j.id === undefined || j.id === null) return undefined
  const total = j.total || 0
  const done = j.done ?? (j.success || 0) + (j.failed || 0)
  return {
    id: j.id,
    state: String(j.status || j.state || 'queued').toLowerCase(),
    mode: String(j.mode || ''),
    total,
    done,
    success: j.success || 0,
    failed: j.failed || 0,
    remaining: j.remaining ?? Math.max(0, total - done),
    partial: j.partial,
    skipped: j.skipped,
    running: j.running,
    error: j.error,
    currentTitle: j.currentTitle,
    failures: Array.isArray(j.failures) ? j.failures : undefined,
  }
}

function normalizeList(raw: unknown): ArtworkJob[] {
  const items = Array.isArray(raw)
    ? raw
    : ((raw as { items?: unknown[]; jobs?: unknown[] })?.items ??
      (raw as { jobs?: unknown[] })?.jobs ??
      [])
  return items.map(normalizeJob).filter((j): j is ArtworkJob => !!j)
}

type Props = {
  // Title IDs selected in the library grid; omit where there is no selection
  // (the "selected" mode is then hidden).
  selectedTitleIds?: string[]
  // Called when job progress changes so surrounding cards can refetch.
  onProgress?: () => void
}

export function ArtworkJobsPanel({ selectedTitleIds, onProgress }: Props) {
  const [job, setJob] = useState<ArtworkJob>()
  const [loaded, setLoaded] = useState(false)
  const [unavailable, setUnavailable] = useState(false)
  const [mode, setMode] = useState<ArtworkJobMode>('missing-covers')
  const [force, setForce] = useState(false)
  const [busy, setBusy] = useState(false)
  const [note, setNote] = useState('')
  const signature = useRef('')
  const progress = useRef(onProgress)
  progress.current = onProgress

  const apply = useCallback((next: ArtworkJob | undefined, announce: boolean) => {
    if (!next) return
    setJob(next)
    const sig = [next.id, next.state, next.done, next.success, next.failed].join('/')
    if (announce && signature.current && signature.current !== sig) progress.current?.()
    signature.current = sig
  }, [])

  const load = useCallback(async () => {
    try {
      const jobs = normalizeList(await api<unknown>('/library/metadata-jobs'))
      setUnavailable(false)
      // Prefer a live job; otherwise show the most recent one (newest first).
      apply(jobs.find((j) => activeStates.includes(j.state) || j.state === 'paused') ?? jobs[0], false)
    } catch {
      setUnavailable(true)
    } finally {
      setLoaded(true)
    }
  }, [apply])

  useEffect(() => {
    void load()
  }, [load])

  const active = !!job && activeStates.includes(job.state)
  useEffect(() => {
    if (!active || !job) return
    const id = job.id
    const timer = setInterval(() => {
      api<unknown>('/library/metadata-jobs/' + encodeURIComponent(String(id)))
        .then((raw) => apply(normalizeJob(raw), true))
        .catch(() => void load())
    }, 2000)
    return () => clearInterval(timer)
  }, [active, job?.id, apply, load]) // eslint-disable-line react-hooks/exhaustive-deps

  const act = async (fn: () => Promise<unknown>, done: string) => {
    setBusy(true)
    setNote('')
    try {
      const next = normalizeJob(await fn())
      if (next) apply(next, true)
      else await load()
      setNote(done)
    } catch (e) {
      setNote(e instanceof Error ? e.message : 'Request failed.')
    } finally {
      setBusy(false)
    }
  }

  const [items, setItems] = useState<ArtworkJobFailure[]>([])
  const jobKey = job ? job.id + '/' + job.state + '/' + job.failed + '/' + (job.partial || 0) : ''
  useEffect(() => {
    if (!job || activeStates.includes(job.state) || !(job.failed + (job.partial || 0))) {
      setItems([])
      return
    }
    let live = true
    const base = '/library/metadata-jobs/' + encodeURIComponent(String(job.id)) + '/items?limit=100&status='
    Promise.all([
      api<{ items: ArtworkJobFailure[] }>(base + 'failed').catch(() => ({ items: [] })),
      api<{ items: ArtworkJobFailure[] }>(base + 'partial').catch(() => ({ items: [] })),
    ]).then(([failed, partial]) => {
      if (live) setItems([...(failed.items || []), ...(partial.items || [])])
    })
    return () => {
      live = false
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [jobKey])

  const selected = selectedTitleIds || []
  const start = () =>
    void act(
      () =>
        api('/library/metadata-jobs', {
          mode,
          force: force || mode === 'selected',
          ...(mode === 'selected' ? { titleIds: selected } : {}),
        }),
      'Artwork job started.',
    )
  const control = (action: 'pause' | 'resume' | 'cancel' | 'retry-failed', done: string) => () =>
    void act(
      () => api('/library/metadata-jobs/' + encodeURIComponent(String(job!.id)) + '/' + action, {}),
      done,
    )

  const percent = job?.total ? Math.min(100, Math.round((job.done / job.total) * 100)) : 0
  const terminal = !!job && terminalStates.includes(job.state)
  const partialSuccess = !!job && ((job.partial || 0) > 0 || (job.success > 0 && job.failed > 0))
  const failures = items.length ? items : job?.failures || []

  return (
    <section className="panel artwork-jobs" aria-label="Batch metadata and artwork">
      <h2>Batch metadata &amp; artwork</h2>
      <p>
        Retrieve metadata and covers for many titles at once from the enabled providers. Library
        cards update as titles complete; source packages are never modified.
      </p>
      {unavailable ? (
        <p role="status">
          Batch artwork jobs are unavailable on this server yet.{' '}
          <button type="button" onClick={() => void load()}>
            Check again
          </button>
        </p>
      ) : (
        <>
          <div className="artwork-job-start">
            <label>
              Job mode
              <select
                aria-label="Artwork job mode"
                value={mode}
                onChange={(e) => setMode(e.target.value as ArtworkJobMode)}
              >
                {modes
                  .filter((m) => m.value !== 'selected' || selectedTitleIds !== undefined)
                  .map((m) => (
                    <option key={m.value} value={m.value} disabled={m.value === 'selected' && !selected.length}>
                      {m.label}
                      {m.value === 'selected' ? ' (' + selected.length + ' selected)' : ''}
                    </option>
                  ))}
              </select>
            </label>
            <label className="artwork-job-force">
              <input
                type="checkbox"
                checked={force || mode === 'selected'}
                disabled={mode === 'selected'}
                onChange={(e) => setForce(e.target.checked)}
              />
              Force refresh (re-fetch even when already cached)
            </label>
            <button
              type="button"
              disabled={busy || active || (mode === 'selected' && !selected.length)}
              onClick={start}
            >
              Start artwork job
            </button>
          </div>
          {!loaded ? (
            <p role="status">Loading artwork jobs…</p>
          ) : !job ? (
            <p role="status">No artwork job has run yet.</p>
          ) : (
            <div className="artwork-job-status">
              <p>
                <b>
                  Job {String(job.id)} · {job.state}
                  {job.mode ? ' · ' + job.mode : ''}
                </b>
                {active && job.currentTitle ? ' · now processing ' + job.currentTitle : ''}
              </p>
              <div
                className="artwork-job-progress"
                role="progressbar"
                aria-label="Artwork job progress"
                aria-valuemin={0}
                aria-valuemax={100}
                aria-valuenow={percent}
              >
                <span style={{ width: percent + '%' }} />
              </div>
              <p aria-live="polite">
                {job.done} of {job.total} processed · {job.success} succeeded · {job.failed}{' '}
                failed
                {job.partial ? ' · ' + job.partial + ' partial' : ''}
                {job.skipped ? ' · ' + job.skipped + ' skipped' : ''} · {job.remaining} remaining
              </p>
              {terminal && partialSuccess && (
                <p role="status" className="artwork-job-partial">
                  Partially complete — {job.success} succeeded and {job.failed} failed. This is not
                  a complete success: some titles may have metadata without artwork (or the
                  reverse). Review the failures below, then retry the failed titles.
                </p>
              )}
              {terminal && !partialSuccess && job.failed > 0 && (
                <p role="status" className="artwork-job-partial">
                  Finished with failures — no title completed successfully. Check the provider
                  status in Settings, then retry.
                </p>
              )}
              {job.state === 'completed' && job.failed === 0 && !(job.partial || 0) && (
                <p role="status">Complete — all {job.success} titles succeeded.</p>
              )}
              {(job.state === 'paused' || job.state === 'interrupted') && (
                <p role="status">
                  {job.state === 'paused' ? 'Paused' : 'Interrupted'} — resume to continue, or
                  cancel to stop this job.
                </p>
              )}
              {job.error && <p role="status">Job error: {failureText[job.error] || job.error}</p>}
              <div className="lib-art-actions">
                {active && (
                  <button type="button" disabled={busy} onClick={control('pause', 'Pause requested.')}>
                    Pause job
                  </button>
                )}
                {(active || job.state === 'paused' || job.state === 'interrupted') && (
                  <button type="button" disabled={busy} onClick={control('cancel', 'Cancel requested.')}>
                    Cancel job
                  </button>
                )}
                {(job.state === 'paused' || job.state === 'interrupted') && (
                  <button type="button" disabled={busy} onClick={control('resume', 'Job resumed.')}>
                    Resume job
                  </button>
                )}
                {terminal && job.failed + (job.partial || 0) > 0 && (
                  <button
                    type="button"
                    disabled={busy}
                    onClick={control('retry-failed', 'Retrying failed titles.')}
                  >
                    Retry failed titles
                  </button>
                )}
              </div>
              {!!failures.length && (
                <div className="artwork-job-failures">
                  <h3>Failures ({failures.length})</h3>
                  <ul>
                    {failures.slice(0, 20).map((f, i) => (
                      <li key={(f.titleId || f.title || 'failure') + '/' + i}>
                        <b>{f.title || f.name || f.titleId || 'Unknown title'}</b>
                        {(f.title || f.name) && f.titleId ? ' (' + f.titleId + ')' : ''} —{' '}
                        {(f.metadataRetrieved ?? f.metadataOk) && !(f.artworkRetrieved ?? f.artworkOk)
                          ? 'metadata retrieved, artwork failed'
                          : (f.artworkRetrieved ?? f.artworkOk) && !(f.metadataRetrieved ?? f.metadataOk)
                            ? 'artwork retrieved, metadata failed'
                            : f.status === 'partial'
                              ? 'partially retrieved'
                              : 'retrieval failed'}
                        {f.error || f.errorKind || f.message
                          ? ': ' +
                            (failureText[f.error || f.errorKind || ''] ||
                              f.message ||
                              f.error ||
                              f.errorKind) +
                            (f.provider ? ' (via ' + f.provider + ')' : '')
                          : ''}
                      </li>
                    ))}
                  </ul>
                  {failures.length > 20 && <p>…and {failures.length - 20} more failures.</p>}
                </div>
              )}
            </div>
          )}
        </>
      )}
      {note && <p role="status">{note}</p>}
    </section>
  )
}
