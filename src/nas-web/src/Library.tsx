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
import { ArtworkJobsPanel } from './ArtworkJobs'
import { TitleUpdateDetailSection } from './TitleUpdates'
import { ConversionDetailSection } from './Conversion'
import './library.css'

type Layout = 'grid' | 'table'
type Props = { kind: string; issues: boolean; view: Layout; pageSize: number; revision: number }
type Package = {
  id: number
  name: string
  originalName: string
  canonicalTitle?: string
  userTitle?: string
  metadataProvider?: string
  coverArtworkId?: number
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
export type ArtworkEntry = {
  id: number
  kind: string
  provider: string
  contentType: string
  size: number
  width: number
  height: number
  selected: boolean
  url: string
}
export type Group = {
  key: string
  titleId: string
  name: string
  originalName: string
  canonicalTitle?: string
  userTitle?: string
  edition?: string
  region?: string
  publisher?: string
  ambiguous: boolean
  ambiguity: string[]
  discCount: number
  totalDiscs: number
  missingDiscs: number[]
  incomplete: boolean
  size: number
  formats: string[]
  kinds: string[]
  dlcCount: number
  titleUpdateCount: number
  relatedCount: number
  relatedShared: boolean
  coverArtworkId?: number
  backgroundArtworkId?: number
  discs: Package[]
}
type GroupPage = { items: Group[]; total: number }
type Game = {
  titleId: string
  name: string
  originalName: string
  canonicalTitle?: string
  userTitle?: string
  description?: string
  publisher?: string
  developer?: string
  releaseDate?: string
  region?: string
  edition?: string
  metadataProvider?: string
  bases: Package[]
  related: Package[]
  updateVersions: number[]
  matches: { baseId: number; updateId: number; compatibility: string; reason: string }[]
  editions: Group[]
  artwork: ArtworkEntry[]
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
const collections: Record<string, string> = {
  all: 'All collections',
  god: 'GOD',
  iso: 'ISO',
  xex: 'XEX',
  xbla: 'XBLA',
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
  // Keep the previous page visible while refetching (e.g. artwork job
  // progress) so cards update in place instead of flashing a loader.
  return state?.key === key ? state : state?.data ? { key, data: state.data } : undefined
}

export const artworkUrl = (id?: number) => (id ? '/api/v1/library/artwork/' + id : '')

function Artwork({ item }: { item: Package }) {
  const [failed, setFailed] = useState(false)
  if (item.coverArtworkId && !failed)
    return (
      <div className="lib-art lib-art-img">
        <img
          src={artworkUrl(item.coverArtworkId)}
          alt=""
          loading="lazy"
          onError={() => setFailed(true)}
        />
      </div>
    )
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

function GroupArtwork({ group }: { group: Group }) {
  const first = group.discs[0]
  if (!first)
    return group.coverArtworkId ? (
      <div className="lib-art lib-art-img">
        <img src={artworkUrl(group.coverArtworkId)} alt="" loading="lazy" />
      </div>
    ) : null
  return <Artwork item={{ ...first, coverArtworkId: group.coverArtworkId }} />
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
  const [localRev, bump] = useState(0)
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)
  const url =
    !item.missing && known(item.titleId) ? '/library/games/' + encodeURIComponent(item.titleId) : ''
  const game = useRead<Game>(url, revision + localRev)
  const act = async (fn: () => Promise<string | void>, done: string) => {
    setBusy(true)
    setNote('')
    try {
      setNote((await fn()) || done)
      bump(localRev + 1)
    } catch (e) {
      setNote(e instanceof Error ? e.message : 'Request failed.')
    } finally {
      setBusy(false)
    }
  }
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
    'Raw package version': p.version,
    'Raw base version': p.baseVersion,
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
      {data && (
        <div className="lib-hero">
          {data.artwork?.find((a) => a.kind === 'background' && a.selected) && (
            <img
              className="lib-hero-bg"
              src={data.artwork.find((a) => a.kind === 'background' && a.selected)!.url}
              alt=""
            />
          )}
          {data.artwork?.find((a) => a.kind === 'cover' && a.selected) && (
            <img
              className="lib-hero-cover"
              src={data.artwork.find((a) => a.kind === 'cover' && a.selected)!.url}
              alt={'Cover art for ' + data.name}
            />
          )}
          <div>
            {data.canonicalTitle && data.canonicalTitle !== data.name && (
              <p>Canonical title · {data.canonicalTitle}</p>
            )}
            {data.originalName && data.originalName !== data.name && (
              <p>Package name · {data.originalName}</p>
            )}
            {data.description && <p>{data.description}</p>}
            <p>
              {[
                data.publisher,
                data.developer && data.developer !== data.publisher ? data.developer : '',
                data.releaseDate,
                data.region,
                data.edition,
                data.metadataProvider ? 'Metadata via ' + data.metadataProvider : '',
              ]
                .filter(Boolean)
                .join(' · ')}
            </p>
          </div>
        </div>
      )}
      <form
        className="lib-edit-name"
        onSubmit={(e) => {
          e.preventDefault()
          const value = String(new FormData(e.currentTarget).get('userTitle') || '')
          const target = known(item.titleId)
            ? '/library/titles/' + encodeURIComponent(item.titleId) + '/metadata'
            : '/library/packages/' + p.id + '/metadata'
          void act(() => api(target, { userTitle: value }), 'Display name saved. Source metadata unchanged.')
        }}
      >
        <label>
          Display name correction
          <input
            name="userTitle"
            maxLength={256}
            placeholder={data?.canonicalTitle || data?.originalName || p.originalName || p.name}
            defaultValue={data?.userTitle || ''}
            key={data?.userTitle || ''}
          />
        </label>
        <button disabled={busy}>Save name</button>
      </form>
      {known(item.titleId) && !item.missing && (
        <div className="lib-art-actions">
          <button
            disabled={busy}
            onClick={() =>
              void act(async () => {
                const res = await api<{ results: { provider: string; ok: boolean; error?: string; artworkStored: number }[] }>(
                  '/library/titles/' + encodeURIComponent(item.titleId) + '/artwork/refresh',
                  {},
                )
                const summary = res.results
                  .map(
                    (r) =>
                      r.provider +
                      ': ' +
                      (r.ok
                        ? r.artworkStored
                          ? r.artworkStored + ' artwork stored'
                          : 'metadata retrieved, no artwork stored'
                        : r.error || 'failed'),
                  )
                  .join(' · ')
                if (!res.results.some((r) => r.ok))
                  throw new Error(summary || 'No provider returned metadata.')
                return res.results.every((r) => r.ok)
                  ? 'Metadata refreshed. ' + summary
                  : 'Partially refreshed — some providers failed, so this is not a complete success. ' +
                      summary
              }, 'Metadata refreshed.')
            }
          >
            Refresh metadata & artwork
          </button>
          <label className="lib-import">
            Import cover
            <input
              type="file"
              accept="image/png,image/jpeg,image/webp"
              disabled={busy}
              onChange={(e) => {
                const file = e.currentTarget.files?.[0]
                if (!file) return
                void act(async () => {
                  const bytes = new Uint8Array(await file.arrayBuffer())
                  let binary = ''
                  for (let i = 0; i < bytes.length; i += 32768)
                    binary += String.fromCharCode(...bytes.subarray(i, i + 32768))
                  await api('/library/titles/' + encodeURIComponent(item.titleId) + '/artwork/import', {
                    kind: 'cover',
                    dataBase64: btoa(binary),
                  })
                }, 'Cover imported.')
                e.currentTarget.value = ''
              }}
            />
          </label>
          {!!data?.artwork?.length && (
            <button
              disabled={busy}
              onClick={() =>
                void act(
                  () => api('/library/titles/' + encodeURIComponent(item.titleId) + '/artwork/invalidate', { kind: '' }),
                  'Cached artwork cleared.',
                )
              }
            >
              Clear cached artwork
            </button>
          )}
        </div>
      )}
      {!!data?.artwork?.length && (
        <section>
          <h3>Artwork</h3>
          <div className="lib-art-thumbs">
            {data.artwork.map((a) => (
              <button
                key={a.id}
                aria-pressed={a.selected}
                disabled={busy}
                title={a.kind + ' via ' + a.provider + ' · ' + a.width + '×' + a.height}
                onClick={() =>
                  void act(
                    () =>
                      api('/library/titles/' + encodeURIComponent(item.titleId) + '/artwork/select', {
                        artworkId: a.id,
                      }),
                    'Artwork selection saved.',
                  )
                }
              >
                <img src={a.url} alt={a.kind + ' artwork via ' + a.provider} loading="lazy" />
                <small>
                  {a.kind} · {a.provider}
                  {a.selected ? ' · selected' : ''}
                </small>
              </button>
            ))}
          </div>
        </section>
      )}
      {note && <p role="status">{note}</p>}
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
          <TitleUpdateDetailSection titleId={item.titleId} />
          <ConversionDetailSection key={p.id} titleId={item.titleId} packageId={p.id} />
          {data.editions?.length ? (
            <section>
              <h3>Editions and discs ({data.editions.length})</h3>
              {data.editions.map((edition) => (
                <div key={edition.key} className="lib-edition">
                  <p>
                    <b>{edition.name}</b>
                    {edition.edition ? ' · ' + edition.edition : ''} · {edition.discCount}
                    {edition.totalDiscs ? ' / ' + edition.totalDiscs : ''} disc
                    {edition.discCount === 1 ? '' : 's'} · {bytes(edition.size)} ·{' '}
                    {edition.formats.join(', ')}
                    {edition.dlcCount ? ' · ' + edition.dlcCount + ' DLC' : ''}
                    {edition.titleUpdateCount ? ' · ' + edition.titleUpdateCount + ' title updates' : ''}
                  </p>
                  {edition.incomplete && (
                    <p role="alert">
                      Incomplete disc set · missing disc {edition.missingDiscs.join(', ')}
                    </p>
                  )}
                  {edition.ambiguity.map((reason) => (
                    <p key={reason}>Ambiguous edition · {reason}</p>
                  ))}
                  {edition.discs.map((entry) => (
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
                          entry.format,
                          bytes(entry.size),
                          entry.validation,
                        ]
                          .filter(Boolean)
                          .join(' · ')}
                      </small>
                    </button>
                  ))}
                </div>
              ))}
            </section>
          ) : (
            group('Editions and discs', data.bases)
          )}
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
  const [mode, setMode] = useState<'games' | 'packages'>(
    !issues && (kind === '' || kind === 'games') ? 'games' : 'packages',
  )
  const [layout, setLayout] = useState<Layout>(issues ? 'table' : view)
  const [offset, page] = useState(0)
  const [selected, select] = useState<Package>()
  const [advanced, toggle] = useState(!!initial.validation || initial.missing === 'true')
  const [retry, reload] = useState(0)
  const [collection, setCollection] = useState(kind in collections ? kind : 'all')
  const [selecting, setSelecting] = useState(false)
  const [selectedIds, setSelectedIds] = useState<string[]>([])
  const toggleSelected = (titleId: string) =>
    setSelectedIds((ids) =>
      ids.includes(titleId) ? ids.filter((id) => id !== titleId) : [...ids, titleId],
    )
  const change = (key: keyof typeof q, value: string) => {
    setQ({ ...q, [key]: value })
    page(0)
  }
  const params = new URLSearchParams({ ...q, offset: String(offset), limit: String(pageSize) })
  for (const [key, value] of Object.entries(q)) if (!value) params.delete(key)
  const partial = !!q.contentType && q.contentType.length !== 8
  const query = useRead<Page>(
    partial || mode === 'games' ? '' : '/library' + (issues ? '/issues' : '') + '?' + params,
    revision + retry,
  )
  const groupParams = new URLSearchParams({
    collection,
    search: q.search,
    sort: ['name', 'size', 'discs'].includes(q.sort) ? q.sort : 'name',
    desc: q.desc,
    offset: String(offset),
    limit: String(pageSize),
  })
  if (!q.search) groupParams.delete('search')
  const groupQuery = useRead<GroupPage>(
    mode === 'games' ? '/library/games?' + groupParams : '',
    revision + retry,
  )
  const active = mode === 'games' ? groupQuery : query
  const total = active?.data?.total || 0
  const rows = query?.data?.items || []
  const groups = groupQuery?.data?.items || []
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
      {!issues && (
        <div className="lib-bar lib-mode" role="group" aria-label="Library presentation">
          <button
            aria-pressed={mode === 'games'}
            onClick={() => {
              setMode('games')
              page(0)
            }}
          >
            Games
          </button>
          <button
            aria-pressed={mode === 'packages'}
            onClick={() => {
              setMode('packages')
              page(0)
            }}
          >
            Packages
          </button>
          <span>
            {mode === 'games'
              ? 'Grouped titles with one card per edition. Physical packages stay separate.'
              : 'Individual physical package records.'}
          </span>
        </div>
      )}
      {!issues && (
        <ArtworkJobsPanel
          selectedTitleIds={selectedIds}
          onProgress={() => reload((n) => n + 1)}
        />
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
        {mode === 'games' && !issues && (
          <>
            <select
              aria-label="Collection"
              value={collection}
              onChange={(e) => {
                setCollection(e.target.value)
                change('kind', e.target.value === 'all' ? '' : e.target.value)
              }}
            >
              {Object.entries(collections).map(([v, l]) => (
                <option key={v} value={v}>
                  {l}
                </option>
              ))}
            </select>
            <button
              aria-pressed={selecting}
              onClick={() => setSelecting(!selecting)}
              title="Select titles for a force-refresh artwork job"
            >
              Select titles{selectedIds.length ? ' (' + selectedIds.length + ')' : ''}
            </button>
            {!!selectedIds.length && (
              <button onClick={() => setSelectedIds([])}>Clear selection</button>
            )}
          </>
        )}
        {mode === 'packages' && (
          <>
        <select
          aria-label="Package kind"
          value={q.kind}
          onChange={(e) => {
            change('kind', e.target.value)
            if (e.target.value in collections) setCollection(e.target.value)
            else if (!e.target.value) setCollection('all')
          }}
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
          </>
        )}
      </div>
      {advanced && mode === 'packages' && (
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
          {active?.data
            ? total.toLocaleString() +
              (mode === 'games' ? ' game' : ' package') +
              (total === 1 ? '' : 's')
            : ''}
        </strong>
        <select
          aria-label="Sort packages"
          value={q.sort}
          onChange={(e) => change('sort', e.target.value)}
        >
          {Object.entries(
            mode === 'games'
              ? { name: 'Name', size: 'Size', discs: 'Discs' }
              : {
                  name: 'Name',
                  size: 'Size',
                  title_id: 'Title ID',
                  kind: 'Kind',
                  validation: 'Validation',
                  id: 'Package ID',
                },
          ).map(([v, l]) => (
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
      {partial && mode === 'packages' ? (
        <p>Enter all eight hexadecimal digits of the content type.</p>
      ) : !active ? (
        <p role="status">Loading {mode === 'games' ? 'games' : 'packages'}…</p>
      ) : active.error ? (
        <div role="alert">
          Could not load {mode === 'games' ? 'games' : 'packages'}. Check the filters.{' '}
          <button onClick={() => reload(retry + 1)}>Retry</button>
        </div>
      ) : mode === 'games' && !groups.length ? (
        <div className="lib-empty">
          No matching games
          <p>Grouped games need a known Title ID. Check Packages for unidentified content.</p>
        </div>
      ) : mode === 'packages' && !rows.length ? (
        <div className="lib-empty">
          {issues ? 'No matching findings' : 'No matching packages'}
          <p>Check your filters or run a library scan.</p>
        </div>
      ) : mode === 'games' ? (
        <div className={'lib-' + layout}>
          {layout === 'table' && (
            <div className="lib-columns" aria-hidden="true">
              <span>Game</span>
              <span>Edition</span>
              <span>Title ID</span>
              <span>Size</span>
              <span>Contents</span>
            </div>
          )}
          {groups.map((g) => (
            <button
              className={'lib-item' + (selectedIds.includes(g.titleId) ? ' lib-selected' : '')}
              key={g.titleId + '/' + g.key}
              aria-pressed={selecting ? selectedIds.includes(g.titleId) : undefined}
              aria-label={
                selecting
                  ? (selectedIds.includes(g.titleId) ? 'Deselect ' : 'Select ') + g.name
                  : undefined
              }
              onClick={() =>
                selecting ? toggleSelected(g.titleId) : g.discs[0] && select(g.discs[0])
              }
            >
              {layout === 'grid' && <GroupArtwork group={g} />}
              <span className="lib-name">
                <b>{g.name}</b>
                <small>
                  {[
                    g.discCount + (g.totalDiscs ? ' / ' + g.totalDiscs : '') + ' disc' + (g.discCount === 1 ? '' : 's'),
                    g.formats.join(', '),
                    g.dlcCount ? g.dlcCount + ' DLC' : '',
                    g.titleUpdateCount ? g.titleUpdateCount + ' title updates' : '',
                  ]
                    .filter(Boolean)
                    .join(' · ')}
                </small>
              </span>
              <span>{g.edition || g.kinds.join(', ')}</span>
              <code>{g.titleId}</code>
              <span>{bytes(g.size)}</span>
              <span className="lib-flags">
                {selectedIds.includes(g.titleId) && (
                  <span className="lib-selected-flag">Selected for refresh</span>
                )}
                {g.incomplete && <span>Incomplete · missing disc {g.missingDiscs.join(', ')}</span>}
                {g.ambiguous && <span>Ambiguous edition</span>}
                {!g.incomplete && !g.ambiguous && <span className="lib-neutral">Grouped</span>}
              </span>
            </button>
          ))}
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
