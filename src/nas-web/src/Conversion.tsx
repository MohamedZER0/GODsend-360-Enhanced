import { useCallback, useEffect, useRef, useState } from 'react'
import { TriangleAlert } from 'lucide-react'
import { api, bytes } from './api'
import './conversion.css'

// Phase 5C Conversion Workshop.
//
// Backend contract (all under /api/v1):
//   GET  /conversion/summary (routes carry providers[]; compressatorium
//        carries state/capabilityDetails/mappingStatuses; settings carry
//        humanReadableNames + isoArchiveEnabled/isoArchiveItems)
//   GET  /conversion/sources?search=&format=
//        (&filter=god-without-original for the GOD-without-original view)
//   POST /conversion/plan {packageIds, outputIds, route, provider} -> plan
//   POST /conversion/jobs {packageIds, outputIds, route, provider, verify}
//   GET  /conversion/jobs -> {jobs}; GET /conversion/jobs/{id}
//   GET  /conversion/jobs/{id}/items -> {items} (stage/percent/provider)
//   POST /conversion/jobs/{id}/pause|resume|cancel|retry-failed {} -> job
//   GET  /conversion/outputs?search=&format=&state= -> {outputs}
//   POST /conversion/outputs/{id}/verify {} -> output
//   POST /conversion/outputs/{id}/delete {confirm:true} (generated only;
//        the backend refuses originals)
//   GET  /conversion/iso-candidates; POST .../discover {}
//   POST /conversion/iso-candidates/plan {candidateIds} -> preview
//   POST /conversion/iso-candidates/confirm {candidateIds, confirm:true}
//   GET  /conversion/titles/{titleId} -> {sources, previousResults}
//   GET  /conversion/imports -> {imports}
//   POST /conversion/import {name} -> output
//   POST /conversion/settings {..., compressatoriumToken (write-only,
//        empty = unchanged), compressatoriumPathMappings}
//   POST /conversion/compressatorium/test {} -> {ok, version, capabilities,
//        capabilityDetails, mappingStatuses, state, error}
//
// Conversions read the library and write only to the workspace/output
// areas. Nothing here writes to a console, and existing outputs are never
// overwritten: a plan conflict blocks confirmation.

export type ConversionProviderOption = {
  provider: string // native | compressatorium
  available: boolean
  state: string // connected | configured | available | unsupported
  reasonKind: string
  reason: string
}
export type ConversionRoute = {
  id: string
  label: string
  sourceFormat: string
  targetFormat: string
  available: boolean
  reason: string
  reasonKind?: string
  providers?: ConversionProviderOption[]
}
export type ConversionSettings = {
  concurrency: number
  cpuLimit: number
  memoryLimitMB: number
  autoVerify: boolean
  humanReadableNames?: boolean
  isoArchiveEnabled?: boolean
  isoArchiveItems?: string[]
}
export type CapabilityDetail = {
  route: string
  tool: string
  mode: string
  available: boolean
  reasonKind: string
  reason: string
}
export type MappingStatus = {
  local: string
  remote: string
  ok: boolean
  reasonKind: string
  reason: string
}
export type Compressatorium = {
  configured: boolean
  enabled: boolean
  hasToken: boolean
  baseUrl: string
  version?: string
  state?: string // connected | configured | available | unsupported
  capabilities: string[]
  capabilityDetails?: CapabilityDetail[]
  lastTestOk: boolean
  lastTestError: string
  pathMappings?: { local: string; remote: string }[]
  mappingStatuses?: MappingStatus[]
}
export type ConversionSummary = {
  workspaceAvailable: boolean
  outputAvailable: boolean
  downloadsAvailable: boolean
  workspaceFreeBytes: number
  outputFreeBytes: number
  routes: ConversionRoute[]
  settings: ConversionSettings
  compressatorium: Compressatorium
  stats: {
    queued: number
    running: number
    completed: number
    failed: number
    outputs: number
    outputBytes: number
  }
}
export type ConversionSource = {
  packageId: number
  titleId: string
  mediaId: string
  name: string
  kind: string
  format: string
  disc: number
  discs: number
  edition: string
  size: number
  routes: string[]
}
export type ConversionPlanItem = {
  packageId: number
  outputId?: number
  provider?: string
  sourceFormat?: string
  gameName?: string
  name: string
  titleId: string
  mediaId: string
  disc: number
  discs: number
  route: string
  estimatedBytes: number
  outputName: string
  conflict: string
}
export type ConversionPlan = {
  items: ConversionPlanItem[]
  totalEstimatedBytes: number
  destination: string
  warnings: string[]
  provider?: string
}
export type ConversionJob = {
  id: number | string
  kind: string
  status: string
  route: string
  total: number
  queued: number
  running: number
  completed: number
  failed: number
  skipped: number
  bytesDone: number
  bytesTotal: number
  // percent is -1 when indeterminate, etaSeconds -1 when unknown.
  percent: number
  etaSeconds: number
  currentName: string
  createdMs: number
  startedMs: number
  finishedMs: number
  error: string
}
type ConversionJobItem = {
  id: number | string
  packageId: number
  sourceOutputId?: number
  provider?: string
  name: string
  titleId: string
  mediaId?: string
  disc: number
  discs?: number
  edition?: string
  route: string
  status: string
  stage?: string
  percent?: number
  bytesDone: number
  bytesTotal: number
  speedBps: number
  outputName: string
  outputSize: number
  sha256: string
  errorKind: string
  errorMessage: string
  notes?: string
  attempts: number
}
export type ConversionOutput = {
  id: number | string
  name: string
  gameName?: string
  titleId: string
  mediaId: string
  disc: number
  discs: number
  edition?: string
  region?: string
  format: string
  route: string
  size: number
  sha256: string
  createdMs: number
  sourceName: string
  sourcePackageId?: number
  parentOutputId?: number
  sourceFormat?: string
  state?: string // present | missing | modified
  verified?: boolean
  verifiedMs?: number
  routes?: string[]
}
export type IsoCandidate = {
  id: number
  titleId: string
  mediaId: string
  edition: string
  region: string
  disc: number
  discs: number
  provider: string
  name: string
  size: number
  sha256: string
  trustedHash: boolean
  matchStatus: string
  discoveredMs: number
}
type IsoPlan = {
  items: {
    candidateId: number
    name: string
    titleId: string
    mediaId: string
    disc: number
    size: number
    matchStatus: string
    outputName: string
    conflict: string
  }[]
  totalBytes: number
  warnings: string[]
}
type ConversionImport = {
  name: string
  size: number
  detectedFormat: string
  titleId: string
  mediaId: string
  disc: number
  matched: boolean
}

const activeStates = ['queued', 'running', 'pausing', 'cancelling']
const terminalStates = ['completed', 'complete', 'failed', 'cancelled', 'canceled', 'interrupted']
const isActive = (j?: ConversionJob) => !!j && activeStates.includes(j.status)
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
const discLabel = (disc: number, discs: number) =>
  disc ? 'Disc ' + disc + (discs ? ' of ' + discs : '') : 'Disc unknown'
const shaShort = (sha: string) => (sha ? sha.slice(0, 12) + '…' : 'No hash recorded')
export const providerLabel = (provider: string) =>
  provider === 'compressatorium'
    ? 'Compressatorium'
    : provider === 'native'
      ? 'Native (this server)'
      : provider || 'Native (this server)'
const stateLabels: Record<string, string> = {
  connected: 'Connected',
  configured: 'Configured',
  available: 'Available',
  unsupported: 'Unsupported',
  present: 'Present',
  missing: 'Missing',
  modified: 'Modified',
}
export const stateLabel = (state?: string) =>
  stateLabels[(state || '').toLowerCase()] ||
  (state ? state.charAt(0).toUpperCase() + state.slice(1).replace(/[_-]+/g, ' ') : 'Unknown')
export const conversionStages = [
  'preparing',
  'validating',
  'converting',
  'verifying',
  'publishing',
  'completed',
]
export const stageLabel = (stage?: string) =>
  stage ? stage.charAt(0).toUpperCase() + stage.slice(1).replace(/[_-]+/g, ' ') : ''
const matchLabels: Record<string, string> = {
  matched: 'Matches a library edition',
  title_match: 'Title matches, edition differs',
  unmatched: 'No library match',
  unknown_identity: 'Identity unknown',
  already_have_original: 'Original already in outputs',
  downloaded: 'Downloaded',
}
const matchLabel = (status: string) => matchLabels[status] || stateLabel(status)

// Format taxonomy shared by sources, outputs and imports. The backend may
// report either the taxonomy key or the plain container name.
const formatLabels: Record<string, string> = {
  'reconstructed-iso': 'Reconstructed ISO',
  reconstructed: 'Reconstructed ISO',
  'trimmed-xiso': 'Trimmed XISO',
  trimmed: 'Trimmed XISO',
  xiso: 'Trimmed XISO',
  'extracted-xex': 'Extracted XEX',
  extracted: 'Extracted XEX',
  xex: 'Extracted XEX',
  god: 'GOD package',
  'god-package': 'GOD package',
  zar: 'ZAR',
  'iso-reconstructed': 'Reconstructed ISO',
  'xiso-trimmed': 'Trimmed XISO',
  'xex-extracted': 'Extracted XEX',
  'iso-original': 'Original ISO',
  'original-iso': 'Original ISO',
  original: 'Original ISO',
  iso: 'Original ISO',
}
export const formatLabel = (format: string) => {
  const key = (format || '').trim().toLowerCase().replace(/[_\s]+/g, '-')
  if (!key) return 'Unknown format'
  return formatLabels[key] || format
}

const fmtEta = (seconds?: number) => {
  if (seconds === undefined || seconds === null || seconds < 0) return 'unknown'
  const total = Math.round(seconds)
  if (total < 60) return total + 's'
  const minutes = Math.floor(total / 60)
  if (minutes < 60) return minutes + 'm ' + (total % 60) + 's'
  return Math.floor(minutes / 60) + 'h ' + (minutes % 60) + 'm'
}

const friendlyErrors: Record<string, string> = {
  workspace_unavailable:
    'The conversion workspace is unavailable. Configure the workspace mount before converting.',
  output_unavailable:
    'The conversion output area is unavailable. Configure the output mount before converting.',
  downloads_unavailable:
    'The downloads area is unavailable, so original ISO imports cannot be listed or imported.',
  insufficient_space: 'There was not enough free space for this conversion.',
  route_unavailable: 'That conversion route is not available on this server.',
  invalid_route: 'That conversion route is not available on this server.',
  source_changed: 'The source package changed during conversion. Retry with a stable library.',
  source_unavailable: 'The source package is no longer available in the catalog.',
  output_conflict: 'An output with this name already exists and was not overwritten.',
  already_exists: 'An output with this name already exists and was not overwritten.',
  verification_failed: 'The converted output failed verification, so it was not kept.',
  hash_mismatch: 'The converted output did not match its expected hash, so it was not kept.',
  compressatorium_unavailable:
    'The external Compressatorium service is unavailable. Local routes are unaffected.',
  cancelled: 'Cancelled before it finished.',
  canceled: 'Cancelled before it finished.',
  interrupted: 'Interrupted before it finished. It can be retried.',
}
const friendlyError = (errorKind?: string, errorMessage?: string) => {
  const kind = (errorKind || '').trim()
  const known = friendlyErrors[kind.toLowerCase()]
  if (known) return errorMessage ? known + ' ' + errorMessage : known
  if (errorMessage) return errorMessage
  if (!kind) return ''
  return 'Failed (' + kind.replace(/[_-]+/g, ' ') + '). Retrying may work.'
}

function ReconstructedIsoDisclaimer() {
  return (
    <p className="cv-disclaimer">
      Reconstructed ISO: this image is rebuilt from the GOD package contents. It is not the
      original disc image and is not bit-identical to one; disc layout and padding may differ
      from the original. Importing an original ISO you already have is a separate action below.
    </p>
  )
}

// ---------------------------------------------------------------------------
// Plan dialog: shared by the workshop page (batch selection) and the game
// detail Convert section (single focused package). Fetches a dry-run plan,
// shows estimates/conflicts/warnings, and only then creates the job.
// ---------------------------------------------------------------------------
export function ConversionPlanDialog({
  packageIds,
  outputIds = [],
  provider = '',
  route,
  routeLabel,
  targetFormat,
  autoVerify,
  onClose,
  onStarted,
}: {
  packageIds: number[]
  outputIds?: number[]
  provider?: string
  route: string
  routeLabel?: string
  targetFormat?: string
  autoVerify: boolean
  onClose: () => void
  onStarted: () => void
}) {
  const [plan, setPlan] = useState<ConversionPlan>()
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)
  const [verify, setVerify] = useState(autoVerify)
  const idsKey = packageIds.join(',')
  const outputIdsKey = outputIds.join(',')
  // Only send provider/outputIds when they carry a choice, so a plain
  // native package conversion keeps its original request shape.
  const selection = (extra: Record<string, unknown> = {}) => ({
    packageIds,
    ...(outputIds.length ? { outputIds } : {}),
    route,
    ...(provider ? { provider } : {}),
    ...extra,
  })

  useEffect(() => {
    let live = true
    api<ConversionPlan>('/conversion/plan', {
      packageIds: idsKey ? idsKey.split(',').map(Number) : [],
      ...(outputIdsKey ? { outputIds: outputIdsKey.split(',').map(Number) } : {}),
      route,
      ...(provider ? { provider } : {}),
    })
      .then((next) => {
        if (live) setPlan(next)
      })
      .catch((e) => {
        if (live) setNote(errorText(e))
      })
    return () => {
      live = false
    }
  }, [idsKey, outputIdsKey, route, provider])

  const conflicts = (plan?.items || []).filter((item) => item.conflict)
  const blocked = !plan || !plan.items.length || conflicts.length > 0
  const reconstructed =
    route === 'god-to-iso' || formatLabel(targetFormat || '') === 'Reconstructed ISO'

  const confirm = () => {
    if (blocked) return
    setBusy(true)
    setNote('')
    api('/conversion/jobs', selection({ verify }))
      .then(() => {
        onStarted()
        onClose()
      })
      .catch((e) => setNote(errorText(e)))
      .finally(() => setBusy(false))
  }

  return (
    <div className="cv-confirm cv-plan" role="alertdialog" aria-label="Confirm conversion">
      <h4>Confirm conversion{routeLabel ? ' · ' + routeLabel : ''}</h4>
      {!plan && !note ? (
        <p role="status">Building conversion plan…</p>
      ) : plan ? (
        <>
          <p>
            Convert {fmt(plan.items.length)} source{plan.items.length === 1 ? '' : 's'} (
            {bytes(plan.totalEstimatedBytes)} estimated) into the output area on this server
            {provider || plan.provider
              ? ' using ' + providerLabel(provider || plan.provider || '')
              : ''}
            . Sources are read-only and existing outputs are never overwritten.
          </p>
          <p>
            Destination: <code>{plan.destination}</code>
          </p>
          {!!plan.items.length && (
            <div className="cv-plan-list">
              <ul>
                {plan.items.map((item) => (
                  <li key={(item.outputId ? 'output-' + item.outputId : 'package-' + item.packageId)}>
                    <b>{item.gameName || item.name}</b> ({item.titleId}
                    {item.mediaId ? ' · media ' + item.mediaId : ''} ·{' '}
                    {discLabel(item.disc, item.discs)}
                    {item.outputId ? ' · from previous output' : ''}
                    {item.sourceFormat ? ' · ' + formatLabel(item.sourceFormat) : ''})
                    <small>
                      {item.outputName} · {bytes(item.estimatedBytes)} estimated
                      {item.provider ? ' · via ' + providerLabel(item.provider) : ''}
                    </small>
                    {item.conflict && (
                      <small className="cv-item-error">Conflict: {item.conflict}</small>
                    )}
                  </li>
                ))}
              </ul>
            </div>
          )}
          {!!plan.warnings?.length && (
            <ul className="cv-warnings">
              {plan.warnings.map((warning) => (
                <li key={warning}>{warning}</li>
              ))}
            </ul>
          )}
          {conflicts.length > 0 && (
            <p role="alert">
              {fmt(conflicts.length)} output conflict{conflicts.length === 1 ? '' : 's'} must be
              resolved first; nothing will be overwritten.
            </p>
          )}
          {reconstructed && <ReconstructedIsoDisclaimer />}
          <label className="cv-check">
            <input
              type="checkbox"
              checked={verify}
              onChange={(e) => setVerify(e.target.checked)}
            />
            Verify each output after conversion (hash and structure check)
          </label>
        </>
      ) : null}
      {note && <p role="alert">{note}</p>}
      <div className="cv-actions">
        <button type="button" className="primary" disabled={busy || blocked} onClick={confirm}>
          Confirm conversion
        </button>
        <button type="button" disabled={busy} onClick={onClose}>
          Cancel
        </button>
      </div>
    </div>
  )
}

function StageSteps({ stage }: { stage?: string }) {
  if (!stage) return null
  const current = conversionStages.indexOf(stage.toLowerCase())
  if (current < 0) return null
  return (
    <ol className="cv-stages" aria-label={'Conversion stage: ' + stageLabel(stage)}>
      {conversionStages.map((step, i) => (
        <li
          key={step}
          className={i < current ? 'cv-stage-done' : i === current ? 'cv-stage-current' : ''}
          aria-current={i === current ? 'step' : undefined}
        >
          {stageLabel(step)}
        </li>
      ))}
    </ol>
  )
}

// ---------------------------------------------------------------------------
// Jobs panel: overall + per-item progress, controls and history. Job state
// comes only from the server, so a refresh mid-job picks up where it left
// off. Polls every 1500ms while any job is active.
// ---------------------------------------------------------------------------
export function ConversionJobs({
  refreshKey = 0,
  onTerminal,
  onActiveChange,
}: {
  refreshKey?: number
  onTerminal?: () => void
  onActiveChange?: (active: boolean) => void
}) {
  const [jobs, setJobs] = useState<ConversionJob[]>([])
  const [items, setItems] = useState<ConversionJobItem[]>([])
  const [loaded, setLoaded] = useState(false)
  const [unavailable, setUnavailable] = useState(false)
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)
  // null = follow the newest job; otherwise the history job being viewed.
  const [selectedJobId, setSelectedJobId] = useState<string | null>(null)
  const seenTerminal = useRef('')
  const firstLoad = useRef(true)
  const terminal = useRef(onTerminal)
  terminal.current = onTerminal
  const selectedRef = useRef<string | null>(null)
  selectedRef.current = selectedJobId

  const load = useCallback(async () => {
    try {
      const res = await api<{ jobs: ConversionJob[] }>('/conversion/jobs')
      const list = res.jobs || []
      setJobs(list)
      setUnavailable(false)
      const newest = list[0]
      if (newest) {
        const sig = String(newest.id) + '/' + newest.status
        if (terminalStates.includes(newest.status) && seenTerminal.current !== sig) {
          // Fire on a terminal transition observed after the first load, so
          // outputs/stats refresh even for the first job ever run; the
          // initial load already fetched them.
          if (!firstLoad.current) terminal.current?.()
          seenTerminal.current = sig
        }
      }
      const viewed = list.find((j) => String(j.id) === selectedRef.current) || newest
      if (viewed) {
        const detail = await api<{ items: ConversionJobItem[] }>(
          '/conversion/jobs/' + encodeURIComponent(String(viewed.id)) + '/items',
        ).catch(() => ({ items: [] }))
        setItems(detail.items || [])
      } else setItems([])
    } catch {
      setUnavailable(true)
    } finally {
      firstLoad.current = false
      setLoaded(true)
    }
  }, [])

  // A newly started job takes over the view.
  useEffect(() => {
    setSelectedJobId(null)
    selectedRef.current = null
    void load()
  }, [load, refreshKey])

  const current = jobs.find((j) => String(j.id) === selectedJobId) || jobs[0]
  const newest = jobs[0]
  const viewingHistory = !!current && !!newest && String(current.id) !== String(newest.id)
  const anyActive = jobs.some((j) => isActive(j))
  const active = isActive(current)

  useEffect(() => {
    onActiveChange?.(anyActive)
  }, [anyActive, onActiveChange])

  useEffect(() => {
    if (!anyActive) return
    const timer = setInterval(() => void load(), 1500)
    return () => clearInterval(timer)
  }, [anyActive, load])

  const viewJob = (id: string | null) => {
    setSelectedJobId(id)
    selectedRef.current = id
    void load()
  }

  const control = (action: 'pause' | 'resume' | 'cancel' | 'retry-failed', done: string) => () => {
    if (!current) return
    setBusy(true)
    setNote('')
    api('/conversion/jobs/' + encodeURIComponent(String(current.id)) + '/' + action, {})
      .then(async () => {
        setNote(done)
        // Retrying may create a new job; follow the newest one again.
        if (action === 'retry-failed') {
          setSelectedJobId(null)
          selectedRef.current = null
        }
        await load()
      })
      .catch((e) => setNote(errorText(e)))
      .finally(() => setBusy(false))
  }

  const done = current ? current.completed + current.failed + current.skipped : 0
  const computedPercent = current?.bytesTotal
    ? Math.min(100, Math.round((current.bytesDone / current.bytesTotal) * 100))
    : current?.total
      ? Math.min(100, Math.round((done / current.total) * 100))
      : 0
  const reportedPercent =
    current && current.percent !== undefined && current.percent !== null
      ? current.percent
      : computedPercent
  const indeterminate = !!current && reportedPercent < 0
  const percent = indeterminate ? 0 : Math.max(0, Math.min(100, Math.round(reportedPercent)))
  // The job object carries no speed; sum the running items.
  const speedBps = items
    .filter((item) => ['running', 'active', 'converting'].includes((item.status || '').toLowerCase()))
    .reduce((sum, item) => sum + (item.speedBps || 0), 0)
  const runningItem = items.find((item) =>
    ['running', 'active', 'converting'].includes((item.status || '').toLowerCase()),
  )
  const currentName = current?.currentName || runningItem?.name || ''

  return (
    <section className="panel cv-panel" aria-label="Conversion jobs">
      <h2>Conversion jobs</h2>
      {unavailable ? (
        <p role="status">
          Conversion jobs are unavailable on this server yet.{' '}
          <button type="button" onClick={() => void load()}>
            Check again
          </button>
        </p>
      ) : !loaded ? (
        <p role="status">Loading conversion jobs…</p>
      ) : !current ? (
        <p role="status">No conversion job has run yet.</p>
      ) : (
        <>
          <p>
            <b>
              Job {String(current.id)} · {current.kind} · {current.route} · {current.status}
            </b>
            {viewingHistory && (
              <>
                {' '}
                <span className="cv-meta">(viewing history)</span>{' '}
                <button type="button" onClick={() => viewJob(null)}>
                  Back to latest job
                </button>
              </>
            )}
          </p>
          <div
            className={'cv-progress' + (indeterminate ? ' cv-progress-indeterminate' : '')}
            role="progressbar"
            aria-label="Conversion job progress"
            aria-valuemin={0}
            aria-valuemax={100}
            {...(indeterminate ? {} : { 'aria-valuenow': percent })}
          >
            <span style={indeterminate ? undefined : { width: percent + '%' }} />
          </div>
          <p aria-live="polite">
            {indeterminate ? 'Calculating…' : percent + '% complete'} · {fmt(done)} of{' '}
            {fmt(current.total)} processed · {fmt(current.queued)} queued ·{' '}
            {fmt(current.running)} running · {fmt(current.completed)} completed ·{' '}
            {fmt(current.failed)} failed · {fmt(current.skipped)} skipped
          </p>
          <p aria-live="polite">
            {current.bytesTotal
              ? bytes(current.bytesDone) + ' of ' + bytes(current.bytesTotal) + ' processed'
              : bytes(current.bytesDone) + ' processed (total size unknown)'}
            {' · ' + bytes(speedBps) + '/s'}
            {active ? ' · ETA ' + fmtEta(current.etaSeconds) : ''}
          </p>
          {currentName && (
            <p aria-live="polite">
              Now converting: <b>{currentName}</b>
              {runningItem?.stage ? ' · Stage: ' + stageLabel(runningItem.stage) : ''}
              {runningItem?.provider ? ' · via ' + providerLabel(runningItem.provider) : ''}
            </p>
          )}
          <StageSteps
            stage={
              runningItem?.stage ||
              (current.status === 'completed' ? 'completed' : items.find((i) => i.stage)?.stage)
            }
          />
          {current.error && <p role="status">Job error: {friendlyError('', current.error)}</p>}
          <div className="cv-actions">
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
            <ul className="cv-items" aria-label="Job items">
              {items.map((item) => {
                const itemDone = ['success', 'completed', 'complete', 'verified'].includes(
                  (item.status || '').toLowerCase(),
                )
                const rawPercent =
                  typeof item.percent === 'number'
                    ? item.percent
                    : item.bytesTotal
                      ? Math.round((item.bytesDone / item.bytesTotal) * 100)
                      : itemDone
                        ? 100
                        : -1
                // Stage-weighted backend percent already avoids a stuck
                // 100%; clamp defensively so only completed items show it.
                const itemPercent =
                  rawPercent < 0 ? -1 : Math.min(itemDone ? 100 : 99, Math.max(0, rawPercent))
                const failure = friendlyError(item.errorKind, item.errorMessage)
                return (
                  <li key={String(item.id)}>
                    <div className="cv-item-head">
                      <b>{item.name}</b>
                      <span>
                        {item.status}
                        {item.stage ? ' · ' + stageLabel(item.stage) : ''}
                      </span>
                    </div>
                    <small>
                      {item.titleId} · {discLabel(item.disc, item.discs || 0)} · {item.route}
                      {item.provider ? ' · via ' + providerLabel(item.provider) : ''}
                      {item.sourceOutputId ? ' · from previous output' : ''}
                      {item.bytesTotal
                        ? ' · ' + bytes(item.bytesDone) + ' of ' + bytes(item.bytesTotal)
                        : ' · ' + bytes(item.bytesDone || 0) + ' processed (size unknown)'}
                      {' · ' + bytes(item.speedBps || 0) + '/s'}
                      {item.attempts > 1 ? ' · ' + item.attempts + ' attempts' : ''}
                    </small>
                    <div
                      className={
                        'cv-progress cv-progress-small' +
                        (itemPercent < 0 &&
                        ['running', 'active', 'converting'].includes(
                          (item.status || '').toLowerCase(),
                        )
                          ? ' cv-progress-indeterminate'
                          : '')
                      }
                      role="progressbar"
                      aria-label={'Progress for ' + item.name}
                      aria-valuemin={0}
                      aria-valuemax={100}
                      {...(itemPercent < 0 ? {} : { 'aria-valuenow': itemPercent })}
                    >
                      <span style={itemPercent < 0 ? undefined : { width: itemPercent + '%' }} />
                    </div>
                    {item.outputName && (
                      <small>
                        Output: {item.outputName}
                        {item.outputSize ? ' · ' + bytes(item.outputSize) : ''}
                        {item.sha256 ? ' · SHA-256 ' + shaShort(item.sha256) : ''}
                      </small>
                    )}
                    {failure && <small className="cv-item-error">{failure}</small>}
                  </li>
                )
              })}
            </ul>
          )}
          {jobs.length > 1 && (
            <>
              <h3>Job history</h3>
              <ul className="cv-history">
                {jobs.slice(0, 20).map((j) => (
                  <li key={String(j.id)}>
                    <button
                      type="button"
                      aria-pressed={String(current.id) === String(j.id)}
                      onClick={() =>
                        viewJob(String(j.id) === String(newest?.id) ? null : String(j.id))
                      }
                    >
                      View job {String(j.id)}
                    </button>{' '}
                    {j.kind} · {j.route} · {j.status} · {fmt(j.completed)} completed ·{' '}
                    {fmt(j.failed)} failed · {fmt(j.skipped)} skipped · started{' '}
                    {whenMs(j.startedMs || j.createdMs)}
                    {j.finishedMs ? ' · finished ' + whenMs(j.finishedMs) : ''}
                    {j.error ? ' · ' + friendlyError('', j.error) : ''}
                  </li>
                ))}
              </ul>
              {jobs.length > 20 && <p className="cv-meta">Showing the 20 most recent jobs.</p>}
            </>
          )}
        </>
      )}
      {note && <p role="status">{note}</p>}
    </section>
  )
}

// ---------------------------------------------------------------------------
// Outputs inventory: every converted/imported file with format taxonomy
// label, hash and provenance.
// ---------------------------------------------------------------------------
export function ConversionOutputs({
  outputs,
  selectedIds,
  onToggle,
  onConvertAgain,
  onChanged,
}: {
  outputs: ConversionOutput[]
  selectedIds?: number[]
  onToggle?: (output: ConversionOutput) => void
  onConvertAgain?: (output: ConversionOutput) => void
  onChanged?: () => void
}) {
  const [note, setNote] = useState('')
  const [busyId, setBusyId] = useState('')
  const [confirmRemove, setConfirmRemove] = useState<ConversionOutput>()
  const interactive = !!onChanged
  if (!outputs.length) return <p role="status">No conversion outputs match.</p>

  const act = async (output: ConversionOutput, fn: () => Promise<string>) => {
    setBusyId(String(output.id))
    setNote('')
    try {
      setNote(await fn())
      onChanged?.()
    } catch (e) {
      setNote(errorText(e))
    } finally {
      setBusyId('')
    }
  }
  const verify = (output: ConversionOutput) =>
    act(output, async () => {
      const next = await api<ConversionOutput>(
        '/conversion/outputs/' + encodeURIComponent(String(output.id)) + '/verify',
        {},
      )
      return (
        'Re-verified ' +
        output.name +
        ': ' +
        stateLabel(next.state || output.state) +
        (next.verified ? ', hash and structure verified.' : ', not verified.')
      )
    })
  const remove = (output: ConversionOutput) =>
    act(output, async () => {
      // Generated outputs only; the backend refuses originals.
      await api('/conversion/outputs/' + encodeURIComponent(String(output.id)) + '/delete', {
        confirm: true,
      })
      setConfirmRemove(undefined)
      return 'Removed generated output ' + output.name + '.'
    })
  const isOriginal = (output: ConversionOutput) =>
    ['iso-original', 'original-iso', 'original'].includes((output.format || '').toLowerCase())

  return (
    <>
      <div className="cv-scroll">
        <table className="cv-table">
          <thead>
            <tr>
              {interactive && <th>Use as source</th>}
              {['Output', 'Format', 'State', 'Disc', 'Size', 'SHA-256', 'Source', 'Created'].map(
                (v) => (
                  <th key={v}>{v}</th>
                ),
              )}
              {interactive && <th>Actions</th>}
            </tr>
          </thead>
          <tbody>
            {outputs.map((output) => {
              const state = (output.state || 'present').toLowerCase()
              const canSource =
                state === 'present' && (!output.routes || output.routes.length > 0)
              return (
                <tr key={String(output.id)}>
                  {interactive && (
                    <td>
                      <input
                        type="checkbox"
                        aria-label={'Select output ' + output.name + ' as conversion source'}
                        checked={!!selectedIds?.includes(Number(output.id))}
                        disabled={!canSource}
                        title={
                          canSource
                            ? undefined
                            : state !== 'present'
                              ? 'Only present outputs can be conversion sources'
                              : 'No conversion routes from this format'
                        }
                        onChange={() => onToggle?.(output)}
                      />
                    </td>
                  )}
                  <td>
                    <b>{output.name}</b>
                    <small>
                      {output.gameName ? output.gameName + ' · ' : ''}
                      {output.titleId}
                      {output.mediaId ? ' · media ' + output.mediaId : ''}
                      {output.edition ? ' · ' + output.edition : ''}
                      {output.region ? ' · ' + output.region : ''}
                      {output.route ? ' · via ' + output.route : ''}
                    </small>
                  </td>
                  <td>
                    <span className="cv-badge">{formatLabel(output.format)}</span>
                  </td>
                  <td>
                    <span className={'cv-badge cv-state-' + state}>{stateLabel(state)}</span>
                    <small>
                      {output.verified
                        ? 'Verified' + (output.verifiedMs ? ' ' + whenMs(output.verifiedMs) : '')
                        : 'Not verified'}
                    </small>
                  </td>
                  <td>{discLabel(output.disc, output.discs)}</td>
                  <td>{bytes(output.size)}</td>
                  <td>
                    <code title={output.sha256 || undefined}>{shaShort(output.sha256)}</code>
                  </td>
                  <td>
                    {output.sourceName || 'Unknown'}
                    {output.sourceFormat ? (
                      <small>from {formatLabel(output.sourceFormat)}</small>
                    ) : null}
                  </td>
                  <td>{whenMs(output.createdMs)}</td>
                  {interactive && (
                    <td>
                      <div className="cv-row-actions">
                        <button
                          type="button"
                          disabled={busyId === String(output.id)}
                          aria-label={'Re-verify ' + output.name}
                          onClick={() => void verify(output)}
                        >
                          Re-verify
                        </button>
                        <button
                          type="button"
                          disabled={!canSource}
                          aria-label={'Convert ' + output.name + ' again'}
                          onClick={() => onConvertAgain?.(output)}
                        >
                          Convert again
                        </button>
                        <button
                          type="button"
                          disabled={busyId === String(output.id) || isOriginal(output)}
                          title={
                            isOriginal(output)
                              ? 'Original ISOs cannot be removed here'
                              : undefined
                          }
                          aria-label={'Remove ' + output.name}
                          onClick={() => setConfirmRemove(output)}
                        >
                          Remove
                        </button>
                      </div>
                    </td>
                  )}
                </tr>
              )
            })}
          </tbody>
        </table>
      </div>
      {confirmRemove && (
        <div className="cv-confirm" role="alertdialog" aria-label="Confirm output removal">
          <h4>Remove generated output?</h4>
          <p>
            Remove <b>{confirmRemove.name}</b> ({bytes(confirmRemove.size)}) from the output area?
            Only generated outputs can be removed; original ISOs and library sources are never
            touched. This cannot be undone.
          </p>
          <div className="cv-actions">
            <button
              type="button"
              className="primary"
              disabled={busyId === String(confirmRemove.id)}
              onClick={() => void remove(confirmRemove)}
            >
              Confirm removal
            </button>
            <button type="button" onClick={() => setConfirmRemove(undefined)}>
              Keep output
            </button>
          </div>
        </div>
      )}
      {note && <p role="status">{note}</p>}
    </>
  )
}

const outputFormatFilters: [string, string][] = [
  ['', 'All formats'],
  ['god', 'GOD package'],
  ['iso-original', 'Original ISO'],
  ['iso-reconstructed', 'Reconstructed ISO'],
  ['xiso-trimmed', 'Trimmed XISO'],
  ['xex-extracted', 'Extracted XEX'],
  ['zar', 'ZAR'],
]

// Outputs inventory with server-side search/filter (search, format, state).
function ConversionOutputsPanel({
  refreshKey,
  selectedIds,
  onToggle,
  onConvertAgain,
  onConvertSelected,
  convertDisabled,
  onChanged,
}: {
  refreshKey: number
  selectedIds: number[]
  onToggle: (output: ConversionOutput) => void
  onConvertAgain: (output: ConversionOutput) => void
  onConvertSelected: () => void
  convertDisabled: boolean
  onChanged: () => void
}) {
  const [outputs, setOutputs] = useState<ConversionOutput[]>([])
  const [loaded, setLoaded] = useState(false)
  const [error, setError] = useState('')
  const [search, setSearch] = useState('')
  const [format, setFormat] = useState('')
  const [state, setState] = useState('')

  useEffect(() => {
    let live = true
    const timer = setTimeout(() => {
      const params = new URLSearchParams()
      if (search) params.set('search', search)
      if (format) params.set('format', format)
      if (state) params.set('state', state)
      api<{ outputs: ConversionOutput[] }>('/conversion/outputs?' + params)
        .then((res) => {
          if (!live) return
          setOutputs(res.outputs || [])
          setError('')
          setLoaded(true)
        })
        .catch((e) => {
          if (!live) return
          setError(errorText(e))
          setLoaded(true)
        })
    }, 250)
    return () => {
      live = false
      clearTimeout(timer)
    }
  }, [search, format, state, refreshKey])

  return (
    <section className="panel cv-panel" aria-label="Conversion outputs">
      <h2>Outputs</h2>
      <div className="cv-bar">
        <input
          type="search"
          aria-label="Search outputs"
          placeholder="Search game, file, Title ID, Media ID or edition"
          maxLength={128}
          value={search}
          onChange={(e) => setSearch(e.target.value)}
        />
        <select
          aria-label="Output format filter"
          value={format}
          onChange={(e) => setFormat(e.target.value)}
        >
          {outputFormatFilters.map(([value, label]) => (
            <option key={value} value={value}>
              {label}
            </option>
          ))}
        </select>
        <select
          aria-label="Output state filter"
          value={state}
          onChange={(e) => setState(e.target.value)}
        >
          <option value="">All states</option>
          <option value="present">Present</option>
          <option value="missing">Missing</option>
          <option value="modified">Modified</option>
        </select>
        <button
          type="button"
          className="primary"
          disabled={convertDisabled || !selectedIds.length}
          onClick={onConvertSelected}
        >
          Convert selected outputs{selectedIds.length ? ' (' + selectedIds.length + ')' : ''}
        </button>
      </div>
      {error ? (
        <p role="alert">Outputs are unavailable. {error}</p>
      ) : !loaded ? (
        <p role="status">Loading outputs…</p>
      ) : (
        <ConversionOutputs
          outputs={outputs}
          selectedIds={selectedIds}
          onToggle={onToggle}
          onConvertAgain={onConvertAgain}
          onChanged={onChanged}
        />
      )}
    </section>
  )
}

// ---------------------------------------------------------------------------
// Original ISO acquisition: candidates from the operator-allowlisted archive
// items. Discover -> select -> plan preview -> explicit confirm. Owning a
// game is not authorization to download it; only obtain items you are
// authorized to obtain.
// ---------------------------------------------------------------------------
function IsoAcquisition({
  enabled,
  onStarted,
}: {
  enabled: boolean
  onStarted: () => void
}) {
  const [candidates, setCandidates] = useState<IsoCandidate[]>([])
  const [loaded, setLoaded] = useState(false)
  const [selected, setSelected] = useState<number[]>([])
  const [plan, setPlan] = useState<IsoPlan>()
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)
  const [godOnly, setGodOnly] = useState(false)
  const [godSources, setGodSources] = useState<ConversionSource[]>([])

  const load = useCallback(async () => {
    try {
      const res = await api<{ candidates: IsoCandidate[] }>('/conversion/iso-candidates')
      setCandidates(res.candidates || [])
    } catch {
      setCandidates([])
    } finally {
      setLoaded(true)
    }
  }, [])
  useEffect(() => {
    void load()
  }, [load])

  const act = async (fn: () => Promise<string>) => {
    setBusy(true)
    setNote('')
    try {
      const result = await fn()
      if (result) setNote(result)
    } catch (e) {
      setNote(errorText(e))
    } finally {
      setBusy(false)
    }
  }
  const discover = () =>
    act(async () => {
      const res = await api<{ candidates: IsoCandidate[] }>(
        '/conversion/iso-candidates/discover',
        {},
      )
      setCandidates(res.candidates || [])
      setLoaded(true)
      setPlan(undefined)
      return 'Discovery finished: ' + fmt((res.candidates || []).length) + ' candidate(s).'
    })
  const preview = () =>
    act(async () => {
      setPlan(
        await api<IsoPlan>('/conversion/iso-candidates/plan', { candidateIds: selected }),
      )
      return ''
    })
  const confirm = () =>
    act(async () => {
      await api('/conversion/iso-candidates/confirm', {
        candidateIds: selected,
        confirm: true,
      })
      setPlan(undefined)
      setSelected([])
      onStarted()
      await load()
      return 'Original ISO download started. Track it in Jobs or the conversion jobs panel.'
    })
  const toggleGodOnly = (next: boolean) => {
    setGodOnly(next)
    if (!next) return
    api<{ sources: ConversionSource[] }>('/conversion/sources?filter=god-without-original')
      .then((res) => setGodSources(res.sources || []))
      .catch((e) => setNote(errorText(e)))
  }
  const godTitleIds = new Set(godSources.map((source) => source.titleId))
  const visible = godOnly
    ? candidates.filter((candidate) => godTitleIds.has(candidate.titleId))
    : candidates
  const conflicts = (plan?.items || []).filter((item) => item.conflict)

  return (
    <section className="panel cv-panel" aria-label="Original ISO acquisition">
      <h2>Original ISO acquisition</h2>
      <p>
        Find original disc images for games you only have as GOD packages, from the archive items
        allowlisted in Conversion settings. Owning a game is not authorization to download it;
        only obtain items you are authorized to obtain. Downloads land in the output area and are
        verified before publishing.
      </p>
      {!enabled && (
        <p role="status">
          Original ISO acquisition is disabled. Enable it and allowlist archive items in Conversion
          settings below.
        </p>
      )}
      <div className="cv-bar">
        <button type="button" disabled={busy || !enabled} onClick={() => void discover()}>
          Discover candidates
        </button>
        <button type="button" disabled={busy} onClick={() => void load()}>
          Refresh candidates
        </button>
        <label className="cv-check">
          <input
            type="checkbox"
            checked={godOnly}
            onChange={(e) => toggleGodOnly(e.target.checked)}
          />
          Only GOD games without an original ISO
        </label>
      </div>
      {godOnly && (
        <p role="status">
          {fmt(godSources.length)} GOD source{godSources.length === 1 ? '' : 's'} without an
          original ISO; showing candidates for those titles.
        </p>
      )}
      {!loaded ? (
        <p role="status">Loading ISO candidates…</p>
      ) : !visible.length ? (
        <p role="status">
          No ISO candidates{godOnly ? ' for GOD games without an original' : ''} yet.
          {enabled ? ' Run discovery to look in the allowlisted archive items.' : ''}
        </p>
      ) : (
        <ul className="cv-import-list">
          {visible.map((candidate) => {
            const blocked = ['already_have_original', 'downloaded'].includes(candidate.matchStatus)
            return (
              <li key={candidate.id}>
                <label className="cv-check">
                  <input
                    type="checkbox"
                    aria-label={'Select ISO candidate ' + candidate.name}
                    checked={selected.includes(candidate.id)}
                    disabled={blocked}
                    onChange={() => {
                      setPlan(undefined)
                      setSelected((ids) =>
                        ids.includes(candidate.id)
                          ? ids.filter((id) => id !== candidate.id)
                          : [...ids, candidate.id],
                      )
                    }}
                  />
                  <span>
                    <b>{candidate.name}</b> · {bytes(candidate.size)} · {candidate.titleId}
                    {candidate.mediaId ? ' · media ' + candidate.mediaId : ''} ·{' '}
                    {discLabel(candidate.disc, candidate.discs)}
                    {candidate.edition ? ' · ' + candidate.edition : ''}
                    {candidate.region ? ' · ' + candidate.region : ''} · via{' '}
                    {candidate.provider || 'archive'}
                    <small>
                      {' '}
                      {matchLabel(candidate.matchStatus)}
                      {candidate.trustedHash ? ' · trusted hash' : ' · hash not trusted'}
                      {candidate.sha256 ? ' · SHA-256 ' + shaShort(candidate.sha256) : ''}
                    </small>
                  </span>
                </label>
                <span className="cv-badge">{matchLabel(candidate.matchStatus)}</span>
              </li>
            )
          })}
        </ul>
      )}
      <div className="cv-actions">
        <button
          type="button"
          disabled={busy || !selected.length}
          onClick={() => void preview()}
        >
          Preview download plan{selected.length ? ' (' + selected.length + ')' : ''}
        </button>
      </div>
      {plan && (
        <div className="cv-confirm cv-plan" role="alertdialog" aria-label="Confirm ISO download">
          <h4>Confirm original ISO download</h4>
          <p>
            Download {fmt(plan.items.length)} original ISO{plan.items.length === 1 ? '' : 's'} (
            {bytes(plan.totalBytes)}) into the output area. Existing outputs are never overwritten.
          </p>
          <div className="cv-plan-list">
            <ul>
              {plan.items.map((item) => (
                <li key={item.candidateId}>
                  <b>{item.name}</b> ({item.titleId}
                  {item.mediaId ? ' · media ' + item.mediaId : ''} ·{' '}
                  {discLabel(item.disc, 0)} · {matchLabel(item.matchStatus)})
                  <small>
                    {item.outputName} · {bytes(item.size)}
                  </small>
                  {item.conflict && (
                    <small className="cv-item-error">Conflict: {item.conflict}</small>
                  )}
                </li>
              ))}
            </ul>
          </div>
          {!!plan.warnings?.length && (
            <ul className="cv-warnings">
              {plan.warnings.map((warning) => (
                <li key={warning}>{warning}</li>
              ))}
            </ul>
          )}
          {conflicts.length > 0 && (
            <p role="alert">
              {fmt(conflicts.length)} conflict{conflicts.length === 1 ? '' : 's'} must be resolved
              first; nothing will be overwritten.
            </p>
          )}
          <div className="cv-actions">
            <button
              type="button"
              className="primary"
              disabled={busy || !plan.items.length || conflicts.length > 0}
              onClick={() => void confirm()}
            >
              Confirm download
            </button>
            <button type="button" disabled={busy} onClick={() => setPlan(undefined)}>
              Cancel
            </button>
          </div>
        </div>
      )}
      {note && <p role="status">{note}</p>}
    </section>
  )
}

// ---------------------------------------------------------------------------
// Original ISO import: files the user placed in downloads/imports. This is
// deliberately separate from GOD reconstruction, and possession of a file
// is not treated as proof of authorization.
// ---------------------------------------------------------------------------
function ConversionImports({
  downloadsAvailable,
  onImported,
}: {
  downloadsAvailable: boolean
  onImported: () => void
}) {
  const [imports, setImports] = useState<ConversionImport[]>([])
  const [loaded, setLoaded] = useState(false)
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)

  const load = useCallback(async () => {
    try {
      const res = await api<{ imports: ConversionImport[] }>('/conversion/imports')
      setImports(res.imports || [])
    } catch {
      setImports([])
    } finally {
      setLoaded(true)
    }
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

  const importFile = (name: string) =>
    act(async () => {
      await api('/conversion/import', { name })
      await load()
      onImported()
      return 'Imported ' + name + ' into the output inventory as an original ISO.'
    })

  return (
    <section className="panel cv-panel" aria-label="Original ISO import">
      <h2>Original ISO import</h2>
      <p>
        Place an original disc image you already have in the downloads imports folder, then import
        it into the output inventory. This is separate from reconstructing an ISO from a GOD
        package: an imported original keeps its original layout. Owning or possessing a file does
        not by itself establish authorization to use or distribute it; only import content you are
        authorized to use.
      </p>
      {!downloadsAvailable ? (
        <p role="status">
          Downloads area unavailable; original ISO imports cannot be listed or imported until the
          downloads mount is configured.
        </p>
      ) : !loaded ? (
        <p role="status">Loading imports…</p>
      ) : !imports.length ? (
        <p role="status">No files waiting in the imports folder.</p>
      ) : (
        <ul className="cv-import-list">
          {imports.map((file) => (
            <li key={file.name}>
              <span>
                <b>{file.name}</b> · {bytes(file.size)} · {formatLabel(file.detectedFormat)}
                {file.titleId ? ' · ' + file.titleId : ''}
                {file.mediaId ? ' · media ' + file.mediaId : ''}
                {file.disc ? ' · ' + discLabel(file.disc, 0) : ''} ·{' '}
                {file.matched ? 'Matches a catalog title' : 'No catalog match'}
              </span>
              <button
                type="button"
                disabled={busy}
                aria-label={'Import ' + file.name}
                onClick={() => void importFile(file.name)}
              >
                Import
              </button>
            </li>
          ))}
        </ul>
      )}
      <div className="cv-actions">
        <button type="button" disabled={busy} onClick={() => void load()}>
          Refresh imports
        </button>
      </div>
      {note && <p role="status">{note}</p>}
    </section>
  )
}

// ---------------------------------------------------------------------------
// Settings: local conversion limits plus the optional external
// Compressatorium service. The token is write-only: it is never read back,
// and leaving it blank keeps the saved token.
// ---------------------------------------------------------------------------
function ConversionSettingsPanel({
  summary,
  onSaved,
}: {
  summary: ConversionSummary
  onSaved: () => void
}) {
  const [concurrency, setConcurrency] = useState(summary.settings.concurrency)
  const [cpuLimit, setCpuLimit] = useState(summary.settings.cpuLimit)
  const [memoryLimitMB, setMemoryLimitMB] = useState(summary.settings.memoryLimitMB)
  const [autoVerify, setAutoVerify] = useState(summary.settings.autoVerify)
  const [humanReadableNames, setHumanReadableNames] = useState(
    summary.settings.humanReadableNames ?? false,
  )
  const [isoArchiveEnabled, setIsoArchiveEnabled] = useState(
    summary.settings.isoArchiveEnabled ?? false,
  )
  const [isoArchiveItems, setIsoArchiveItems] = useState(
    (summary.settings.isoArchiveItems || []).join('\n'),
  )
  const [enabled, setEnabled] = useState(summary.compressatorium.enabled)
  const [baseUrl, setBaseUrl] = useState(summary.compressatorium.baseUrl || '')
  const [token, setToken] = useState('')
  const [hasToken, setHasToken] = useState(summary.compressatorium.hasToken)
  const [mappings, setMappings] = useState<{ local: string; remote: string }[]>(
    summary.compressatorium.pathMappings || [],
  )
  // The summary contract does not return saved path mappings yet, so only
  // send them once the user edits the list; sending an untouched empty list
  // could clear mappings saved earlier.
  const [mappingsDirty, setMappingsDirty] = useState(false)
  const [capabilities, setCapabilities] = useState<string[]>(
    summary.compressatorium.capabilities || [],
  )
  const [capabilityDetails, setCapabilityDetails] = useState<CapabilityDetail[]>(
    summary.compressatorium.capabilityDetails || [],
  )
  const [mappingStatuses, setMappingStatuses] = useState<MappingStatus[]>(
    summary.compressatorium.mappingStatuses || [],
  )
  const [compressState, setCompressState] = useState(summary.compressatorium.state || '')
  const [testNote, setTestNote] = useState(
    summary.compressatorium.lastTestError
      ? 'Last connection test failed: ' + summary.compressatorium.lastTestError
      : summary.compressatorium.lastTestOk
        ? 'Last connection test succeeded.'
        : '',
  )
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)

  const act = async (fn: () => Promise<string>) => {
    setBusy(true)
    try {
      const result = await fn()
      if (result) setNote(result)
    } catch (e) {
      setNote(errorText(e))
    } finally {
      setBusy(false)
    }
  }

  const save = () =>
    act(async () => {
      const body: Record<string, unknown> = {
        concurrency,
        cpuLimit,
        memoryLimitMB,
        autoVerify,
        humanReadableNames,
        isoArchiveEnabled,
        isoArchiveItems: isoArchiveItems
          .split(/[\n,]/)
          .map((item) => item.trim())
          .filter(Boolean),
        compressatoriumEnabled: enabled,
        compressatoriumBaseUrl: baseUrl,
        // Write-only: empty means unchanged.
        compressatoriumToken: token,
      }
      if (mappingsDirty)
        body.compressatoriumPathMappings = mappings.filter((m) => m.local || m.remote)
      const res = await api<{
        settings?: ConversionSettings
        compressatorium?: Compressatorium
      }>('/conversion/settings', body)
      if (token) setHasToken(true)
      setToken('')
      if (res.compressatorium) {
        setHasToken(res.compressatorium.hasToken)
        setCapabilities(res.compressatorium.capabilities || [])
        setCapabilityDetails(res.compressatorium.capabilityDetails || [])
        setMappingStatuses(res.compressatorium.mappingStatuses || [])
        setCompressState(res.compressatorium.state || '')
      }
      // Refresh summary/routes so provider options reflect the new settings.
      onSaved()
      return 'Conversion settings saved.'
    })

  const testConnection = () =>
    act(async () => {
      const res = await api<{
        ok: boolean
        version: string
        capabilities: string[]
        capabilityDetails?: CapabilityDetail[]
        mappingStatuses?: MappingStatus[]
        state?: string
        error: string
      }>('/conversion/compressatorium/test', {})
      if (res.capabilities?.length) setCapabilities(res.capabilities)
      if (res.capabilityDetails) setCapabilityDetails(res.capabilityDetails)
      if (res.mappingStatuses) setMappingStatuses(res.mappingStatuses)
      if (res.state) setCompressState(res.state)
      // Refresh routes/provider availability after a connection test.
      onSaved()
      const result = res.ok
        ? 'Compressatorium connection OK' + (res.version ? ' · version ' + res.version : '') + '.'
        : 'Compressatorium connection failed' + (res.error ? ': ' + res.error : '.')
      setTestNote(result)
      return ''
    })

  const updateMapping = (index: number, field: 'local' | 'remote', value: string) => {
    setMappingsDirty(true)
    setMappings((list) => list.map((m, i) => (i === index ? { ...m, [field]: value } : m)))
  }

  return (
    <section className="panel cv-panel cv-settings" aria-label="Conversion settings">
      <h2>Conversion settings</h2>
      <div className="cv-settings-grid">
        <label>
          Concurrency (parallel conversions)
          <input
            type="number"
            min={1}
            max={16}
            step={1}
            value={concurrency}
            onChange={(e) => setConcurrency(Number(e.target.value))}
          />
        </label>
        <label>
          CPU limit (cores, 0 = no explicit limit)
          <input
            type="number"
            min={0}
            step={0.5}
            value={cpuLimit}
            onChange={(e) => setCpuLimit(Number(e.target.value))}
          />
        </label>
        <label>
          Memory limit (MB, 0 = no explicit limit)
          <input
            type="number"
            min={0}
            step={128}
            value={memoryLimitMB}
            onChange={(e) => setMemoryLimitMB(Number(e.target.value))}
          />
        </label>
        <label className="cv-check">
          <input
            type="checkbox"
            checked={autoVerify}
            onChange={(e) => setAutoVerify(e.target.checked)}
          />
          Verify outputs automatically after conversion
        </label>
        <label className="cv-check">
          <input
            type="checkbox"
            checked={humanReadableNames}
            onChange={(e) => setHumanReadableNames(e.target.checked)}
          />
          Human-readable output filenames (game name instead of Title ID folders)
        </label>
      </div>

      <h3>Original ISO acquisition</h3>
      <label className="cv-check">
        <input
          type="checkbox"
          checked={isoArchiveEnabled}
          onChange={(e) => setIsoArchiveEnabled(e.target.checked)}
        />
        Enable original ISO acquisition from allowlisted archive items
      </label>
      <label>
        Allowlisted archive items (one item identifier per line)
        <textarea
          rows={3}
          placeholder="archive-item-identifier"
          value={isoArchiveItems}
          onChange={(e) => setIsoArchiveItems(e.target.value)}
        />
      </label>
      <p className="cv-meta">
        Only these archive items are ever searched for original ISO candidates. Leave empty to
        disable discovery.
      </p>

      <h3>Compressatorium (external, optional)</h3>
      <p>
        Compressatorium is an external service you run yourself; conversion works without it. It
        only operates through shared directories that both this server and Compressatorium can
        see, and the path mappings below translate between the two sides. It has no GOD support:
        GOD conversions are never sent to it.
      </p>
      <label className="cv-check">
        <input type="checkbox" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
        Enable Compressatorium for supported routes
      </label>
      <label>
        Compressatorium base URL
        <input
          type="url"
          placeholder="http://compressatorium.local:8080"
          value={baseUrl}
          onChange={(e) => setBaseUrl(e.target.value)}
        />
      </label>
      <label>
        Compressatorium token{' '}
        {hasToken ? '(a token is saved; leave blank to keep it)' : '(no token saved)'}
        <input
          type="password"
          autoComplete="off"
          placeholder={hasToken ? 'Token saved — leave blank to keep it' : 'Paste token'}
          value={token}
          onChange={(e) => setToken(e.target.value)}
        />
      </label>
      <div className="cv-mappings">
        <p className="cv-meta">
          Shared-directory path mappings: the path as this server sees it, and the same directory
          as Compressatorium sees it.
        </p>
        {mappings.map((mapping, index) => (
          <div className="cv-mapping" key={index}>
            <label>
              Local path
              <input
                value={mapping.local}
                placeholder="/output"
                onChange={(e) => updateMapping(index, 'local', e.target.value)}
              />
            </label>
            <label>
              Remote path
              <input
                value={mapping.remote}
                placeholder="/shared/output"
                onChange={(e) => updateMapping(index, 'remote', e.target.value)}
              />
            </label>
            <button
              type="button"
              aria-label={'Remove path mapping ' + (index + 1)}
              onClick={() => {
                setMappingsDirty(true)
                setMappings((list) => list.filter((_, i) => i !== index))
              }}
            >
              Remove
            </button>
          </div>
        ))}
        <button
          type="button"
          onClick={() => {
            setMappingsDirty(true)
            setMappings((list) => [...list, { local: '', remote: '' }])
          }}
        >
          Add path mapping
        </button>
      </div>
      <div className="cv-actions">
        <button type="button" className="primary" disabled={busy} onClick={() => void save()}>
          Save conversion settings
        </button>
        <button type="button" disabled={busy} onClick={() => void testConnection()}>
          Test Compressatorium connection
        </button>
      </div>
      {testNote && <p role="status">{testNote}</p>}
      {compressState && (
        <p>
          Compressatorium state:{' '}
          <span className="cv-badge">{stateLabel(compressState)}</span>
          {summary.compressatorium.version
            ? ' · version ' + summary.compressatorium.version
            : ''}
        </p>
      )}
      {!!capabilities.length && (
        <p>
          Compressatorium capabilities: {capabilities.join(', ')}
        </p>
      )}
      {!!capabilityDetails.length && (
        <ul className="cv-capabilities" aria-label="Compressatorium capability details">
          {capabilityDetails.map((detail) => (
            <li key={detail.route + '/' + detail.tool + '/' + detail.mode}>
              <b>{detail.route}</b>
              {detail.tool ? ' · ' + detail.tool : ''}
              {detail.mode ? ' · ' + detail.mode : ''}{' '}
              <span className={'cv-badge ' + (detail.available ? 'cv-state-present' : 'cv-state-missing')}>
                {detail.available ? 'Available' : 'Unavailable'}
              </span>
              {!detail.available && detail.reason ? <small>{detail.reason}</small> : null}
            </li>
          ))}
        </ul>
      )}
      {!!mappingStatuses.length && (
        <ul className="cv-capabilities" aria-label="Path mapping status">
          {mappingStatuses.map((mapping) => (
            <li key={mapping.local + '->' + mapping.remote}>
              <code>{mapping.local}</code> → <code>{mapping.remote}</code>{' '}
              <span className={'cv-badge ' + (mapping.ok ? 'cv-state-present' : 'cv-state-missing')}>
                {mapping.ok ? 'OK' : 'Problem'}
              </span>
              {!mapping.ok && mapping.reason ? <small>{mapping.reason}</small> : null}
            </li>
          ))}
        </ul>
      )}
      {note && <p role="status">{note}</p>}
    </section>
  )
}

const PAGE_SIZE = 50
const formatFilters: [string, string][] = [
  ['', 'All formats'],
  ['god', 'GOD package'],
  ['iso', 'Original ISO'],
  ['xex', 'Extracted XEX'],
  ['zar', 'ZAR'],
]

export function ConversionPage() {
  const [summary, setSummary] = useState<ConversionSummary>()
  const [summaryError, setSummaryError] = useState(false)
  const [sources, setSources] = useState<ConversionSource[]>([])
  const [sourcesLoaded, setSourcesLoaded] = useState(false)
  const [search, setSearch] = useState('')
  const [format, setFormat] = useState('')
  const [routeId, setRouteId] = useState('')
  const [selected, setSelected] = useState<number[]>([])
  const [selectedOutputs, setSelectedOutputs] = useState<number[]>([])
  const [provider, setProvider] = useState('')
  const [page, setPage] = useState(1)
  const [note, setNote] = useState('')
  const [jobKey, setJobKey] = useState(0)
  const [dataKey, setDataKey] = useState(0)
  const [jobActive, setJobActive] = useState(false)
  const [planFor, setPlanFor] = useState<{ packageIds: number[]; outputIds: number[] }>()

  const loadSummary = useCallback(async () => {
    try {
      const next = await api<ConversionSummary>('/conversion/summary')
      setSummary(next)
      setSummaryError(false)
      // Default to the first available route once routes are known.
      setRouteId((current) =>
        current && next.routes?.some((r) => r.id === current && r.available)
          ? current
          : next.routes?.find((r) => r.available)?.id || '',
      )
    } catch {
      setSummaryError(true)
    }
  }, [])

  useEffect(() => {
    void loadSummary()
  }, [loadSummary, dataKey])

  // Keep stats and outputs fresh while a job is running.
  useEffect(() => {
    if (!jobActive) return
    const timer = setInterval(() => void loadSummary(), 2000)
    return () => clearInterval(timer)
  }, [jobActive, loadSummary])

  useEffect(() => {
    let live = true
    const timer = setTimeout(() => {
      const params = new URLSearchParams()
      if (search) params.set('search', search)
      if (format) params.set('format', format)
      api<{ sources: ConversionSource[] }>('/conversion/sources?' + params)
        .then((res) => {
          if (live) {
            setSources(res.sources || [])
            setSourcesLoaded(true)
          }
        })
        .catch(() => {
          if (live) setSourcesLoaded(true)
        })
    }, 250)
    return () => {
      live = false
      clearTimeout(timer)
    }
  }, [search, format, dataKey])

  const pageCount = Math.max(1, Math.ceil(sources.length / PAGE_SIZE))
  useEffect(() => {
    if (page > pageCount) setPage(pageCount)
  }, [page, pageCount])
  const pageSources = sources.slice((page - 1) * PAGE_SIZE, page * PAGE_SIZE)

  const refreshAll = useCallback(() => setDataKey((n) => n + 1), [])
  const jobStarted = useCallback(() => {
    setJobKey((n) => n + 1)
    setNote('Conversion job started. Track it above or on the Jobs page.')
  }, [])
  const activeChanged = useCallback((active: boolean) => setJobActive(active), [])

  const routes = summary?.routes || []
  const route = routes.find((r) => r.id === routeId)
  const providerOptions = route?.providers || []
  // Keep the chosen provider only while the route offers it and it is
  // available; otherwise fall back to the first available option. Routes
  // without provider options send no provider (native default).
  const effectiveProvider = providerOptions.length
    ? providerOptions.some((o) => o.provider === provider && o.available)
      ? provider
      : providerOptions.find((o) => o.available)?.provider || ''
    : ''
  const convertAgain = (output: ConversionOutput) => {
    setSelectedOutputs([Number(output.id)])
    const nextRoute = (output.routes || []).find((id) =>
      routes.some((r) => r.id === id && r.available),
    )
    if (nextRoute) setRouteId(nextRoute)
    setNote(
      'Output ' +
        output.name +
        ' selected as a conversion source. Choose a route and provider, then convert.',
    )
    document.querySelector('.cv')?.scrollIntoView({ behavior: 'smooth' })
  }
  const toggleOutput = (output: ConversionOutput) =>
    setSelectedOutputs((ids) =>
      ids.includes(Number(output.id))
        ? ids.filter((id) => id !== Number(output.id))
        : [...ids, Number(output.id)],
    )
  const routeLabel = (id: string) => routes.find((r) => r.id === id)?.label || id
  const storageReady = !!summary?.workspaceAvailable && !!summary?.outputAvailable

  // Selection is by packageId and survives paging and search/filter changes.
  // Select-all-matching only adds sources the chosen route can convert.
  const capable = (source: ConversionSource) => !routeId || (source.routes || []).includes(routeId)
  const matchingIds = sources.filter(capable).map((s) => s.packageId)
  const matchingSelected = matchingIds.filter((id) => selected.includes(id)).length
  const allMatchingSelected = matchingIds.length > 0 && matchingSelected === matchingIds.length
  const selectAllMatching = () =>
    setSelected((ids) => [...ids, ...matchingIds.filter((id) => !ids.includes(id))])
  const deselectMatching = () =>
    setSelected((ids) => ids.filter((id) => !matchingIds.includes(id)))
  const invertMatching = () =>
    setSelected((ids) => [
      ...ids.filter((id) => !matchingIds.includes(id)),
      ...matchingIds.filter((id) => !ids.includes(id)),
    ])
  const selectedIncapable = sources.filter(
    (s) => selected.includes(s.packageId) && !capable(s),
  ).length

  const stats: [string, string][] = summary
    ? [
        ['Queued', fmt(summary.stats.queued)],
        ['Running', fmt(summary.stats.running)],
        ['Completed', fmt(summary.stats.completed)],
        ['Failed', fmt(summary.stats.failed)],
        ['Outputs', fmt(summary.stats.outputs)],
        ['Output size', bytes(summary.stats.outputBytes)],
        [
          'Workspace free space',
          summary.workspaceAvailable ? bytes(summary.workspaceFreeBytes) : 'Unavailable',
        ],
        [
          'Output free space',
          summary.outputAvailable ? bytes(summary.outputFreeBytes) : 'Unavailable',
        ],
      ]
    : []

  const pagination = (
    <div className="cv-bar cv-pagination">
      <button
        type="button"
        disabled={page <= 1}
        onClick={() => setPage((p) => Math.max(1, p - 1))}
      >
        Previous page
      </button>
      <span aria-live="polite">
        Page {page} of {pageCount}
      </span>
      <button
        type="button"
        disabled={page >= pageCount}
        onClick={() => setPage((p) => Math.min(pageCount, p + 1))}
      >
        Next page
      </button>
      <span className="cv-meta">
        {fmt(sources.length)} matching source{sources.length === 1 ? '' : 's'} · {PAGE_SIZE} per
        page
      </span>
    </div>
  )

  return (
    <div className="cv">
      <p className="cv-intro">
        Convert packages between formats on this server. Library sources stay read-only; finished
        files land in the output area.
      </p>
      {summaryError ? (
        <div className="notice" role="alert">
          Conversion summary is unavailable on this server yet.
          <button type="button" onClick={() => void loadSummary()}>
            Retry
          </button>
        </div>
      ) : !summary ? (
        <p role="status">Loading conversion summary…</p>
      ) : (
        <>
          {!summary.workspaceAvailable && (
            <div className="notice cv-banner" role="alert">
              <TriangleAlert />
              Conversion workspace unavailable. Configure the workspace mount with free space
              before converting; jobs cannot stage intermediate files without it.
            </div>
          )}
          {!summary.outputAvailable && (
            <div className="notice cv-banner" role="alert">
              <TriangleAlert />
              Conversion output area unavailable. Configure the output mount with free space
              before converting; finished files have nowhere to land without it.
            </div>
          )}
          {!summary.downloadsAvailable && (
            <div className="notice cv-banner" role="alert">
              <TriangleAlert />
              Downloads area unavailable. Conversions can still run, but original ISO imports
              need the downloads mount configured first.
            </div>
          )}
          <div className="cv-stats">
            {stats.map(([label, value]) => (
              <div key={label} className="panel cv-stat">
                <span>{label}</span>
                <b>{value}</b>
              </div>
            ))}
          </div>
        </>
      )}

      <ConversionJobs refreshKey={jobKey} onTerminal={refreshAll} onActiveChange={activeChanged} />

      <section className="panel cv-panel" aria-label="Convert sources">
        <h2>Convert</h2>
        <fieldset className="cv-routes">
          <legend>Conversion route</legend>
          {!routes.length ? (
            <p role="status">No conversion routes reported by this server yet.</p>
          ) : (
            routes.map((r) => (
              <label
                key={r.id}
                className={'cv-route' + (r.available ? '' : ' cv-route-unavailable')}
                title={r.available ? undefined : r.reason || 'Unavailable'}
              >
                <input
                  type="radio"
                  name="conversion-route"
                  value={r.id}
                  checked={routeId === r.id}
                  disabled={!r.available}
                  onChange={() => setRouteId(r.id)}
                />
                <span>
                  <b>{r.label}</b>
                  <small>
                    {formatLabel(r.sourceFormat)} → {formatLabel(r.targetFormat)}
                    {!r.available && ' · Unavailable' + (r.reason ? ': ' + r.reason : '')}
                  </small>
                  {!!r.providers?.length && (
                    <small>
                      {r.providers
                        .map(
                          (o) =>
                            providerLabel(o.provider) +
                            ': ' +
                            (o.available ? 'available' : 'unavailable') +
                            ' (' +
                            stateLabel(o.state) +
                            ')' +
                            (!o.available && o.reason ? ' - ' + o.reason : ''),
                        )
                        .join(' · ')}
                    </small>
                  )}
                </span>
              </label>
            ))
          )}
        </fieldset>
        {!!providerOptions.length && (
          <fieldset className="cv-routes">
            <legend>Conversion provider</legend>
            {providerOptions.map((option) => (
              <label
                key={option.provider}
                className={'cv-route' + (option.available ? '' : ' cv-route-unavailable')}
              >
                <input
                  type="radio"
                  name="conversion-provider"
                  value={option.provider}
                  checked={effectiveProvider === option.provider}
                  disabled={!option.available}
                  onChange={() => setProvider(option.provider)}
                />
                <span>
                  <b>{providerLabel(option.provider)}</b>{' '}
                  <span className="cv-badge">{stateLabel(option.state)}</span>
                  <small>
                    {option.available
                      ? 'Available for this route.'
                      : 'Unavailable' + (option.reason ? ': ' + option.reason : '.')}
                  </small>
                </span>
              </label>
            ))}
          </fieldset>
        )}
        {route && (route.id === 'god-to-iso' || formatLabel(route.targetFormat) === 'Reconstructed ISO') && (
          <ReconstructedIsoDisclaimer />
        )}
        <div className="cv-bar">
          <input
            type="search"
            aria-label="Search sources"
            placeholder="Search by name or Title ID"
            maxLength={128}
            value={search}
            onChange={(e) => {
              setSearch(e.target.value)
              setPage(1)
            }}
          />
          <select
            aria-label="Source format filter"
            value={format}
            onChange={(e) => {
              setFormat(e.target.value)
              setPage(1)
            }}
          >
            {formatFilters.map(([value, label]) => (
              <option key={value} value={value}>
                {label}
              </option>
            ))}
          </select>
        </div>
        <div className="cv-bar cv-selection-bar">
          <span className="cv-selected-count" aria-live="polite">
            {fmt(selected.length)} source{selected.length === 1 ? '' : 's'} selected
            {selectedOutputs.length
              ? ' · ' + fmt(selectedOutputs.length) + ' output source' + (selectedOutputs.length === 1 ? '' : 's')
              : ''}
          </span>
          <button type="button" disabled={!matchingIds.length} onClick={selectAllMatching}>
            Select all matching
          </button>
          <button
            type="button"
            disabled={!selected.length && !selectedOutputs.length}
            onClick={() => {
              setSelected([])
              setSelectedOutputs([])
            }}
          >
            Select none
          </button>
          <button type="button" disabled={!matchingIds.length} onClick={invertMatching}>
            Invert selection
          </button>
          <button
            type="button"
            className="primary"
            disabled={
              (!selected.length && !selectedOutputs.length) || !route?.available || !storageReady
            }
            onClick={() =>
              setPlanFor({ packageIds: [...selected], outputIds: [...selectedOutputs] })
            }
          >
            Convert selected
            {selected.length + selectedOutputs.length
              ? ' (' + (selected.length + selectedOutputs.length) + ')'
              : ''}
          </button>
        </div>
        <p className="cv-meta">
          Selection is kept across pages, search and filters. You will review a plan with
          estimated sizes before anything converts.
        </p>
        {selectedIncapable > 0 && (
          <p role="status">
            {fmt(selectedIncapable)} selected source{selectedIncapable === 1 ? '' : 's'} cannot use
            the chosen route and will be reported as a conflict in the plan.
          </p>
        )}
        {!storageReady && summary && (
          <p role="status">
            Converting is disabled until both the workspace and output areas are available.
          </p>
        )}
        {planFor && route && (
          <ConversionPlanDialog
            packageIds={planFor.packageIds}
            outputIds={planFor.outputIds}
            provider={effectiveProvider}
            route={route.id}
            routeLabel={route.label}
            targetFormat={route.targetFormat}
            autoVerify={summary?.settings.autoVerify ?? false}
            onClose={() => setPlanFor(undefined)}
            onStarted={() => {
              setSelected([])
              setSelectedOutputs([])
              jobStarted()
            }}
          />
        )}
        {note && <p role="status">{note}</p>}
        {!sourcesLoaded ? (
          <p role="status">Loading sources…</p>
        ) : !sources.length ? (
          <p role="status">No sources match this filter.</p>
        ) : (
          <>
            {pagination}
            <div className="cv-scroll">
              <table className="cv-table cv-sources-table">
                <thead>
                  <tr>
                    <th>
                      <input
                        type="checkbox"
                        aria-label="Select all sources matching the current search and filter"
                        checked={allMatchingSelected}
                        ref={(el) => {
                          if (el)
                            el.indeterminate = matchingSelected > 0 && !allMatchingSelected
                        }}
                        onChange={() =>
                          allMatchingSelected ? deselectMatching() : selectAllMatching()
                        }
                      />
                    </th>
                    <th>Source</th>
                    <th>Media ID</th>
                    <th>Disc</th>
                    <th>Edition</th>
                    <th>Format</th>
                    <th>Size</th>
                    <th>Available routes</th>
                  </tr>
                </thead>
                <tbody>
                  {pageSources.map((source) => (
                    <tr key={source.packageId}>
                      <td>
                        <input
                          type="checkbox"
                          aria-label={'Select ' + source.name + ' for conversion'}
                          checked={selected.includes(source.packageId)}
                          disabled={!capable(source)}
                          title={
                            capable(source)
                              ? undefined
                              : 'The chosen route cannot convert this source'
                          }
                          onChange={() =>
                            setSelected((ids) =>
                              ids.includes(source.packageId)
                                ? ids.filter((id) => id !== source.packageId)
                                : [...ids, source.packageId],
                            )
                          }
                        />
                      </td>
                      <td>
                        <b>{source.name}</b>
                        <small>
                          {source.titleId}
                          {source.kind ? ' · ' + source.kind : ''}
                        </small>
                      </td>
                      <td>{source.mediaId || 'Unknown'}</td>
                      <td>{discLabel(source.disc, source.discs)}</td>
                      <td>{source.edition || 'Unknown'}</td>
                      <td>
                        <span className="cv-badge">{formatLabel(source.format)}</span>
                      </td>
                      <td>{bytes(source.size)}</td>
                      <td>
                        {source.routes?.length
                          ? source.routes.map(routeLabel).join(', ')
                          : 'None'}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </>
        )}
      </section>

      <ConversionOutputsPanel
        refreshKey={dataKey}
        selectedIds={selectedOutputs}
        onToggle={toggleOutput}
        onConvertAgain={convertAgain}
        onConvertSelected={() => {
          setPlanFor({ packageIds: [...selected], outputIds: [...selectedOutputs] })
          document.querySelector('.cv')?.scrollIntoView({ behavior: 'smooth' })
        }}
        convertDisabled={!route?.available || !storageReady}
        onChanged={refreshAll}
      />

      <IsoAcquisition
        enabled={!!summary?.settings.isoArchiveEnabled}
        onStarted={() => {
          setJobKey((n) => n + 1)
          refreshAll()
        }}
      />

      <ConversionImports
        downloadsAvailable={summary?.downloadsAvailable ?? false}
        onImported={refreshAll}
      />

      {summary && <ConversionSettingsPanel summary={summary} onSaved={refreshAll} />}
    </div>
  )
}

// ---------------------------------------------------------------------------
// Game detail dialog section (Library.tsx): existing formats for the title,
// available targets for the focused package, a dry-run estimate, previous
// results, and the shared plan dialog.
// ---------------------------------------------------------------------------
export function ConversionDetailSection({
  titleId,
  packageId,
}: {
  titleId: string
  packageId: number
}) {
  const [summary, setSummary] = useState<ConversionSummary>()
  const [sources, setSources] = useState<ConversionSource[]>()
  const [previous, setPrevious] = useState<ConversionOutput[]>([])
  const [unavailable, setUnavailable] = useState(false)
  const [routeId, setRouteId] = useState('')
  const [provider, setProvider] = useState('')
  const [estimate, setEstimate] = useState<ConversionPlan>()
  const [estimateNote, setEstimateNote] = useState('')
  const [planOpen, setPlanOpen] = useState(false)
  const [note, setNote] = useState('')

  useEffect(() => {
    let live = true
    Promise.all([
      api<ConversionSummary>('/conversion/summary'),
      api<{ sources: ConversionSource[]; previousResults: ConversionOutput[] }>(
        '/conversion/titles/' + encodeURIComponent(titleId),
      ),
    ])
      .then(([nextSummary, title]) => {
        if (!live) return
        setSummary(nextSummary)
        setSources(title.sources || [])
        setPrevious(title.previousResults || [])
      })
      .catch(() => {
        if (live) setUnavailable(true)
      })
    return () => {
      live = false
    }
  }, [titleId])

  const focused = sources?.find((s) => s.packageId === packageId)
  const routePool = focused
    ? focused.routes || []
    : [...new Set((sources || []).flatMap((s) => s.routes || []))]
  const availableRoutes = (summary?.routes || []).filter(
    (r) => r.available && routePool.includes(r.id),
  )
  const route = availableRoutes.find((r) => r.id === routeId) || availableRoutes[0]
  const providerOptions = route?.providers || []
  const effectiveProvider = providerOptions.length
    ? providerOptions.some((o) => o.provider === provider && o.available)
      ? provider
      : providerOptions.find((o) => o.available)?.provider || ''
    : ''

  // Dry-run plan for the focused package so the estimate and destination
  // are visible before the user commits to the plan dialog.
  useEffect(() => {
    if (!route || !sources?.length) return
    let live = true
    setEstimate(undefined)
    setEstimateNote('')
    api<ConversionPlan>('/conversion/plan', {
      packageIds: [packageId],
      route: route.id,
      ...(effectiveProvider ? { provider: effectiveProvider } : {}),
    })
      .then((next) => {
        if (live) setEstimate(next)
      })
      .catch((e) => {
        if (live) setEstimateNote(errorText(e))
      })
    return () => {
      live = false
    }
  }, [packageId, route?.id, sources, effectiveProvider])

  if (unavailable)
    return (
      <section className="cv-detail" aria-label="Convert">
        <h3>Convert</h3>
        <p className="cv-meta">Conversion is unavailable on this server yet.</p>
      </section>
    )
  if (!summary || !sources)
    return (
      <section className="cv-detail" aria-label="Convert">
        <h3>Convert</h3>
        <p role="status">Loading conversion options…</p>
      </section>
    )

  const existingFormats = [
    ...new Set([
      ...sources.map((s) => formatLabel(s.format)),
      ...previous.map((o) => formatLabel(o.format)),
    ]),
  ]

  return (
    <section className="cv-detail" aria-label="Convert">
      <h3>Convert</h3>
      {!sources.length ? (
        <p className="cv-meta">No convertible packages for this title.</p>
      ) : (
        <>
          <p>
            Existing formats: {existingFormats.join(', ') || 'Unknown'} ·{' '}
            {fmt(sources.length)} source package{sources.length === 1 ? '' : 's'}
          </p>
          <ul className="cv-detail-sources">
            {sources.map((source) => (
              <li key={source.packageId}>
                <b>{source.name}</b> · {formatLabel(source.format)} ·{' '}
                {discLabel(source.disc, source.discs)}
                {source.edition ? ' · ' + source.edition : ''} · {bytes(source.size)}
                {source.packageId === packageId ? ' · this package' : ''}
              </li>
            ))}
          </ul>
          {!focused && (
            <p className="cv-meta">
              This package is not listed as a conversion source; the plan preview below confirms
              whether it can be converted.
            </p>
          )}
          {availableRoutes.length ? (
            <>
              <label>
                Convert this package to
                <select
                  aria-label="Conversion target"
                  value={route?.id || ''}
                  onChange={(e) => setRouteId(e.target.value)}
                >
                  {availableRoutes.map((r) => (
                    <option key={r.id} value={r.id}>
                      {r.label} ({formatLabel(r.targetFormat)})
                    </option>
                  ))}
                </select>
              </label>
              {!!providerOptions.length && (
                <label>
                  Conversion provider
                  <select
                    aria-label="Conversion provider"
                    value={effectiveProvider}
                    onChange={(e) => setProvider(e.target.value)}
                  >
                    {providerOptions.map((option) => (
                      <option
                        key={option.provider}
                        value={option.provider}
                        disabled={!option.available}
                      >
                        {providerLabel(option.provider)} · {stateLabel(option.state)}
                        {option.available
                          ? ''
                          : ' · unavailable' + (option.reason ? ': ' + option.reason : '')}
                      </option>
                    ))}
                  </select>
                </label>
              )}
              {estimate ? (
                <p aria-live="polite">
                  Estimated size {bytes(estimate.totalEstimatedBytes)} · destination{' '}
                  <code>{estimate.destination}</code>
                  {estimate.items[0]?.outputName
                    ? ' · output ' + estimate.items[0].outputName
                    : ''}
                  {estimate.items[0]?.conflict
                    ? ' · conflict: ' + estimate.items[0].conflict
                    : ''}
                </p>
              ) : estimateNote ? (
                <p role="status">{estimateNote}</p>
              ) : (
                <p role="status">Estimating conversion…</p>
              )}
              {route &&
                (route.id === 'god-to-iso' ||
                  formatLabel(route.targetFormat) === 'Reconstructed ISO') && (
                  <ReconstructedIsoDisclaimer />
                )}
              <div className="cv-actions">
                <button
                  type="button"
                  disabled={!summary.workspaceAvailable || !summary.outputAvailable}
                  onClick={() => setPlanOpen(true)}
                >
                  Convert
                </button>
                <a href="#conversion-workshop">Open Conversion Workshop</a>
              </div>
              {(!summary.workspaceAvailable || !summary.outputAvailable) && (
                <p role="status">
                  Converting is disabled until both the workspace and output areas are available.
                </p>
              )}
            </>
          ) : (
            <p className="cv-meta">No conversion routes are available for this package.</p>
          )}
        </>
      )}
      {!!previous.length && (
        <>
          <h4>Previous conversion results</h4>
          <ConversionOutputs outputs={previous} />
        </>
      )}
      {planOpen && route && (
        <ConversionPlanDialog
          packageIds={[packageId]}
          provider={effectiveProvider}
          route={route.id}
          routeLabel={route.label}
          targetFormat={route.targetFormat}
          autoVerify={summary.settings.autoVerify}
          onClose={() => setPlanOpen(false)}
          onStarted={() =>
            setNote('Conversion job started. Track progress in the Conversion Workshop.')
          }
        />
      )}
      {note && <p role="status">{note}</p>}
    </section>
  )
}
