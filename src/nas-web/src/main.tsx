import { useEffect, useRef, useState, type FormEvent, type ReactNode } from 'react'
import { createRoot } from 'react-dom/client'
import {
  LayoutDashboard,
  HardDrive,
  Gamepad2,
  Layers,
  Box,
  Disc3,
  FolderOpen,
  Joystick,
  Puzzle,
  CloudOff,
  FileUp,
  Shirt,
  Shapes,
  ShieldCheck,
  History,
  ScrollText,
  Settings,
  PanelLeft,
  ChevronRight,
  ArrowRight,
  LogOut,
  ScanLine,
  RefreshCw,
  Repeat,
  X,
  Copy,
  TriangleAlert,
  FileQuestion,
  FileX2,
  Clock3,
  LockKeyhole,
  ChevronDown,
  CheckCircle2,
  Database,
  Activity,
  ListTodo,
  Sun,
  Moon,
  type LucideIcon,
} from 'lucide-react'
import { Library } from './Library'
import { TitleUpdatesPage, TitleUpdateSummaryPanel } from './TitleUpdates'
import { ConversionPage } from './Conversion'
import { JobsPage, JobsSummaryCard, type JobsSummary } from './Jobs'
import { ProvidersPanel } from './Providers'
import { Xbox } from './Xbox'
import { api, bytes, session, when, messages, type Session, type Dashboard, type Job } from './api'
import './style.css'

const nav: [string, string, LucideIcon][] = [
  ['dashboard', 'Dashboard', LayoutDashboard],
  ['library', 'Local Library', Layers],
  ['games', 'All Games', Gamepad2],
  ['god', 'GOD Games', Box],
  ['iso', 'ISO Games', Disc3],
  ['xex', 'XEX Games', FolderOpen],
  ['xbla', 'XBLA Games', Joystick],
  ['dlc', 'DLC', Puzzle],
  // Collection of update packages already in the library; checking for and
  // staging new updates lives in the Title Update Manager (Management).
  ['update', 'Title Update Packages', FileUp],
  ['avatar', 'Avatar Items', Shirt],
  ['other', 'Other Content', Shapes],
  ['jobs', 'Jobs', ListTodo],
  ['title-updates', 'Title Update Manager', RefreshCw],
  ['conversion-workshop', 'Conversion Workshop', Repeat],
  ['xbox', 'Xbox 360', Joystick],
  ['verification', 'Library Verification', ShieldCheck],
  ['history', 'Scan History', History],
  ['logs', 'Logs', ScrollText],
  ['settings', 'Settings', Settings],
]
// First route of each nav group carries its section heading.
const section: Record<string, string> = { library: 'Collections', jobs: 'Management' }
const fmt = (n: number) => n.toLocaleString('en')
const errorText = (e: unknown) => (e instanceof Error ? e.message : 'Request failed.')
function Brand() {
  return (
    <div className="brand">
      <svg width="36" height="39" viewBox="0 0 36 39" aria-hidden="true">
        <path
          fill="currentColor"
          d="M18 1 34 10 27 14 18 9 9 14 9 25 18 30 27 25 27 22 18 27 12 23 34 11 34 29 18 38 2 29 2 10Z"
        />
      </svg>
      <b>
        GODsend <span>360</span> <small>Enhanced</small>
      </b>
    </div>
  )
}
function Login({ state, update }: { state: Session; update: (s: Session) => void }) {
  const [err, set] = useState(''),
    [busy, wait] = useState(false)
  async function submit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault()
    wait(true)
    set('')
    try {
      update(await api<Session>('/auth/login', Object.fromEntries(new FormData(e.currentTarget))))
    } catch (e) {
      set(errorText(e))
    } finally {
      wait(false)
    }
  }
  return (
    <main className="login">
      <section className="panel">
        <Brand />
        {state.configured ? (
          <form onSubmit={submit}>
            <h1>Sign in</h1>
            <p>Manage your local Xbox 360 library.</p>
            <label>
              Username
              <input name="username" autoComplete="username" required />
            </label>
            <label>
              Password
              <input name="password" type="password" autoComplete="current-password" required />
            </label>
            {err && <p role="alert">{err}</p>}
            <button className="primary" disabled={busy}>
              {busy ? 'Signing in…' : 'Sign in'}
              <ArrowRight />
            </button>
          </form>
        ) : (
          <>
            <h1>Local setup required</h1>
            <p>Create an administrator with the NAS command line, then refresh this page.</p>
          </>
        )}
      </section>
    </main>
  )
}
function App() {
  const [user, set] = useState<Session>(),
    [error, fail] = useState(false)
  function update(s: Session) {
    session(s)
    set(s)
  }
  useEffect(() => {
    document.documentElement.dataset.theme = preferences().theme
    document.title = 'Sign in · GODsend 360 Enhanced'
    const expire = () => update({ authenticated: false, configured: true })
    window.addEventListener('expired', expire)
    api<Session>('/auth/session')
      .then(update)
      .catch(() => fail(true))
    return () => window.removeEventListener('expired', expire)
  }, [])
  useEffect(() => {
    if (!user?.authenticated || !user.expires) return
    const expire = () => update({ configured: true, authenticated: false })
    const timer = setTimeout(expire, Math.max(0, Date.parse(user.expires) - Date.now()))
    let active = true
    function recheck() {
      if (document.hidden) return
      api<Session>('/auth/session')
        .then((s) => {
          if (active && !s.authenticated) expire()
        })
        .catch(() => {
          if (active) expire()
        })
    }
    window.addEventListener('pageshow', recheck)
    document.addEventListener('visibilitychange', recheck)
    return () => {
      active = false
      clearTimeout(timer)
      window.removeEventListener('pageshow', recheck)
      document.removeEventListener('visibilitychange', recheck)
    }
  }, [user])
  if (error)
    return (
      <p role="alert">
        Unable to connect. <button onClick={() => location.reload()}>Retry</button>
      </p>
    )
  if (!user) return <p role="status">Connecting…</p>
  return user.authenticated ? (
    <Workspace user={user} update={update} />
  ) : (
    <Login state={user} update={update} />
  )
}

function Dialog({
  children,
  close,
  title,
}: {
  children: ReactNode
  close: () => void
  title: string
}) {
  const ref = useRef<HTMLDialogElement>(null)
  useEffect(() => {
    const el = ref.current!
    el.showModal()
    return () => el.close()
  }, [])
  return (
    <dialog ref={ref} className="scan-dialog" aria-label={title} onCancel={close}>
      <header>
        <h2>{title}</h2>
        <button className="plain" aria-label="Close" onClick={close}>
          <X />
        </button>
      </header>
      {children}
    </dialog>
  )
}

type Preferences = { theme: 'dark' | 'light'; view: 'grid' | 'table'; size: number; full: boolean }
function preferences(): Preferences {
  try {
    const p = JSON.parse(localStorage.getItem('display') || '{}')
    return {
      theme: p.theme === 'light' ? 'light' : 'dark',
      view: p.view === 'table' ? 'table' : 'grid',
      size: [12, 24, 48, 96].includes(p.size) ? p.size : 24,
      full: p.full === true,
    }
  } catch {
    return { theme: 'dark', view: 'grid', size: 24, full: false }
  }
}
function Workspace({ user, update }: { user: Session; update: (s: Session) => void }) {
  const [prefs, setPrefs] = useState(preferences)
  const [route, go] = useState(location.hash.slice(1)),
    [drawer, open] = useState(false),
    [compact, collapse] = useState(false)
  const [data, setData] = useState<Dashboard>(),
    [jobs, setJobs] = useState<Job[]>([]),
    [jobsSummary, setJobsSummary] = useState<JobsSummary>(),
    [err, setErr] = useState('')
  const [modal, show] = useState<{ cancel?: number; proof?: string; empty: boolean }>(),
    [loading, busy] = useState(false)
  const request = useRef(0)
  const [key, title] = nav.find(([k]) => route.split('?')[0] === k) || nav[0]
  function save(p: Partial<Preferences>) {
    const next = { ...prefs, ...p }
    setPrefs(next)
    localStorage.setItem('display', JSON.stringify(next))
  }
  useEffect(() => {
    document.documentElement.dataset.theme = prefs.theme
  }, [prefs.theme])
  useEffect(() => {
    document.title = title + ' · GODsend 360 Enhanced'
  }, [title])
  // Global active-jobs indicator: poll the unified summary (faster while
  // anything is active or queued). Failures keep the last known badge.
  const jobsLive = (jobsSummary?.active || 0) + (jobsSummary?.queued || 0)
  useEffect(() => {
    let alive = true
    const load = () =>
      api<JobsSummary>('/jobs/summary')
        .then((next) => {
          if (alive) setJobsSummary(next)
        })
        .catch(() => {})
    void load()
    const timer = setInterval(load, jobsLive > 0 ? 3000 : 10000)
    return () => {
      alive = false
      clearInterval(timer)
    }
  }, [jobsLive > 0])
  useEffect(() => {
    function handle() {
      go(location.hash.slice(1))
      open(false)
      window.scrollTo(0, 0)
    }
    window.addEventListener('hashchange', handle)
    return () => window.removeEventListener('hashchange', handle)
  }, [])
  async function refresh() {
    const id = ++request.current
    try {
      const [d, j] = await Promise.all([
        api<Dashboard>('/dashboard'),
        api<{ items: Job[] }>('/scans'),
      ])
      if (request.current === id) {
        setData(d)
        setJobs(j.items)
        setErr('')
      }
    } catch (e) {
      if (request.current === id) setErr(errorText(e))
    }
  }
  const running = data?.current?.id
  useEffect(() => {
    let alive = true,
      t = 0
    async function poll() {
      await refresh()
      if (alive) t = window.setTimeout(poll, running ? 1000 : 12000)
    }
    poll()
    return () => {
      alive = false
      clearTimeout(t)
    }
  }, [running, key])
  async function signOut() {
    try {
      update(await api<Session>('/auth/logout', {}))
    } catch (e) {
      setErr(errorText(e))
    }
  }
  function openScan() {
    show({
      cancel: running,
      proof: data?.mountConfirmation,
      empty: jobs[0]?.error === 'empty_inventory',
    })
  }
  useEffect(() => {
    if (modal && (modal.cancel !== running || modal.proof !== data?.mountConfirmation))
      show(undefined)
  }, [modal, running, data?.mountConfirmation])
  async function scan(e: FormEvent<HTMLFormElement>) {
    e.preventDefault()
    if (!modal) return
    busy(true)
    const f = new FormData(e.currentTarget)
    try {
      if (modal.cancel) await api('/scans/' + modal.cancel + '/cancel', {})
      else
        await api('/scans', {
          full: f.get('mode') === 'full',
          acceptMount: f.has('mount'),
          mountConfirmation: modal.proof,
          allowEmpty: f.has('empty'),
        })
      show(undefined)
      location.hash = 'history'
      await refresh()
    } catch (e) {
      setErr(errorText(e))
      show(undefined)
    } finally {
      busy(false)
    }
  }
  const online = data?.availability === 'available'
  const navigation = (
    <>
      <Brand />
      <nav aria-label="Main">
        {nav.map(([k, label, Icon]) => (
          <div key={k}>
            {section[k] && <div className="section">{section[k]}</div>}
            <a
              onClick={() => open(false)}
              href={'#' + k}
              aria-current={key === k ? 'page' : undefined}
            >
              <Icon />
              {label}
              {k === 'jobs' && jobsLive > 0 && (
                <span
                  className="nav-badge"
                  aria-label={jobsLive + ' active or queued job' + (jobsLive === 1 ? '' : 's')}
                >
                  {jobsLive}
                </span>
              )}
            </a>
          </div>
        ))}
      </nav>
      <div className="side-foot">
        <div>
          <Database />
          <span>NAS Server</span>
          <small>v{data?.version || '…'}</small>
        </div>
      </div>
    </>
  )
  return (
    <div className={'workspace ' + (compact ? 'compact' : '')}>
      <aside>{navigation}</aside>
      {drawer && (
        <Dialog title="Navigation" close={() => open(false)}>
          {navigation}
        </Dialog>
      )}
      <div className="work">
        <div className="bar">
          <button
            className="plain desktop"
            onClick={() => collapse(!compact)}
            aria-label="Toggle sidebar"
          >
            <PanelLeft />
          </button>
          <button className="plain phone" onClick={() => open(true)} aria-label="Open navigation">
            <PanelLeft />
          </button>
          <div className="crumb">
            <span>Workspace</span>
            <ChevronRight />
            {title}
          </div>
          <div className="spacer" />
          <span className={'online ' + (online ? '' : 'warn')}>
            <i />
            {!data
              ? 'Connecting'
              : online
                ? 'Library online'
                : data.availability === 'changed'
                  ? 'Mount changed'
                  : 'Library offline'}
          </span>
          <button
            className="plain theme"
            aria-label="Change theme"
            onClick={() => save({ theme: prefs.theme === 'dark' ? 'light' : 'dark' })}
          >
            {prefs.theme === 'dark' ? <Sun /> : <Moon />}
          </button>
          <details className="profile">
            <summary>
              <b>{user.username?.slice(0, 2).toUpperCase()}</b>
              <span>{user.username}</span>
              <ChevronDown />
            </summary>
            <div className="panel">
              <a
                href="#settings"
                onClick={(e) => e.currentTarget.closest('details')?.removeAttribute('open')}
              >
                <Settings />
                Settings
              </a>
              <button onClick={signOut}>
                <LogOut />
                Sign out
              </button>
            </div>
          </details>
        </div>
        <main className="content">
          <header className="heading">
            <div>
              <h1>{title}</h1>
              {key === 'dashboard' && <p>Overview of your Xbox 360 library</p>}
            </div>
            <button
              className="primary"
              onClick={openScan}
              disabled={!data || (!running && data.availability === 'unavailable')}
            >
              {running ? (
                <>
                  <Activity />
                  Scan progress
                </>
              ) : (
                <>
                  <ScanLine />
                  Scan library
                </>
              )}
            </button>
          </header>
          {err && (
            <div className="notice" role="alert">
              {err}
              <button onClick={refresh}>Retry</button>
            </div>
          )}
          {data && !online && (
            <div className="notice">
              <CloudOff />
              {data.availability === 'changed'
                ? 'Mount identity changed. Verify the source before accepting a replacement.'
                : 'Library unavailable. Showing the last committed catalog.'}
            </div>
          )}
          {data?.current && (
            <div className="notice" role="status">
              <RefreshCw />
              Scanning · {fmt(data.current.seen)} packages · {duration(data.current)}{' '}
              <button onClick={openScan}>Cancel scan</button>
            </div>
          )}
          {!data ? (
            !err && <p role="status">Loading catalog…</p>
          ) : key === 'dashboard' ? (
            <Overview data={data} jobs={jobs} jobsSummary={jobsSummary} />
          ) : key === 'jobs' ? (
            <JobsPage />
          ) : key === 'title-updates' ? (
            <TitleUpdatesPage />
          ) : key === 'conversion-workshop' ? (
            <ConversionPage />
          ) : key === 'xbox' ? (
            <Xbox key={data.lastIndexedAt} route={route} />
          ) : key === 'history' ? (
            <HistoryPanel jobs={jobs} />
          ) : key === 'logs' ? (
            <Logs />
          ) : key === 'settings' ? (
            <PreferencesPanel
              prefs={prefs}
              save={save}
              user={user}
              update={update}
              signOut={signOut}
            />
          ) : (
            <Library
              key={route}
              kind={key === 'library' || key === 'verification' ? '' : key}
              issues={key === 'verification'}
              view={prefs.view}
              pageSize={prefs.size}
              revision={data.last?.id || 0}
            />
          )}
        </main>
      </div>
      {modal && (
        <Dialog
          title={modal.cancel ? 'Cancel this scan?' : 'Scan library'}
          close={() => show(undefined)}
        >
          <form onSubmit={scan}>
            {modal.cancel ? (
              <p>
                The previous catalog will remain available. A scan that has already committed cannot
                be undone.
              </p>
            ) : (
              <>
                <p>
                  Scans continue on the server after this window closes. Source files remain
                  read-only.
                </p>
                <label>
                  Scan mode
                  <select name="mode" defaultValue={prefs.full ? 'full' : 'incremental'}>
                    <option value="incremental">Incremental · reuse unchanged headers</option>
                    <option value="full">Full · reread all headers</option>
                  </select>
                </label>
                {modal.proof && (
                  <label className="check">
                    <input name="mount" type="checkbox" required />I verified the replacement mount
                    and accept this source.
                  </label>
                )}
                {modal.empty && (
                  <label className="check">
                    <input name="empty" type="checkbox" />I verified an intentionally empty library.
                    Mark existing records missing.
                  </label>
                )}
              </>
            )}
            <button className="primary" disabled={loading}>
              {modal.cancel ? 'Request cancellation' : 'Start scan'}
            </button>
          </form>
        </Dialog>
      )}
    </div>
  )
}
function duration(j: Job) {
  return j.durationMs < 1000
    ? j.durationMs + ' ms'
    : Math.floor(j.durationMs / 60000) + 'm ' + Math.floor((j.durationMs / 1000) % 60) + 's'
}
const colors = [
  '#51dc93',
  '#629dff',
  '#a78af7',
  '#35c4d6',
  '#f5b95d',
  '#ed869f',
  '#8292b1',
  '#b6cd68',
  '#9e9e9e',
]
function Overview({
  data,
  jobs,
  jobsSummary,
}: {
  data: Dashboard
  jobs: Job[]
  jobsSummary?: JobsSummary
}) {
  const { stats: s, lastIndexedAt, current } = data
  const cats = [
    ['god', 'GOD Games'],
    ['iso', 'ISO Games'],
    ['xex', 'XEX Games'],
    ['xbla', 'XBLA Games'],
    ['dlc', 'DLC'],
    ['update', 'Title Update Packages'],
    ['avatar', 'Avatar Items'],
    ['other', 'Other Content'],
  ]
  if (s.byKind.unknown) cats.push(['unknown', 'Unknown'])
  const amounts = cats.map(([k]) => s.byKind[k] || 0)
  amounts[7] = s.packages - (s.byKind.unknown || 0) - amounts.slice(0, 7).reduce((a, b) => a + b, 0)
  let total = 0
  const metrics: [LucideIcon, string, string, string][] = [
    [HardDrive, 'Indexed storage', bytes(s.bytes), 'library'],
    [Gamepad2, 'Playable titles', fmt(s.playableTitles ?? s.titles), 'games'],
    [Box, 'Physical packages', fmt(s.packages), 'library'],
    [TriangleAlert, 'Incomplete & invalid', fmt(s.incomplete + s.invalid), 'verification'],
  ]
  const findings: [LucideIcon, string, number, string][] = [
    [Copy, 'Duplicate candidates', s.duplicates, 'duplicate-candidate'],
    [TriangleAlert, 'Incomplete packages', s.incomplete, 'incomplete'],
    [FileX2, 'Invalid packages', s.invalid, 'invalid'],
    [FileQuestion, 'Missing packages', s.missing, 'missing'],
    [FileQuestion, 'Unknown packages', s.unknownPackages ?? 0, 'unknown'],
  ]
  return (
    <>
      <div className="metrics">
        {metrics.map(([Icon, label, value, target], i) => (
          <a key={label} href={'#' + target} className={'panel metric tone' + i}>
            <span className="tile">
              <Icon />
            </span>
            <div>
              <span>{label}</span>
              <b>{value}</b>
            </div>
          </a>
        ))}
      </div>
      <div className="split">
        <section className="panel breakdown">
          <header>
            <h2>Content breakdown</h2>
            <a href="#library">
              View library <ArrowRight />
            </a>
          </header>
          <div className="chart">
            <div className="ring">
              <svg viewBox="0 0 120 120" aria-hidden="true">
                <circle cx="60" cy="60" r="50" fill="none" stroke="var(--soft)" strokeWidth="13" />
                {amounts.map((v, i) => {
                  const start = total
                  const length = s.packages ? (100 * v) / s.packages : 0
                  total += length
                  return (
                    v > 0 && (
                      <circle
                        key={i}
                        cx="60"
                        cy="60"
                        r="50"
                        pathLength="100"
                        stroke={colors[i]}
                        fill="none"
                        strokeWidth="13"
                        strokeDasharray={Math.max(length - Math.min(length / 4, 0.55), 0) + ' 100'}
                        strokeDashoffset={-start}
                        transform="rotate(-90 60 60)"
                      />
                    )
                  )
                })}
              </svg>
              <div>
                <strong>{fmt(s.packages)}</strong>
                <span>Packages</span>
              </div>
            </div>
            <div className="legend">
              {cats.map(([key, label], i) => (
                <a key={key} href={key === 'unknown' ? '#library?unknown' : '#' + key}>
                  <svg width="10" height="10">
                    <circle cx="5" cy="5" r="5" fill={colors[i]} />
                  </svg>
                  {label}
                  <b>{fmt(amounts[i])}</b>
                </a>
              ))}
            </div>
          </div>
        </section>
        <section className="panel health">
          <header>
            <h2>Library verification</h2>
            <a href="#verification">
              View all <ArrowRight />
            </a>
          </header>
          {findings.map(([Icon, label, n, filter], i) => (
            <a
              className={'finding tone' + [2, 3, 4, 1, 0][i]}
              key={filter}
              href={filter === 'unknown' ? '#library?unknown' : '#verification?' + filter}
            >
              <span className="tile">
                <Icon />
              </span>
              {label}
              <b>{fmt(n)}</b>
              <ChevronRight />
            </a>
          ))}
          <div className="stamp">
            <Clock3 />
            {current
              ? 'Scan in progress'
              : lastIndexedAt
                ? 'Last successful scan · ' + when(lastIndexedAt)
                : 'No completed server scans'}
          </div>
        </section>
      </div>
      <JobsSummaryCard summary={jobsSummary} />
      <TitleUpdateSummaryPanel />
      <HistoryPanel jobs={jobs.slice(0, 4)} preview />
    </>
  )
}

function HistoryPanel({ jobs, preview = false }: { jobs: Job[]; preview?: boolean }) {
  return (
    <section className="panel history">
      <header>
        <h2>{preview ? 'Recent scans' : 'Scan activity'}</h2>
        {preview && (
          <a href="#history">
            View history <ArrowRight />
          </a>
        )}
      </header>
      {!jobs.length ? (
        <p className="empty">No scans yet. Choose Scan library to index your collection.</p>
      ) : (
        <div className="scroll">
          <table>
            <thead>
              <tr>
                {['Scan type', 'Started', 'Duration', 'Packages seen', 'Status'].map((v) => (
                  <th key={v}>{v}</th>
                ))}
              </tr>
            </thead>
            <tbody>
              {jobs.map((j) => (
                <tr key={j.id}>
                  <td>
                    <div>
                      <RefreshCw />
                      {j.full ? 'Full rescan' : 'Incremental'}
                    </div>
                    {j.error && <small>{messages[j.error] || 'Scan failed'}</small>}
                  </td>
                  <td>{when(j.started)}</td>
                  <td>{duration(j)}</td>
                  <td>{fmt(j.seen)}</td>
                  <td>
                    <span className={'badge ' + j.status}>
                      {j.status === 'completed' && <CheckCircle2 />}
                      {j.status}
                    </span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </section>
  )
}
function Logs() {
  const [list, set] = useState<{ items: { at: string; status: number; action: string }[] }>(),
    [err, fail] = useState(false)
  function load() {
    fail(false)
    api<typeof list>('/logs')
      .then(set)
      .catch(() => fail(true))
  }
  useEffect(load, [])
  return (
    <section className="panel">
      <header>
        <h2>Management requests</h2>
        <button onClick={load}>Refresh</button>
      </header>
      <p>Last 100 actions since startup. Scan results are kept in Scan History.</p>
      {err ? (
        <p role="alert">Unable to retrieve logs.</p>
      ) : list ? (
        list.items.length ? (
          list.items.map((e, i) => (
            <div className="event" key={i}>
              <span>{when(e.at)}</span>
              <b>{e.action}</b>
              <code>HTTP {e.status}</code>
            </div>
          ))
        ) : (
          <p className="empty">No requests recorded.</p>
        )
      ) : (
        <p role="status">Loading logs…</p>
      )}
    </section>
  )
}
function PreferencesPanel({
  prefs,
  save,
  user,
  update,
  signOut,
}: {
  prefs: Preferences
  save: (p: Partial<Preferences>) => void
  user: Session
  update: (s: Session) => void
  signOut: () => void
}) {
  const [revoked, revoke] = useState(false)
  const [settings, set] = useState<{
      version: string
      storage: string
      library: string
      secure: boolean
    }>(),
    [error, fail] = useState(''),
    [pending, wait] = useState(false)
  useEffect(() => {
    api<NonNullable<typeof settings>>('/settings')
      .then(set)
      .catch(() => fail('Settings unavailable.'))
  }, [])
  async function change(e: FormEvent<HTMLFormElement>) {
    e.preventDefault()
    wait(true)
    fail('')
    const f = new FormData(e.currentTarget)
    try {
      if (f.get('newPassword') !== f.get('confirm')) throw Error('Passwords do not match.')
      update(
        await api<Session>('/auth/password', {
          currentPassword: f.get('currentPassword'),
          newPassword: f.get('newPassword'),
        }),
      )
    } catch (e) {
      fail(errorText(e))
    } finally {
      wait(false)
    }
  }
  return (
    <div className="prefs">
      <section className="panel">
        <h2>Preferences</h2>
        <p>Saved on this browser.</p>
        <label>
          Appearance
          <select
            value={prefs.theme}
            onChange={(e) => save({ theme: e.target.value as Preferences['theme'] })}
          >
            <option value="dark">Dark</option>
            <option value="light">Light</option>
          </select>
        </label>
        <label>
          Default library view
          <select
            value={prefs.view}
            onChange={(e) => save({ view: e.target.value as Preferences['view'] })}
          >
            <option value="grid">Grid</option>
            <option value="table">Table</option>
          </select>
        </label>
        <label>
          Packages per page
          <select value={prefs.size} onChange={(e) => save({ size: Number(e.target.value) })}>
            {[12, 24, 48, 96].map((n) => (
              <option key={n}>{n}</option>
            ))}
          </select>
        </label>
        <label>
          Default scan mode
          <select
            value={String(prefs.full)}
            onChange={(e) => save({ full: e.target.value === 'true' })}
          >
            <option value="false">Incremental</option>
            <option value="true">Full rescan</option>
          </select>
        </label>
      </section>
      <section className="panel">
        <h2>Administrator</h2>
        <p>
          {user.username} · Session expires {when(user.expires!)}
        </p>
        <button onClick={signOut}>
          <LogOut />
          Sign out
        </button>
        <button
          onClick={() =>
            api('/auth/revoke', {})
              .then(() => revoke(true))
              .catch((e) => fail(errorText(e)))
          }
        >
          Sign out other sessions
        </button>
        {revoked && <p role="status">Other sessions revoked.</p>}
        <form onSubmit={change}>
          <h3>Change password</h3>
          <label>
            Current password
            <input
              required
              type="password"
              name="currentPassword"
              autoComplete="current-password"
            />
          </label>
          <label>
            New password · 12 characters minimum
            <input
              required
              type="password"
              minLength={12}
              name="newPassword"
              autoComplete="new-password"
            />
          </label>
          <label>
            Confirm new password
            <input required type="password" name="confirm" autoComplete="new-password" />
          </label>
          <button disabled={pending}>
            <LockKeyhole />
            Change and sign out everywhere
          </button>
        </form>
      </section>
      <ProvidersPanel />
      {settings && (
        <section className="panel">
          <h2>Server v{settings.version}</h2>
          <p>
            {settings.storage} · Scanner access: {settings.library} ·{' '}
            {settings.secure ? 'HTTPS' : 'Local HTTP'}
          </p>
          <p>Saved games and profile data are hidden.</p>
        </section>
      )}
      {error && <p role="alert">{error}</p>}
    </div>
  )
}
createRoot(document.getElementById('root')!).render(<App />)
