import { useEffect, useState, type FormEvent } from 'react'
import {
  Cable,
  FolderSearch,
  HardDrive,
  ShieldCheck,
  Unplug,
  FileSearch,
  ChevronRight,
} from 'lucide-react'
import { api, bytes, when } from './api'
import './xbox.css'

const pages = {
  connection: 'Connection',
  games: 'Installed Games',
  dlc: 'Installed DLC',
  updates: 'Installed Title Updates',
  storage: 'Storage',
  compare: 'Library Comparison',
  preview: 'Installation Preview',
}
const labels = {
  installed: 'Installed',
  available: 'Available on NAS',
  missing: 'Missing on console',
  partial: 'Partially installed',
  conflict: 'Potentially conflicting',
  unknown: 'Unknown',
}
type Package = {
  id: number
  name: string
  kind: string
  titleId: string
  mediaId: string
  disc: number
  discs: number
  size: number
  status: keyof typeof labels
  drive: string
  validation: string
}
type Drive = { name: string; freeBytes?: number | null }
type Item = {
  drive: string
  kind: string
  titleId: string
  mediaId: string
  contentType: string
  contentId: string
  size: number
  partial: boolean
}
type ConsoleState = {
  enabled: boolean
  configured: boolean
  endpoint: string
  status: string
  observed?: string
  inventory?: { drives: Drive[]; items: Item[] }
  comparison?: Package[]
}
type Plan = {
  console: string
  drive: string
  totalBytes: number
  freeBytes: number | null
  warnings: string[]
  blockers: string[]
  items: (Package & {
    destination: string
    dataDirectory?: string
    compatibility: string
    reason: string
  })[]
}
const capacity = (n?: number | null) => (n == null ? 'Free space unknown' : bytes(n) + ' free')
const message = (e: unknown) => (e instanceof Error ? e.message : 'Console request failed.')

export function Xbox({ route }: { route: string }) {
  const [state, set] = useState<ConsoleState>(),
    [error, fail] = useState(''),
    [busy, wait] = useState(true)
  const section = route.split('?')[1]
  const page = Object.keys(pages).includes(section) ? (section as keyof typeof pages) : 'connection'
  useEffect(() => {
    let current = true
    wait(true)
    api<ConsoleState>('/xbox')
      .then((s) => {
        if (current) set(s)
      })
      .catch((e) => {
        if (current) fail(message(e))
      })
      .finally(() => {
        if (current) wait(false)
      })
    return () => {
      current = false
    }
  }, [])
  async function request(action: string, body: object = {}) {
    wait(true)
    fail('')
    try {
      set(await api<ConsoleState>('/xbox/' + action, body))
    } catch (e) {
      fail(message(e))
      try {
        set(await api<ConsoleState>('/xbox'))
      } catch {
        set(undefined)
      }
    } finally {
      wait(false)
    }
  }
  function configure(e: FormEvent<HTMLFormElement>) {
    e.preventDefault()
    const body = Object.fromEntries(new FormData(e.currentTarget))
    e.currentTarget.reset()
    void request('configure', body)
  }
  const drives = state?.inventory?.drives ?? [],
    items = state?.inventory?.items ?? []
  const active = state?.status === 'connected'
  return (
    <div className="xbox">
      <section className="panel xbox-header">
        <div className="xbox-line">
          <span className="tile">
            <Cable />
          </span>
          <div>
            <h2>{state?.endpoint || 'Console access'}</h2>
            <p>
              Read-only FTP ·{' '}
              {state?.observed ? 'Snapshot ' + when(state.observed) : 'Manual checks only'}
            </p>
          </div>
          <span
            className={
              'badge ' + (active ? 'completed' : state?.status === 'failed' ? 'failed' : '')
            }
            role="status"
          >
            {busy ? 'Checking…' : active ? 'Last check passed' : state?.status || 'Unavailable'}
          </span>
          {state?.enabled && state.configured && (
            <>
              <button disabled={busy} onClick={() => request('test')}>
                <Cable />
                Test connection
              </button>
              <button disabled={busy} className="primary" onClick={() => request('inventory')}>
                <FolderSearch />
                Read inventory
              </button>
            </>
          )}
        </div>
        <div className="xbox-links" role="navigation" aria-label="Xbox 360">
          {Object.entries(pages).map(([k, v]) => (
            <a key={k} href={'#xbox?' + k} aria-current={k === page ? 'page' : undefined}>
              {v}
            </a>
          ))}
        </div>
      </section>
      {error && <p role="alert">{error}</p>}
      {!state ? (
        !busy && <button onClick={() => location.reload()}>Retry</button>
      ) : !state.enabled ? (
        <section className="panel">
          <h2>Console access disabled</h2>
          <p>
            Configure a trusted console address and FTP ports at server startup to enable read-only
            access.
          </p>
        </section>
      ) : page === 'connection' ? (
        <div className="prefs">
          <section className="panel">
            <h2>Console credentials</h2>
            <p>
              FTP sends credentials in clear text. Use a dedicated account on an isolated network.
              Saving credentials does not contact the console.
            </p>
            <form onSubmit={configure} autoComplete="off">
              <label>
                FTP username
                <input name="username" required autoComplete="off" />
              </label>
              <label>
                FTP password
                <input name="password" type="password" required autoComplete="new-password" />
              </label>
              <button className="primary" disabled={busy}>
                {state.configured ? 'Replace credentials' : 'Save credentials'}
              </button>
              {state.configured && (
                <button
                  type="button"
                  disabled={busy}
                  onClick={() => {
                    if (confirm('Remove saved credentials and clear the inventory?'))
                      void request('remove')
                  }}
                >
                  <Unplug />
                  Remove configuration
                </button>
              )}
            </form>
          </section>
          <section className="panel">
            <h2>Read-only access</h2>
            <p>
              The NAS operator controls the permitted destination. Test the connection or read
              directory listings when the console is ready. No automatic discovery or file transfers
              occur.
            </p>
            {state.inventory && (
              <a href="#xbox?compare" className="xbox-line">
                {drives.length} drives · {items.length} entries <ChevronRight />
              </a>
            )}
          </section>
        </div>
      ) : !state.inventory ? (
        <section className="panel">
          <h2>No inventory yet</h2>
          <p>
            {state.configured
              ? 'Choose Read inventory to check your console.'
              : 'Open Connection to save console credentials first.'}
          </p>
        </section>
      ) : page === 'compare' || page === 'preview' ? (
        <Comparison
          key={page + state.observed + busy}
          rows={state.comparison ?? []}
          drives={drives}
          preview={page === 'preview'}
          busy={busy}
        />
      ) : (
        <section className="panel">
          <h2>{pages[page]}</h2>
          <p>Last directory snapshot. Folder names and sizes cannot confirm package identity.</p>
          {page === 'storage' &&
            drives.map((d) => (
              <div key={d.name} className="xbox-row">
                <HardDrive />
                <strong>{d.name}</strong>
                <span>{capacity(d.freeBytes)}</span>
                <span>{items.filter((i) => i.drive === d.name).length} entries</span>
              </div>
            ))}
          <Listing
            key={page}
            items={items.filter(
              (i) =>
                page === 'storage' ||
                (page === 'games'
                  ? ['god', 'xex', 'xbla'].includes(i.kind)
                  : i.kind === (page === 'updates' ? 'update' : 'dlc')),
            )}
          />
        </section>
      )}
    </div>
  )
}

function Listing({ items }: { items: Item[] }) {
  const [limit, show] = useState(25)
  return (
    <>
      {items.slice(0, limit).map((i, n) => (
        <div className="xbox-row" key={n}>
          <span className="badge">{i.kind.toUpperCase()}</span>
          <div>
            <strong>{i.titleId ? 'Title hint · ' + i.titleId : 'No title hint'}</strong>
            <p>
              {i.drive} · {i.contentType || 'Unknown type'} {i.mediaId} {i.contentId}
            </p>
          </div>
          <span>{i.size > 0 ? bytes(i.size) : 'Size unknown'}</span>
          <span className={'badge ' + (i.partial ? 'failed' : '')}>
            {i.partial ? 'Partial' : 'Unverified'}
          </span>
        </div>
      ))}
      {!items.length && <p className="empty">No matching entries found.</p>}
      {items.length > limit && <button onClick={() => show(limit + 25)}>Show more</button>}
    </>
  )
}

function Identity({ p }: { p: Package }) {
  return (
    <div className="xbox-id">
      <strong>{p.name || 'Unnamed package'}</strong>
      <p>
        #{p.id} · {p.kind.toUpperCase()} · {p.titleId || 'Unknown title'}
        {p.mediaId && ' · Media ' + p.mediaId}
        {!!p.disc && ' · Disc ' + p.disc + (p.discs ? ' of ' + p.discs : '')}
      </p>
    </div>
  )
}
function Comparison({
  rows,
  drives,
  preview,
  busy,
}: {
  rows: Package[]
  drives: Drive[]
  preview: boolean
  busy: boolean
}) {
  const [search, find] = useState(''),
    [status, filter] = useState(''),
    [limit, show] = useState(25)
  const [selected, select] = useState<number[]>([]),
    [drive, choose] = useState(''),
    [pending, wait] = useState(false),
    [error, fail] = useState(''),
    [plan, set] = useState<Plan>()
  const filtered = rows.filter(
    (p) =>
      (!status || p.status === status) &&
      [p.titleId, p.mediaId, p.name, p.kind].some((s) =>
        s?.toLowerCase().includes(search.trim().toLowerCase()),
      ),
  )
  async function previewPlan() {
    wait(true)
    fail('')
    try {
      set(await api<Plan>('/xbox/plan', { drive, packageIds: selected }))
    } catch (e) {
      fail(message(e))
    } finally {
      wait(false)
    }
  }
  if (plan)
    return (
      <section className="panel">
        <header>
          <h2>Installation preview</h2>
          <button onClick={() => set(undefined)}>Edit selection</button>
        </header>
        <p>
          {plan.console} · {plan.drive} · {plan.items.length} packages · {bytes(plan.totalBytes)} ·{' '}
          {capacity(plan.freeBytes)}
        </p>
        <div className="xbox-line">
          <ShieldCheck />
          Dry run only. No changes or transfers are authorized.
        </div>
        {(plan.blockers ?? []).map((s, i) => (
          <p key={i} role="alert">
            Blocked · {s}
          </p>
        ))}
        {(plan.warnings ?? []).map((s, i) => (
          <p key={i}>Warning · {s}</p>
        ))}
        {plan.items.map((p) => (
          <div key={p.id} className="xbox-plan">
            <div className="xbox-line">
              <Identity p={p} />
              <span>{bytes(p.size)}</span>
              <span className="badge">{p.validation}</span>
              <span className="badge">{labels[p.status]}</span>
            </div>
            <code>{p.destination}</code>
            {p.dataDirectory && (
              <p>
                <code>{p.dataDirectory}</code>
              </p>
            )}
            {p.kind === 'update' && (
              <p>
                Compatibility · {p.compatibility || 'Unknown'} ·{' '}
                {p.reason || 'Insufficient evidence'}
              </p>
            )}
          </div>
        ))}
      </section>
    )
  return (
    <section className="panel">
      <header>
        <h2>{preview ? 'Installation Preview' : 'Library Comparison'}</h2>
        {!preview && (
          <a href="#xbox?preview">
            Preview <ChevronRight />
          </a>
        )}
      </header>
      <p>
        {preview
          ? 'Select up to 64 validated packages. ISO and XEX previews are unavailable. No files will be transferred.'
          : 'Last console snapshot compared with NAS packages. Directory hints alone cannot confirm an installation.'}
      </p>
      {preview && (
        <div className="xbox-line">
          <select
            aria-label="Destination drive"
            disabled={pending}
            value={drive}
            onChange={(e) => choose(e.target.value)}
          >
            <option value="">Destination drive</option>
            {drives.map((d) => (
              <option key={d.name} value={d.name}>
                {d.name} · {capacity(d.freeBytes)}
              </option>
            ))}
          </select>
          <span>{selected.length} selected</span>
          <button
            className="primary"
            disabled={busy || pending || !drive || !selected.length}
            onClick={previewPlan}
          >
            <FileSearch />
            {pending ? 'Checking…' : 'Build preview'}
          </button>
        </div>
      )}
      {error && <p role="alert">{error}</p>}
      <div className="xbox-line">
        <input
          type="search"
          placeholder="Search by title, kind or Media ID"
          aria-label="Search packages"
          value={search}
          onChange={(e) => {
            find(e.target.value)
            show(25)
          }}
        />
        <select
          aria-label="Comparison status"
          value={status}
          onChange={(e) => {
            filter(e.target.value)
            show(25)
          }}
        >
          <option value="">All statuses</option>
          {Object.entries(labels).map(([s, text]) => (
            <option key={s} value={s}>
              {text}
            </option>
          ))}
        </select>
        <span>{filtered.length} results</span>
      </div>
      {filtered.slice(0, limit).map((p) => {
        const chosen = selected.includes(p.id)
        const eligible =
          !!p.titleId &&
          ['metadata-validated', 'duplicate-candidate'].includes(p.validation) &&
          !['iso', 'xex', 'unknown'].includes(p.kind)
        return (
          <div key={p.id} className="xbox-row">
            {preview && (
              <input
                type="checkbox"
                aria-label={'Select ' + p.name + ' #' + p.id}
                disabled={pending || !eligible || (!chosen && selected.length >= 64)}
                checked={chosen}
                onChange={() =>
                  select(chosen ? selected.filter((i) => i !== p.id) : [...selected, p.id])
                }
              />
            )}
            <Identity p={p} />
            <span>{bytes(p.size)}</span>
            <span>{preview ? p.validation : p.drive}</span>
            <span
              className={
                'badge ' +
                (['conflict', 'partial'].includes(p.status)
                  ? 'failed'
                  : ['installed', 'available'].includes(p.status)
                    ? 'completed'
                    : '')
              }
            >
              {labels[p.status] || 'Unknown'}
            </span>
          </div>
        )
      })}
      {!filtered.length && <p className="empty">No matching NAS packages.</p>}
      {filtered.length > limit && <button onClick={() => show(limit + 25)}>Show more</button>}
    </section>
  )
}
