import { useEffect, useRef, useState } from 'react'
import {
  ArrowDown,
  ArrowUp,
  ChevronLeft,
  ChevronRight,
  Grid2X2,
  List,
  Search,
  ShieldCheck,
  SlidersHorizontal,
  X,
} from 'lucide-react'
import { api, bytes } from './api'
import './library.css'

type Layout = 'grid' | 'table'
type Props = { kind: string; issues: boolean; view: Layout; pageSize: number; revision: number }
type Package = {
  id: number
  name: string
  kind: string
  contentType: string
  titleId: string
  mediaId: string
  contentId: string
  publisher: string
  format: string
  validation: string
  disc: number
  discs: number
  version: number
  baseVersion: number
  size: number
  modifiedAt: string
  issues: string[]
  legacyCache: boolean
  updateConfirmed: boolean
  missing: boolean
  titleHint: string
  typeHint: string
}
type Page = { items: Package[]; total: number }
type Game = {
  bases: Package[]
  related: Package[]
  updateVersions: number[]
  matches: { baseId: number; updateId: number; compatibility: string; reason: string }[]
}

const kinds: Record<string, string> = {
  games: 'Games',
  unknown: 'Unknown',
  god: 'GOD',
  iso: 'ISO',
  xex: 'XEX',
  dlc: 'DLC',
  update: 'Title updates',
  xbla: 'XBLA',
  avatar: 'Avatar items',
  other: 'Other',
}
const states = [
  'discovered',
  'structurally-valid',
  'metadata-validated',
  'duplicate-candidate',
  'incomplete',
  'invalid',
  'unsupported',
  'integrity-verified',
]
const explain: Record<string, string> = {
  'segment-count': 'GOD segment count mismatch',
  'segment-size': 'GOD data size mismatch',
  'pair-conflict': 'Header and data conflict',
  'missing-header': 'Missing GOD header',
  'missing-data': 'Missing GOD data',
  'missing-segment': 'Missing or empty segment',
  'title-conflict': 'Title ID differs from folder',
  'type-conflict': 'Content type differs from folder',
  'duplicate-candidate': 'Possible duplicate',
  unsupported: 'Unknown or unsupported format',
  'integrity-verified': 'SHA-256 matched',
}
const label = (s: string) => explain[s] || s?.replaceAll('-', ' ') || 'Unknown'
const name = (p: Package) => p.name || 'Package #' + p.id
const kindName = (p: Package) =>
  p.kind === 'update'
    ? p.updateConfirmed
      ? 'Title update'
      : 'Update candidate'
    : kinds[p.kind] || label(p.kind)
const disc = (p: Package) => (p.disc ? 'Disc ' + p.disc + (p.discs ? ' / ' + p.discs : '') : '')
const known = (id: string) => id && !/^(00000000|FFFFFFFF)$/i.test(id)

function useRead<T>(url: string, revision: number) {
  const key = revision + url
  const [state, set] = useState<{ key: string; data?: T; error?: boolean }>()
  useEffect(() => {
    if (!url) return
    let live = true
    const timer = setTimeout(
      () =>
        api<T>(url).then(
          (data: T) => {
            if (live) set({ key, data })
          },
          () => {
            if (live) set({ key, error: true })
          },
        ),
      150,
    )
    return () => {
      live = false
      clearTimeout(timer)
    }
  }, [url, key])
  return state?.key === key ? state : undefined
}

function Artwork({ item }: { item: Package }) {
  const hash = Array.from(item.titleId || String(item.id)).reduce(
    (n, c) => Math.imul(n ^ c.charCodeAt(0), 16777619) >>> 0,
    0,
  )
  const seed = Math.imul(hash ^ (hash >>> 16), 0x45d9f3b) >>> 0
  return (
    <div
      aria-hidden="true"
      className={'lib-art variant' + (seed % 3)}
      style={{
        background:
          'linear-gradient(120deg,hsl(' +
          (seed % 360) +
          ' 65% 19%),hsl(' +
          ((seed + 48) % 360) +
          ' 73% 52%))',
      }}
    >
      <i />
      <i />
      <i />
      <span>{item.format || kindName(item)}</span>
    </div>
  )
}

function Findings({ p }: { p: Package }) {
  return (
    <span className="lib-flags">
      {p.missing && <span>Missing from catalog scan</span>}
      {p.issues?.map((code) => <span key={code}>{label(code)}</span>)}
      {!p.issues?.length && !p.missing && (
        <span className="lib-neutral">{label(p.validation)}</span>
      )}
    </span>
  )
}

function Detail({ item, close, revision }: { item: Package; close: () => void; revision: number }) {
  const modal = useRef<HTMLDialogElement>(null)
  useEffect(() => {
    const node = modal.current!
    node.showModal()
    return () => node.close()
  }, [])
  const [p, select] = useState(item)
  const url =
    !item.missing && known(item.titleId) ? '/library/games/' + encodeURIComponent(item.titleId) : ''
  const game = useRead<Game>(url, revision)
  const data = game?.data
  const fields: Record<string, string | number> = {
    'Package ID': p.id,
    Kind: kindName(p),
    Format: p.format,
    Size: bytes(p.size),
    'Title ID': p.titleId,
    'Media ID': p.mediaId,
    'Content type': p.contentType,
    Disc: disc(p),
    Version: p.version,
    'Base version': p.baseVersion,
    Publisher: p.publisher,
    Modified: p.modifiedAt ? new Date(p.modifiedAt).toLocaleString() : '',
    'Content ID': p.contentId,
    Validation: label(p.validation),
  }
  const group = (title: string, items: Package[] = []) => (
    <section>
      <h3>
        {title} ({items?.length || 0})
      </h3>
      {items?.map((entry) => (
        <button
          key={entry.id}
          className="lib-related"
          aria-pressed={entry.id === p.id}
          onClick={() => {
            select(entry)
            modal.current?.scrollTo(0, 0)
          }}
        >
          <b>
            #{entry.id} · {name(entry)}
          </b>
          <small>
            {[
              kindName(entry),
              disc(entry),
              'Media ' + (entry.mediaId || 'unknown'),
              entry.version ? 'v' + entry.version : '',
              bytes(entry.size),
            ]
              .filter(Boolean)
              .join(' · ')}
          </small>
        </button>
      ))}
    </section>
  )
  const matches = data?.matches?.filter((m) => m.baseId === p.id || m.updateId === p.id)
  return (
    <dialog className="lib-detail" ref={modal} onCancel={close} aria-labelledby="lib-detail-title">
      <header>
        <h2 id="lib-detail-title">{name(p)}</h2>
        <button aria-label="Close details" onClick={close}>
          <X size={18} />
        </button>
      </header>
      <Findings p={p} />
      <h3>Scanned metadata</h3>
      <dl>
        {Object.entries(fields).map(([k, v]) => (
          <div key={k}>
            <dt>{k}</dt>
            <dd>{v || 'Unknown'}</dd>
          </div>
        ))}
      </dl>
      {(p.titleHint || p.typeHint || p.legacyCache) && (
        <p>
          Folder hints only · Title {p.titleHint || 'unknown'} · Type {p.typeHint || 'unknown'}
          {p.legacyCache ? ' · Legacy cache' : ''}
        </p>
      )}
      {p.kind === 'update' && (
        <p>
          {p.updateConfirmed
            ? 'Title update confirmed by metadata.'
            : 'Installer detected. Update identity unconfirmed.'}
        </p>
      )}
      <p>Metadata comparisons never authorize installation. No content is written or activated.</p>
      {item.missing ? (
        <p>Last known metadata only. This package is missing from the latest scan.</p>
      ) : !url ? (
        <p>Unknown Title ID. Related packages cannot be grouped safely.</p>
      ) : game?.error ? (
        <p role="alert">No current title details available.</p>
      ) : !data ? (
        <p>Loading related packages…</p>
      ) : (
        <>
          {data.updateVersions?.length > 0 && (
            <p>Confirmed update versions · {data.updateVersions.join(', ')}</p>
          )}
          {p.kind === 'update' && !matches?.length && (
            <p>Compatibility unknown. No base package is available for comparison.</p>
          )}
          {!!matches?.length && (
            <section>
              <h3>Update compatibility</h3>
              {matches.map((m) => (
                <p key={m.baseId + '-' + m.updateId}>
                  Base #{m.baseId} · Update #{m.updateId} · <b>{m.compatibility}</b> — {m.reason}
                </p>
              ))}
            </section>
          )}
          {group('Editions and discs', data.bases)}
          {group('Related packages', data.related)}
        </>
      )}
    </dialog>
  )
}

export function Library(props: Props) {
  return (
    <Browser key={[props.kind, props.issues, props.pageSize, props.view].join('/')} {...props} />
  )
}

function Browser({ kind, issues, view, pageSize, revision }: Props) {
  const initial = {
    kind: location.hash === '#library?unknown' ? 'unknown' : kind,
    search: '',
    missing: issues && location.hash.endsWith('?missing') ? 'true' : 'false',
    sort: 'name',
    desc: 'false',
    format: '',
    validation:
      issues && states.includes(location.hash.split('?')[1]) ? location.hash.split('?')[1] : '',
    contentType: '',
  }
  const [q, setQ] = useState(initial)
  const [layout, setLayout] = useState<Layout>(issues ? 'table' : view)
  const [offset, page] = useState(0)
  const [selected, select] = useState<Package>()
  const [advanced, toggle] = useState(!!initial.validation || initial.missing === 'true')
  const [retry, reload] = useState(0)
  const change = (key: keyof typeof q, value: string) => {
    setQ({ ...q, [key]: value })
    page(0)
  }
  const params = new URLSearchParams({ ...q, offset: String(offset), limit: String(pageSize) })
  for (const [key, value] of Object.entries(q)) if (!value) params.delete(key)
  const partial = !!q.contentType && q.contentType.length !== 8
  const query = useRead<Page>(
    partial ? '' : '/library' + (issues ? '/issues' : '') + '?' + params,
    revision + retry,
  )
  const total = query?.data?.total || 0
  const rows = query?.data?.items || []
  const filters = q.format || q.validation || q.contentType
  useEffect(() => {
    select(undefined)
    page(0)
  }, [revision])
  return (
    <div className="lib">
      {issues && (
        <div className="lib-note">
          <ShieldCheck size={21} />
          <div>
            <b>Read-only findings</b>
            <p>
              Review missing GOD files, count or size mismatches, metadata conflicts, unknown
              formats and possible duplicates. Choose Missing to see packages absent from the latest
              scan.
            </p>
            <p>
              SHA-256 compares file bytes against a trusted manifest. It does not check Xbox
              signatures, licenses or internal hash trees. No repairs or writes are performed.
            </p>
          </div>
        </div>
      )}
      <div className="lib-bar">
        <label className="lib-search">
          <Search size={17} />
          <input
            type="search"
            maxLength={128}
            placeholder="Search by name or Title ID"
            aria-label="Search library"
            value={q.search}
            onChange={(e) => change('search', e.target.value)}
          />
        </label>
        <select
          aria-label="Package kind"
          value={q.kind}
          onChange={(e) => change('kind', e.target.value)}
        >
          <option value="">All kinds</option>
          {Object.entries(kinds).map(([v, l]) => (
            <option key={v} value={v}>
              {l}
            </option>
          ))}
        </select>
        <select
          aria-label="Availability"
          value={q.missing}
          onChange={(e) => change('missing', e.target.value)}
        >
          <option value="false">Present</option>
          <option value="true">Missing</option>
        </select>
        <button aria-expanded={advanced} onClick={() => toggle(!advanced)}>
          <SlidersHorizontal size={16} />
          Filters{filters ? ' •' : ''}
        </button>
      </div>
      {advanced && (
        <div className="lib-bar">
          <select
            aria-label="Format"
            value={q.format}
            onChange={(e) => change('format', e.target.value)}
          >
            <option value="">All formats</option>
            {['STFS', 'SVOD', 'ISO', 'XEX', 'XBE'].map((v) => (
              <option key={v}>{v}</option>
            ))}
          </select>
          <select
            aria-label="Validation"
            value={q.validation}
            onChange={(e) => change('validation', e.target.value)}
          >
            <option value="">All validation states</option>
            {states.map((v) => (
              <option value={v} key={v}>
                {label(v)}
              </option>
            ))}
          </select>
          <input
            aria-label="Content type hex"
            placeholder="Content type (8 hex digits)"
            maxLength={8}
            value={q.contentType}
            onChange={(e) =>
              change('contentType', e.target.value.replace(/[^\da-f]/gi, '').toUpperCase())
            }
          />
          <button
            onClick={() => {
              setQ(initial)
              page(0)
            }}
          >
            Reset
          </button>
        </div>
      )}
      <div className="lib-bar lib-order">
        <strong aria-live="polite">
          {query?.data ? total.toLocaleString() + ' package' + (total === 1 ? '' : 's') : ''}
        </strong>
        <select
          aria-label="Sort packages"
          value={q.sort}
          onChange={(e) => change('sort', e.target.value)}
        >
          {Object.entries({
            name: 'Name',
            size: 'Size',
            title_id: 'Title ID',
            kind: 'Kind',
            validation: 'Validation',
            id: 'Package ID',
          }).map(([v, l]) => (
            <option key={v} value={v}>
              {l}
            </option>
          ))}
        </select>
        <button
          aria-label="Descending order"
          aria-pressed={q.desc === 'true'}
          onClick={() => change('desc', q.desc === 'true' ? 'false' : 'true')}
        >
          {q.desc === 'true' ? <ArrowDown size={16} /> : <ArrowUp size={16} />}
        </button>
        <button
          aria-label="Grid view"
          aria-pressed={layout === 'grid'}
          onClick={() => setLayout('grid')}
        >
          <Grid2X2 size={16} />
        </button>
        <button
          aria-label="Table view"
          aria-pressed={layout === 'table'}
          onClick={() => setLayout('table')}
        >
          <List size={16} />
        </button>
      </div>
      {partial ? (
        <p>Enter all eight hexadecimal digits of the content type.</p>
      ) : !query ? (
        <p role="status">Loading packages…</p>
      ) : query.error ? (
        <div role="alert">
          Could not load packages. Check the filters.{' '}
          <button onClick={() => reload(retry + 1)}>Retry</button>
        </div>
      ) : !rows.length ? (
        <div className="lib-empty">
          {issues ? 'No matching findings' : 'No matching packages'}
          <p>Check your filters or run a library scan.</p>
        </div>
      ) : (
        <div className={'lib-' + layout}>
          {layout === 'table' && (
            <div className="lib-columns" aria-hidden="true">
              <span>Package</span>
              <span>Kind</span>
              <span>Title ID</span>
              <span>Size</span>
              <span>Findings</span>
            </div>
          )}
          {rows.map((p) => (
            <button className="lib-item" key={p.id} onClick={() => select(p)}>
              {layout === 'grid' && <Artwork item={p} />}
              <span className="lib-name">
                <b>{name(p)}</b>
                {disc(p) && <small>{disc(p)}</small>}
              </span>
              <span>{kindName(p)}</span>
              <code>{p.titleId || 'Unknown'}</code>
              <span>{bytes(p.size)}</span>
              <Findings p={p} />
            </button>
          ))}
        </div>
      )}
      {(total > pageSize || offset > 0) && (
        <div className="lib-pages">
          <button
            aria-label="Previous page"
            disabled={!offset}
            onClick={() => page(Math.max(0, offset - pageSize))}
          >
            <ChevronLeft size={16} />
          </button>
          Page {offset / pageSize + 1} of {Math.ceil(total / pageSize)}
          <button
            aria-label="Next page"
            disabled={offset + pageSize >= total}
            onClick={() => page(offset + pageSize)}
          >
            <ChevronRight size={16} />
          </button>
        </div>
      )}
      {selected && <Detail item={selected} close={() => select(undefined)} revision={revision} />}
    </div>
  )
}
