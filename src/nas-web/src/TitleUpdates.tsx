import { Fragment, useCallback, useEffect, useRef, useState } from 'react'
import { TriangleAlert } from 'lucide-react'
import { api, bytes } from './api'
import './title-updates.css'

// Phase 5B Title Update Manager.
//
// Backend contract (all under /api/v1):
//   GET  /title-updates/summary
//   GET  /title-updates/games?search=&filter=all|compatible|unknown|local|unchecked
//   GET  /title-updates/titles/{titleId}
//   POST /title-updates/titles/{titleId}/check {} -> 202 job
//   POST /title-updates/check {titleIds?, all?} -> 202 job
//   POST /title-updates/download {updateIds, confirm?, allowUnknown?} -> 202 job
//   GET  /title-updates/jobs -> {jobs}; GET /title-updates/jobs/{id}
//   GET  /title-updates/jobs/{id}/items -> {items}
//   POST /title-updates/jobs/{id}/pause|resume|cancel|retry-failed {} -> 202 job
//   POST /title-updates/updates/{id}/verify {} -> {id, verification, sha256, errorKind}
//   GET  /title-updates/imports -> {imports, available}
//   POST /title-updates/import {filename} -> update
//   GET|POST /title-updates/settings
//
// Downloads are staging-only: files land in the downloads area on this
// server. Nothing here ever installs or activates an update on a console,
// and there are deliberately no install/activate actions in this UI.

export type TuSummary = {
  downloadsAvailable: boolean
  downloadsFreeBytes: number
  gamesChecked: number
  gamesWithLocalUpdates: number
  gamesWithCompatibleUpdates: number
  gamesWithUnknownCompatibility: number
  pendingDownloads: number
  failedDownloads: number
  activeJobId?: number | string | null
}
export type TuGame = {
  titleId: string
  name: string
  mediaIds: string[]
  editions: { name: string; mediaId: string; disc: number; discs: number; version: number }[]
  localUpdateCount: number
  remoteUpdateCount: number
  compatibleCount: number
  unknownCount: number
  incompatibleCount: number
  downloadedCount: number
  checkedMs: number
  checkStatus: string
}
export type TuUpdate = {
  id: number | string
  provider: string
  mediaId: string
  baseVersion: number
  tuNumber: number
  rawVersion: number
  name: string
  size: number
  contentId: string
  filename: string
  status: string
  verification: string
  compatibility: string
  compatibilityReason: string
  errorKind: string
  sourceHost: string
  discoveredMs: number
  downloadedMs: number
  verifiedMs: number
  sha256: string
}
export type TuTitle = {
  titleId: string
  name: string
  bases: { mediaId: string; edition: string; disc: number; discs: number; version: number; baseVersion: number }[]
  localUpdates: {
    packageId: number
    name: string
    mediaId: string
    tuNumber: number
    rawVersion: number
    baseVersion: number
    compatibility: string
    confirmed: boolean
    legacyCache: boolean
  }[]
  updates: TuUpdate[]
  checkedMs: number
  checkStatus: string
  checkError: string
}
export type TuJob = {
  id: number | string
  kind: string
  status: string
  total: number
  pending: number
  running: number
  success: number
  failed: number
  skipped: number
  bytesDone: number
  bytesTotal: number
  speedBps: number
  createdMs: number
  startedMs: number
  finishedMs: number
  error: string
}
type TuJobItem = {
  itemKey: string
  titleId: string
  updateId: number | string
  status: string
  bytesDone: number
  bytesTotal: number
  speedBps: number
  attempts: number
  errorKind: string
}
type TuSettings = {
  xboxUnityTitleUpdatesEnabled: boolean
  internetArchiveEnabled: boolean
  archiveItems: string[]
  downloadsAvailable: boolean
  downloadsFreeBytes: number
  xboxUnityProviderEnabled: boolean
}
type TuImport = { filename: string; size: number }

const activeStates = ['queued', 'running', 'pausing', 'cancelling']
const terminalStates = ['completed', 'complete', 'failed', 'cancelled', 'canceled', 'interrupted']
const isActive = (j?: TuJob) => !!j && activeStates.includes(j.status)
const fmt = (n: number) => (n || 0).toLocaleString('en')
const whenMs = (ms: number) =>
  ms
    ? new Date(ms).toLocaleString('en', {
        month: 'short',
        day: 'numeric',
        hour: 'numeric',
        minute: '2-digit',
      })
    : 'Never'
const errorText = (e: unknown) => (e instanceof Error ? e.message : 'Request failed.')
const compatOf = (u: TuUpdate) => (u.compatibility || 'unknown').toLowerCase()
const downloaded = (u: TuUpdate) =>
  ['downloaded', 'verified'].includes((u.status || '').toLowerCase()) || !!u.downloadedMs

export function CompatibilityBadge({ value }: { value: string }) {
  const v = (value || 'unknown').toLowerCase()
  return <span className={'tu-badge tu-' + v}>{v.charAt(0).toUpperCase() + v.slice(1)}</span>
}

function Disclaimer() {
  return (
    <p className="tu-disclaimer">
      Downloads are staged on this server only. This tool never installs or activates a title
      update on a console.
    </p>
  )
}

// ---------------------------------------------------------------------------
// Per-title update list: used by the manager's expanded game row and by the
// game detail dialog. Handles selection, unknown-compatibility override
// gating, the batch download confirmation dialog and verification.
// ---------------------------------------------------------------------------
export function TitleUpdateBrowser({
  titleId,
  onJobStarted,
  reloadKey = 0,
}: {
  titleId: string
  onJobStarted?: () => void
  reloadKey?: number
}) {
  const [detail, setDetail] = useState<TuTitle>()
  const [unavailable, setUnavailable] = useState(false)
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)
  const [selected, setSelected] = useState<string[]>([])
  const [compatibleOnly, setCompatibleOnly] = useState(false)
  const [confirming, setConfirming] = useState(false)
  const [allowUnknown, setAllowUnknown] = useState(false)
  const [imports, setImports] = useState<{ imports: TuImport[]; available: boolean }>()
  const [showImports, setShowImports] = useState(false)

  const load = useCallback(async () => {
    try {
      const next = await api<TuTitle>('/title-updates/titles/' + encodeURIComponent(titleId))
      setDetail(next)
      setUnavailable(false)
      // Drop selections that no longer exist or became ineligible.
      setSelected((ids) =>
        ids.filter((id) =>
          next.updates.some(
            (u) => String(u.id) === id && compatOf(u) !== 'incompatible' && !downloaded(u),
          ),
        ),
      )
    } catch {
      setUnavailable(true)
    }
  }, [titleId])

  useEffect(() => {
    void load()
  }, [load, reloadKey])

  const act = async (fn: () => Promise<string>) => {
    setBusy(true)
    setNote('')
    try {
      setNote(await fn())
    } catch (e) {
      setNote(errorText(e))
    } finally {
      setBusy(false)
    }
  }

  if (unavailable)
    return (
      <p role="status">
        Title update information is unavailable for this title.{' '}
        <button type="button" onClick={() => void load()}>
          Check again
        </button>
      </p>
    )
  if (!detail) return <p role="status">Loading title updates…</p>

  const updates = compatibleOnly
    ? detail.updates.filter((u) => compatOf(u) === 'compatible')
    : detail.updates
  const chosen = detail.updates.filter((u) => selected.includes(String(u.id)))
  const chosenUnknown = chosen.filter((u) => compatOf(u) === 'unknown')
  const chosenBytes = chosen.reduce((sum, u) => sum + (u.size || 0), 0)

  const toggle = (u: TuUpdate) =>
    setSelected((ids) =>
      ids.includes(String(u.id)) ? ids.filter((id) => id !== String(u.id)) : [...ids, String(u.id)],
    )

  const check = () =>
    void act(async () => {
      await api('/title-updates/titles/' + encodeURIComponent(titleId) + '/check', {})
      onJobStarted?.()
      return 'Update check started. XboxUnity checks run slowly, one title at a time.'
    })

  const download = () =>
    void act(async () => {
      await api('/title-updates/download', {
        updateIds: chosen.map((u) => u.id),
        confirm: true,
        allowUnknown: chosenUnknown.length > 0 && allowUnknown,
      })
      setConfirming(false)
      setSelected([])
      setAllowUnknown(false)
      onJobStarted?.()
      return 'Download started. Files are staged on this server only; nothing is installed or activated on a console.'
    })

  const verify = (u: TuUpdate) =>
    void act(async () => {
      const res = await api<{ verification: string; sha256: string; errorKind: string }>(
        '/title-updates/updates/' + encodeURIComponent(String(u.id)) + '/verify',
        {},
      )
      await load()
      return res.errorKind
        ? 'Verification finished with an error (' + res.errorKind + ').'
        : 'Verification: ' + (res.verification || 'done') + (res.sha256 ? ' · SHA-256 ' + res.sha256 : '')
    })

  const loadImports = () =>
    void act(async () => {
      setImports(await api<{ imports: TuImport[]; available: boolean }>('/title-updates/imports'))
      setShowImports(true)
      return ''
    })

  const importFile = (filename: string) =>
    void act(async () => {
      await api('/title-updates/import', { filename })
      await load()
      setImports(await api<{ imports: TuImport[]; available: boolean }>('/title-updates/imports').catch(() => imports))
      return 'Imported ' + filename + ' into staging. It has not been installed or activated.'
    })

  return (
    <div className="tu-browser">
      <div className="tu-actions">
        <button type="button" disabled={busy} onClick={check}>
          Check for updates
        </button>
        <button
          type="button"
          aria-pressed={compatibleOnly}
          onClick={() => setCompatibleOnly(!compatibleOnly)}
        >
          View compatible updates
        </button>
        <button type="button" disabled={busy} onClick={loadImports}>
          Import local update
        </button>
        <a href="#title-updates">Open Title Update Manager</a>
      </div>
      <p className="tu-meta">
        {detail.checkedMs
          ? 'Last checked ' + whenMs(detail.checkedMs) + (detail.checkStatus ? ' · ' + detail.checkStatus : '')
          : 'Not checked yet.'}
        {detail.bases.length
          ? ' · Bases: ' +
            detail.bases
              .map(
                (b) =>
                  (b.edition || 'Edition') +
                  ' media ' +
                  (b.mediaId || 'unknown') +
                  (b.disc ? ' disc ' + b.disc + (b.discs ? '/' + b.discs : '') : '') +
                  ' base v' +
                  b.baseVersion,
              )
              .join('; ')
          : ''}
      </p>
      {detail.checkError && <p role="alert">Last check error: {detail.checkError}</p>}
      {!!detail.localUpdates.length && (
        <div className="tu-local">
          <h4>Local title updates ({detail.localUpdates.length})</h4>
          <ul>
            {detail.localUpdates.map((u) => (
              <li key={u.packageId}>
                <b>{u.name || 'Package #' + u.packageId}</b> · TU{u.tuNumber} · raw v{u.rawVersion}{' '}
                · base v{u.baseVersion} · media {u.mediaId || 'unknown'} ·{' '}
                <CompatibilityBadge value={u.compatibility} />
                {u.confirmed ? ' · confirmed' : ' · unconfirmed'}
                {u.legacyCache ? ' · legacy cache' : ''}
              </li>
            ))}
          </ul>
        </div>
      )}
      {showImports && (
        <div className="tu-imports">
          <h4>Local import</h4>
          {!imports?.available ? (
            <p role="status">
              The downloads area is unavailable, so local imports cannot be listed. Configure the
              downloads mount, then check again.
            </p>
          ) : !imports.imports.length ? (
            <p role="status">
              No files waiting in the imports folder. Copy an update package into{' '}
              <code>downloads/imports</code> on the server, then refresh this list.
            </p>
          ) : (
            <ul>
              {imports.imports.map((f) => (
                <li key={f.filename}>
                  <span>
                    {f.filename} · {bytes(f.size)}
                  </span>
                  <button type="button" disabled={busy} onClick={() => importFile(f.filename)}>
                    Import {f.filename}
                  </button>
                </li>
              ))}
            </ul>
          )}
        </div>
      )}
      {!updates.length ? (
        <p role="status">
          {compatibleOnly
            ? 'No compatible updates known for this title.'
            : 'No remote updates known yet. Run a check to look for updates.'}
        </p>
      ) : (
        <div className="tu-scroll">
          <table className="tu-table">
            <thead>
              <tr>
                <th>Select</th>
                <th>Update</th>
                <th>Compatibility</th>
                <th>Source</th>
                <th>Size</th>
                <th>Status</th>
                <th>Actions</th>
              </tr>
            </thead>
            <tbody>
              {updates.map((u) => {
                const compat = compatOf(u)
                const ineligible = compat === 'incompatible' || downloaded(u)
                return (
                  <tr key={String(u.id)}>
                    <td>
                      <input
                        type="checkbox"
                        aria-label={'Select TU' + u.tuNumber + ' update ' + (u.name || u.filename)}
                        checked={selected.includes(String(u.id))}
                        disabled={ineligible || busy}
                        onChange={() => toggle(u)}
                      />
                    </td>
                    <td>
                      <b>
                        TU{u.tuNumber} · {u.name || u.filename || 'Update ' + u.id}
                      </b>
                      <small>
                        raw v{u.rawVersion} · base v{u.baseVersion} · media {u.mediaId || 'unknown'}
                        {u.contentId ? ' · content ' + u.contentId : ''}
                      </small>
                    </td>
                    <td>
                      <CompatibilityBadge value={compat} />
                      {u.compatibilityReason && <small>{u.compatibilityReason}</small>}
                    </td>
                    <td>
                      {u.provider || 'unknown'}
                      {u.sourceHost && <small>{u.sourceHost}</small>}
                    </td>
                    <td>{u.size ? bytes(u.size) : 'Unknown'}</td>
                    <td>
                      {u.status || 'available'}
                      {u.verification && <small>verification: {u.verification}</small>}
                      {u.errorKind && <small>{u.errorKind}</small>}
                      {u.sha256 && <small>SHA-256 {u.sha256}</small>}
                    </td>
                    <td>
                      {downloaded(u) && (
                        <button type="button" disabled={busy} onClick={() => verify(u)}>
                          Verify downloaded update
                        </button>
                      )}
                    </td>
                  </tr>
                )
              })}
            </tbody>
          </table>
        </div>
      )}
      <div className="tu-actions">
        <button
          type="button"
          disabled={busy || !chosen.length}
          onClick={() => setConfirming(true)}
        >
          Download selected update{chosen.length === 1 ? '' : 's'}
          {chosen.length ? ' (' + chosen.length + ')' : ''}
        </button>
        {!!chosenUnknown.length && (
          <span className="tu-warn">
            <TriangleAlert size={15} /> {chosenUnknown.length} selected update
            {chosenUnknown.length === 1 ? ' has' : 's have'} unknown compatibility; an explicit
            override is required to download {chosenUnknown.length === 1 ? 'it' : 'them'}.
          </span>
        )}
      </div>
      {confirming && (
        <div className="tu-confirm" role="alertdialog" aria-label="Confirm title update download">
          <h4>Confirm download to staging</h4>
          <p>
            Download {chosen.length} update{chosen.length === 1 ? '' : 's'} ({bytes(chosenBytes)})
            into the downloads area on this server?
          </p>
          <ul>
            {chosen.map((u) => (
              <li key={String(u.id)}>
                TU{u.tuNumber} · {u.name || u.filename} · <CompatibilityBadge value={compatOf(u)} />{' '}
                · {u.provider}
                {u.sourceHost ? ' (' + u.sourceHost + ')' : ''}
              </li>
            ))}
          </ul>
          {!!chosenUnknown.length && (
            <>
              <p className="tu-warn" role="alert">
                <TriangleAlert size={15} /> Warning: {chosenUnknown.length} of these updates{' '}
                {chosenUnknown.length === 1 ? 'has' : 'have'} unknown compatibility with your
                edition. Unknown updates may not match your game version. Only continue if you
                accept that risk.
              </p>
              <label className="tu-check">
                <input
                  type="checkbox"
                  checked={allowUnknown}
                  onChange={(e) => setAllowUnknown(e.target.checked)}
                />
                I understand the risk and want to download updates with unknown compatibility
              </label>
            </>
          )}
          <Disclaimer />
          <div className="tu-actions">
            <button
              type="button"
              className="primary"
              disabled={busy || (!!chosenUnknown.length && !allowUnknown)}
              onClick={download}
            >
              Confirm download
            </button>
            <button type="button" disabled={busy} onClick={() => setConfirming(false)}>
              Cancel
            </button>
          </div>
        </div>
      )}
      <Disclaimer />
      {note && <p role="status">{note}</p>}
    </div>
  )
}

// ---------------------------------------------------------------------------
// Job panel: progress, controls and history. Polls every 2s while a job is
// active, mirroring the artwork job panel.
// ---------------------------------------------------------------------------
export function TitleUpdateJobs({
  refreshKey = 0,
  onTerminal,
}: {
  refreshKey?: number
  onTerminal?: () => void
}) {
  const [jobs, setJobs] = useState<TuJob[]>([])
  const [items, setItems] = useState<TuJobItem[]>([])
  const [loaded, setLoaded] = useState(false)
  const [unavailable, setUnavailable] = useState(false)
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)
  const seenTerminal = useRef('')
  const terminal = useRef(onTerminal)
  terminal.current = onTerminal

  const load = useCallback(async () => {
    try {
      const res = await api<{ jobs: TuJob[] }>('/title-updates/jobs')
      const list = res.jobs || []
      setJobs(list)
      setUnavailable(false)
      // Jobs are newest first; the newest job is the one controls act on
      // (a paused newest job must not fall back to an older running one).
      const current = list[0]
      if (current) {
        const sig = String(current.id) + '/' + current.status
        if (terminalStates.includes(current.status) && seenTerminal.current !== sig) {
          if (seenTerminal.current) terminal.current?.()
          seenTerminal.current = sig
        }
        const detail = await api<{ items: TuJobItem[] }>(
          '/title-updates/jobs/' + encodeURIComponent(String(current.id)) + '/items',
        ).catch(() => ({ items: [] }))
        setItems(detail.items || [])
      } else setItems([])
    } catch {
      setUnavailable(true)
    } finally {
      setLoaded(true)
    }
  }, [])

  useEffect(() => {
    void load()
  }, [load, refreshKey])

  const current = jobs[0]
  const active = isActive(current)
  useEffect(() => {
    if (!active) return
    const timer = setInterval(() => void load(), 2000)
    return () => clearInterval(timer)
  }, [active, load])

  const control = (action: 'pause' | 'resume' | 'cancel' | 'retry-failed', done: string) => () => {
    if (!current) return
    setBusy(true)
    setNote('')
    api('/title-updates/jobs/' + encodeURIComponent(String(current.id)) + '/' + action, {})
      .then(async () => {
        setNote(done)
        await load()
      })
      .catch((e) => setNote(errorText(e)))
      .finally(() => setBusy(false))
  }

  const done = current ? current.success + current.failed + current.skipped : 0
  const percent = current?.bytesTotal
    ? Math.min(100, Math.round((current.bytesDone / current.bytesTotal) * 100))
    : current?.total
      ? Math.min(100, Math.round((done / current.total) * 100))
      : 0

  return (
    <section className="panel tu-panel" aria-label="Title update jobs">
      <h2>Jobs</h2>
      {unavailable ? (
        <p role="status">
          Title update jobs are unavailable on this server yet.{' '}
          <button type="button" onClick={() => void load()}>
            Check again
          </button>
        </p>
      ) : !loaded ? (
        <p role="status">Loading title update jobs…</p>
      ) : !current ? (
        <p role="status">No title update job has run yet.</p>
      ) : (
        <>
          <p>
            <b>
              Job {String(current.id)} · {current.kind} · {current.status}
            </b>
          </p>
          <div
            className="tu-progress"
            role="progressbar"
            aria-label="Title update job progress"
            aria-valuemin={0}
            aria-valuemax={100}
            aria-valuenow={percent}
          >
            <span style={{ width: percent + '%' }} />
          </div>
          <p aria-live="polite">
            {fmt(done)} of {fmt(current.total)} processed · {fmt(current.success)} succeeded ·{' '}
            {fmt(current.failed)} failed · {fmt(current.skipped)} skipped · {fmt(current.pending)}{' '}
            pending · {fmt(current.running)} running
            {current.bytesTotal
              ? ' · ' + bytes(current.bytesDone) + ' of ' + bytes(current.bytesTotal)
              : ''}
            {current.speedBps ? ' · ' + bytes(current.speedBps) + '/s' : ''}
          </p>
          {current.error && <p role="status">Job error: {current.error}</p>}
          <div className="tu-actions">
            {active && (
              <button type="button" disabled={busy} onClick={control('pause', 'Pause requested.')}>
                Pause job
              </button>
            )}
            {(current.status === 'paused' || current.status === 'interrupted') && (
              <button type="button" disabled={busy} onClick={control('resume', 'Job resumed.')}>
                Resume job
              </button>
            )}
            {(active || current.status === 'paused' || current.status === 'interrupted') && (
              <button type="button" disabled={busy} onClick={control('cancel', 'Cancel requested.')}>
                Cancel job
              </button>
            )}
            {terminalStates.includes(current.status) && current.failed > 0 && (
              <button
                type="button"
                disabled={busy}
                onClick={control('retry-failed', 'Retrying failed items.')}
              >
                Retry failed
              </button>
            )}
          </div>
          {!!items.length && (
            <ul className="tu-items">
              {items.slice(0, 20).map((item) => (
                <li key={item.itemKey}>
                  {item.titleId} · {item.status}
                  {item.bytesTotal
                    ? ' · ' + bytes(item.bytesDone) + ' of ' + bytes(item.bytesTotal)
                    : ''}
                  {item.speedBps ? ' · ' + bytes(item.speedBps) + '/s' : ''}
                  {item.attempts > 1 ? ' · ' + item.attempts + ' attempts' : ''}
                  {item.errorKind ? ' · ' + item.errorKind : ''}
                </li>
              ))}
            </ul>
          )}
          {jobs.length > 1 && (
            <>
              <h3>Job history</h3>
              <ul className="tu-history">
                {jobs.slice(0, 10).map((j) => (
                  <li key={String(j.id)}>
                    Job {String(j.id)} · {j.kind} · {j.status} · {fmt(j.success)} succeeded ·{' '}
                    {fmt(j.failed)} failed · started {whenMs(j.startedMs || j.createdMs)}
                    {j.finishedMs ? ' · finished ' + whenMs(j.finishedMs) : ''}
                  </li>
                ))}
              </ul>
            </>
          )}
        </>
      )}
      {note && <p role="status">{note}</p>}
    </section>
  )
}

// ---------------------------------------------------------------------------
// Settings + local import sections for the manager page.
// ---------------------------------------------------------------------------
function TitleUpdateSettings({ onImported }: { onImported: () => void }) {
  const [settings, setSettings] = useState<TuSettings>()
  const [unavailable, setUnavailable] = useState(false)
  const [xboxUnity, setXboxUnity] = useState(false)
  const [archive, setArchive] = useState(false)
  const [archiveItems, setArchiveItems] = useState('')
  const [imports, setImports] = useState<{ imports: TuImport[]; available: boolean }>()
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)

  const load = useCallback(async () => {
    try {
      const next = await api<TuSettings>('/title-updates/settings')
      setSettings(next)
      setXboxUnity(!!next.xboxUnityTitleUpdatesEnabled)
      setArchive(!!next.internetArchiveEnabled)
      setArchiveItems((next.archiveItems || []).join('\n'))
      setUnavailable(false)
    } catch {
      setUnavailable(true)
    }
    setImports(await api<{ imports: TuImport[]; available: boolean }>('/title-updates/imports').catch(() => undefined))
  }, [])

  useEffect(() => {
    void load()
  }, [load])

  const act = async (fn: () => Promise<string>) => {
    setBusy(true)
    setNote('')
    try {
      setNote(await fn())
    } catch (e) {
      setNote(errorText(e))
    } finally {
      setBusy(false)
    }
  }

  if (unavailable)
    return (
      <section className="panel tu-panel" aria-label="Title update settings">
        <h2>Title update settings</h2>
        <p role="status">
          Title update settings are unavailable on this server yet.{' '}
          <button type="button" onClick={() => void load()}>
            Check again
          </button>
        </p>
      </section>
    )

  return (
    <>
      <section className="panel tu-panel" aria-label="Title update settings">
        <h2>Title update settings</h2>
        <p>
          Providers are opt-in and off by default. Nothing is contacted until you run a check or a
          download yourself.
        </p>
        {!settings ? (
          <p role="status">Loading settings…</p>
        ) : (
          <form
            className="tu-settings"
            onSubmit={(e) => {
              e.preventDefault()
              void act(async () => {
                const next = await api<TuSettings>('/title-updates/settings', {
                  xboxUnityTitleUpdatesEnabled: xboxUnity,
                  internetArchiveEnabled: archive,
                  archiveItems: archiveItems
                    .split('\n')
                    .map((s) => s.trim())
                    .filter(Boolean),
                })
                setSettings(next)
                return 'Title update settings saved.'
              })
            }}
          >
            <label className="tu-check">
              <input
                type="checkbox"
                checked={xboxUnity}
                disabled={!settings.xboxUnityProviderEnabled}
                onChange={(e) => setXboxUnity(e.target.checked)}
              />
              Check XboxUnity for title updates (opt-in)
            </label>
            <p>
              {settings.xboxUnityProviderEnabled
                ? 'The XboxUnity provider is enabled in Settings. Title update checks contact it slowly, one title at a time.'
                : 'The XboxUnity provider is disabled in Settings, so title update checks cannot use it. Enable the XboxUnity provider first.'}
            </p>
            <label className="tu-check">
              <input
                type="checkbox"
                checked={archive}
                onChange={(e) => setArchive(e.target.checked)}
              />
              Allow downloads from allowlisted Internet Archive items (opt-in)
            </label>
            <label>
              Internet Archive item identifiers (one per line)
              <textarea
                aria-label="Internet Archive item identifiers"
                rows={4}
                value={archiveItems}
                onChange={(e) => setArchiveItems(e.target.value)}
                placeholder={'xbox-360-title-updates-example'}
              />
            </label>
            <p>
              Only the exact Internet Archive items listed here are ever contacted. Downloads are
              staged on this server and never installed or activated on a console.
            </p>
            <p role="status">
              Downloads area:{' '}
              {settings.downloadsAvailable
                ? 'available · ' + bytes(settings.downloadsFreeBytes) + ' free'
                : 'unavailable. Configure the downloads mount to stage downloads and local imports.'}
            </p>
            <button type="submit" disabled={busy}>
              Save title update settings
            </button>
          </form>
        )}
        {note && <p role="status">{note}</p>}
      </section>
      <section className="panel tu-panel" aria-label="Local title update import">
        <h2>Local import</h2>
        <p>
          Copy update packages you obtained yourself into <code>downloads/imports</code> on the
          server, then import them into staging here. Importing never installs or activates an
          update on a console.
        </p>
        {!imports ? (
          <p role="status">Loading local imports…</p>
        ) : !imports.available ? (
          <p role="status">
            The downloads area is unavailable, so local imports cannot be listed.
          </p>
        ) : !imports.imports.length ? (
          <p role="status">No files waiting in the imports folder.</p>
        ) : (
          <ul className="tu-import-list">
            {imports.imports.map((f) => (
              <li key={f.filename}>
                <span>
                  {f.filename} · {bytes(f.size)}
                </span>
                <button
                  type="button"
                  disabled={busy}
                  onClick={() =>
                    void act(async () => {
                      await api('/title-updates/import', { filename: f.filename })
                      await load()
                      onImported()
                      return (
                        'Imported ' + f.filename + ' into staging. It has not been installed or activated.'
                      )
                    })
                  }
                >
                  Import {f.filename}
                </button>
              </li>
            ))}
          </ul>
        )}
      </section>
    </>
  )
}

// ---------------------------------------------------------------------------
// Manager page.
// ---------------------------------------------------------------------------
const filters: [string, string][] = [
  ['all', 'All games'],
  ['compatible', 'Compatible updates available'],
  ['unknown', 'Unknown compatibility'],
  ['local', 'Has local updates'],
  ['unchecked', 'Unchecked'],
]

export function TitleUpdatesPage() {
  const [summary, setSummary] = useState<TuSummary>()
  const [summaryError, setSummaryError] = useState(false)
  const [games, setGames] = useState<TuGame[]>([])
  const [gamesLoaded, setGamesLoaded] = useState(false)
  const [search, setSearch] = useState('')
  const [filter, setFilter] = useState('all')
  const [selected, setSelected] = useState<string[]>([])
  const [expanded, setExpanded] = useState('')
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)
  const [jobKey, setJobKey] = useState(0)
  const [dataKey, setDataKey] = useState(0)

  const loadSummary = useCallback(async () => {
    try {
      setSummary(await api<TuSummary>('/title-updates/summary'))
      setSummaryError(false)
    } catch {
      setSummaryError(true)
    }
  }, [])

  useEffect(() => {
    void loadSummary()
  }, [loadSummary, dataKey])

  useEffect(() => {
    let live = true
    const timer = setTimeout(() => {
      const params = new URLSearchParams({ filter })
      if (search) params.set('search', search)
      api<{ games: TuGame[] }>('/title-updates/games?' + params)
        .then((res) => {
          if (live) {
            setGames(res.games || [])
            setGamesLoaded(true)
          }
        })
        .catch(() => {
          if (live) setGamesLoaded(true)
        })
    }, 250)
    return () => {
      live = false
      clearTimeout(timer)
    }
  }, [search, filter, dataKey])

  const refreshAll = useCallback(() => setDataKey((n) => n + 1), [])
  const jobStarted = useCallback(() => setJobKey((n) => n + 1), [])

  const check = (body: { all?: boolean; titleIds?: string[] }, done: string) => {
    setBusy(true)
    setNote('')
    api('/title-updates/check', body)
      .then(() => {
        setNote(done)
        jobStarted()
      })
      .catch((e) => setNote(errorText(e)))
      .finally(() => setBusy(false))
  }

  const stats: [string, number][] = summary
    ? [
        ['Games checked', summary.gamesChecked],
        ['Games with local updates', summary.gamesWithLocalUpdates],
        ['Compatible updates available', summary.gamesWithCompatibleUpdates],
        ['Unknown compatibility', summary.gamesWithUnknownCompatibility],
        ['Pending downloads', summary.pendingDownloads],
        ['Failed downloads', summary.failedDownloads],
      ]
    : []

  return (
    <div className="tu">
      <p className="tu-intro">
        Check your games for title updates, review compatibility against your editions, and stage
        downloads on this server. This tool never installs or activates a title update on a
        console.
      </p>
      {summaryError ? (
        <div className="notice" role="alert">
          Title update summary is unavailable on this server yet.
          <button type="button" onClick={() => void loadSummary()}>
            Retry
          </button>
        </div>
      ) : !summary ? (
        <p role="status">Loading title update summary…</p>
      ) : (
        <>
          {!summary.downloadsAvailable && (
            <div className="notice tu-banner" role="alert">
              <TriangleAlert />
              Downloads area unavailable. Checks can still run, but downloads and local imports
              need the downloads mount configured with free space before anything can be staged.
            </div>
          )}
          <div className="tu-stats">
            {stats.map(([label, value]) => (
              <div key={label} className="panel tu-stat">
                <span>{label}</span>
                <b>{fmt(value)}</b>
              </div>
            ))}
            <div className="panel tu-stat">
              <span>Downloads free space</span>
              <b>{summary.downloadsAvailable ? bytes(summary.downloadsFreeBytes) : 'Unavailable'}</b>
            </div>
          </div>
        </>
      )}

      <section className="panel tu-panel" aria-label="Games">
        <h2>Games</h2>
        <div className="tu-bar">
          <input
            type="search"
            aria-label="Search games"
            placeholder="Search by name or Title ID"
            maxLength={128}
            value={search}
            onChange={(e) => setSearch(e.target.value)}
          />
          <select
            aria-label="Title update filter"
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
          >
            {filters.map(([value, label]) => (
              <option key={value} value={value}>
                {label}
              </option>
            ))}
          </select>
          <button
            type="button"
            disabled={busy}
            onClick={() =>
              check(
                { all: true },
                'Checking all games. XboxUnity checks are slow and run sequentially, one title at a time.',
              )
            }
          >
            Check all games
          </button>
          <button
            type="button"
            disabled={busy || !selected.length}
            onClick={() =>
              check(
                { titleIds: selected },
                'Checking ' +
                  selected.length +
                  ' selected game' +
                  (selected.length === 1 ? '' : 's') +
                  '. XboxUnity checks are slow and run sequentially.',
              )
            }
          >
            Check selected{selected.length ? ' (' + selected.length + ')' : ''}
          </button>
          {!!selected.length && (
            <button type="button" onClick={() => setSelected([])}>
              Clear selection
            </button>
          )}
        </div>
        <p className="tu-meta">
          XboxUnity checks are slow and sequential by design; checking every game can take a long
          time. Providers only run when you start a check.
        </p>
        {note && <p role="status">{note}</p>}
        {!gamesLoaded ? (
          <p role="status">Loading games…</p>
        ) : !games.length ? (
          <p role="status">No games match this filter.</p>
        ) : (
          <div className="tu-scroll">
            <table className="tu-table">
              <thead>
                <tr>
                  <th>Select</th>
                  <th>Game</th>
                  <th>Media IDs</th>
                  <th>Edition / disc</th>
                  <th>Local</th>
                  <th>Remote</th>
                  <th>Compatible</th>
                  <th>Unknown</th>
                  <th>Downloaded</th>
                  <th>Checked</th>
                  <th>Updates</th>
                </tr>
              </thead>
              <tbody>
                {games.map((g) => (
                  <Fragment key={g.titleId}>
                    <tr>
                      <td>
                        <input
                          type="checkbox"
                          aria-label={'Select ' + g.name + ' for checking'}
                          checked={selected.includes(g.titleId)}
                          onChange={() =>
                            setSelected((ids) =>
                              ids.includes(g.titleId)
                                ? ids.filter((id) => id !== g.titleId)
                                : [...ids, g.titleId],
                            )
                          }
                        />
                      </td>
                      <td>
                        <b>{g.name}</b>
                        <small>{g.titleId}</small>
                      </td>
                      <td>{g.mediaIds?.length ? g.mediaIds.join(', ') : 'Unknown'}</td>
                      <td>
                        {g.editions?.length
                          ? g.editions
                              .map(
                                (e) =>
                                  (e.name || 'Edition') +
                                  (e.disc ? ' · disc ' + e.disc + (e.discs ? '/' + e.discs : '') : ''),
                              )
                              .join('; ')
                          : 'Unknown'}
                      </td>
                      <td>{fmt(g.localUpdateCount)}</td>
                      <td>{fmt(g.remoteUpdateCount)}</td>
                      <td>{fmt(g.compatibleCount)}</td>
                      <td>{fmt(g.unknownCount)}</td>
                      <td>{fmt(g.downloadedCount)}</td>
                      <td>
                        {whenMs(g.checkedMs)}
                        {g.checkStatus && <small>{g.checkStatus}</small>}
                      </td>
                      <td>
                        <button
                          type="button"
                          aria-expanded={expanded === g.titleId}
                          onClick={() => setExpanded(expanded === g.titleId ? '' : g.titleId)}
                        >
                          {expanded === g.titleId ? 'Hide updates' : 'View updates'}
                        </button>
                      </td>
                    </tr>
                    {expanded === g.titleId && (
                      <tr key={g.titleId + '-detail'} className="tu-expanded">
                        <td colSpan={11}>
                          <TitleUpdateBrowser
                            titleId={g.titleId}
                            onJobStarted={jobStarted}
                            reloadKey={dataKey}
                          />
                        </td>
                      </tr>
                    )}
                  </Fragment>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>

      <TitleUpdateJobs refreshKey={jobKey} onTerminal={refreshAll} />
      <TitleUpdateSettings onImported={refreshAll} />
    </div>
  )
}

// ---------------------------------------------------------------------------
// Dashboard summary: degrades silently when the endpoint is unavailable.
// ---------------------------------------------------------------------------
export function TitleUpdateSummaryPanel() {
  const [summary, setSummary] = useState<TuSummary>()
  useEffect(() => {
    let live = true
    api<TuSummary>('/title-updates/summary')
      .then((next) => {
        if (live) setSummary(next)
      })
      .catch(() => {})
    return () => {
      live = false
    }
  }, [])
  if (!summary) return null
  const stats: [string, number][] = [
    ['Games checked', summary.gamesChecked],
    ['Games with local updates', summary.gamesWithLocalUpdates],
    ['Compatible updates available', summary.gamesWithCompatibleUpdates],
    ['Unknown compatibility', summary.gamesWithUnknownCompatibility],
    ['Pending downloads', summary.pendingDownloads],
    ['Failed downloads', summary.failedDownloads],
  ]
  return (
    <section className="panel tu-panel tu-dashboard" aria-label="Title updates">
      <header>
        <h2>Title updates</h2>
        <a href="#title-updates">Open Title Update Manager</a>
      </header>
      {!summary.downloadsAvailable && (
        <p role="status">
          Downloads area unavailable; downloads and local imports cannot be staged until it is
          configured.
        </p>
      )}
      <div className="tu-stats">
        {stats.map(([label, value]) => (
          <div key={label} className="tu-stat">
            <span>{label}</span>
            <b>{fmt(value)}</b>
          </div>
        ))}
      </div>
      <Disclaimer />
    </section>
  )
}

// Game detail dialog section (Library.tsx).
export function TitleUpdateDetailSection({ titleId }: { titleId: string }) {
  return (
    <section className="tu-detail" aria-label="Title updates">
      <h3>Title Updates</h3>
      <TitleUpdateBrowser titleId={titleId} />
    </section>
  )
}
