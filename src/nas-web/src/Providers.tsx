import { FormEvent, useEffect, useRef, useState } from 'react'
import { ArrowDown, ArrowUp } from 'lucide-react'
import { api, bytes } from './api'
import { ArtworkJobsPanel } from './ArtworkJobs'

// Provider settings. Batch settings live on their own endpoint
// (src/server/internal/nas/batch.go):
//   GET  /library/metadata-settings -> {providerPriority: string[],
//        autoRetrieveMissing: boolean, concurrency, requestTimeoutSeconds,
//        minRequestIntervalMs}
//   POST /library/metadata-settings {providerPriority?, autoRetrieveMissing?}
//        (partial update; omitted fields keep their values)
// Provider health is read from GET /providers when the backend reports it
// (health: string | {status, detail, legacy}, or status/message aliases);
// absent health simply shows no health messaging. If the settings endpoint
// is unavailable the panel falls back to provider list order, auto off.
type Provider = {
  name: string
  enabled: boolean
  baseUrl: string
  username: string
  hasSecret: boolean
  allowExternalArtwork?: boolean
  allowLegacyHttpArtwork?: boolean
  health?: string | { status?: string; detail?: string; legacy?: boolean }
  healthMessage?: string
  // Tolerated aliases if the backend reports status/message instead.
  status?: string
  message?: string
}
type ProviderState = {
  providers: Provider[]
  cache: { bytesUsed: number; entries: number; limitBytes: number }
  providerPriority?: string[]
  autoRetrieveAfterScan?: boolean
  autoRetrieveMissing?: boolean
}
type BatchSettings = {
  providerPriority?: string[]
  autoRetrieveMissing?: boolean
  autoRetrieveAfterScan?: boolean
}

const labels: Record<string, { title: string; blurb: string }> = {
  xboxunity: {
    title: 'XboxUnity',
    blurb: 'Canonical titles and cover art by Title ID. Fixed host; no account needed.',
  },
  romm: {
    title: 'RomM',
    blurb: 'Metadata and artwork from your own RomM server through its authenticated API.',
  },
  'xbox-cdn': {
    title: 'Xbox CDN',
    blurb: 'Legacy Xbox catalog (frozen; direct CoverArt service discontinued). Metadata by Title ID over HTTPS where the frozen catalog still has it. Its artwork is only served over plain HTTP, so covers need the legacy HTTP opt-in below.',
  },
}
const title = (name: string) => labels[name]?.title || name

const healthStatus = (p: Provider) =>
  (typeof p.health === 'string' ? p.health : p.health?.status || p.status || '').toLowerCase()
const healthy = (p: Provider) => {
  const health = healthStatus(p)
  return !health || ['ok', 'healthy', 'available', 'up', 'unknown'].includes(health)
}
const healthNote = (p: Provider) => {
  if (healthy(p)) return ''
  const health = healthStatus(p)
  const detail =
    p.healthMessage || p.message || (typeof p.health === 'object' ? p.health?.detail : '')
  if (detail) return detail
  if (health.includes('discontinu') || health.includes('unavailable') || health.includes('down'))
    return (
      title(p.name) +
      ' is reported ' +
      health.replaceAll('_', ' ') +
      '. The service may have been discontinued or be unreachable, so retrievals from it will ' +
      'fail; other enabled providers still run. Disable it to stop those failures.'
    )
  return title(p.name) + ' health: ' + health.replaceAll('_', ' ') + '.'
}

// Provider settings for Phase 5A. Providers stay disabled until explicitly
// enabled here, and are only contacted on manual refresh or connection test
// (or after a scan, if that opt-in below is turned on).
// Secrets are write-only: the API never returns them.
export function ProvidersPanel() {
  const [state, setState] = useState<ProviderState>()
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)
  const [priority, setPriority] = useState<string[]>([])
  const [autoRetrieve, setAutoRetrieve] = useState(false)
  const settingsDirty = useRef(false)

  const load = async () => {
    try {
      const [next, settings] = await Promise.all([
        api<ProviderState>('/providers'),
        api<BatchSettings>('/library/metadata-settings').catch(() => ({}) as BatchSettings),
      ])
      setState(next)
      if (!settingsDirty.current) {
        const known = next.providers.map((p) => p.name)
        const ordered = (settings.providerPriority || next.providerPriority || []).filter((n) =>
          known.includes(n),
        )
        setPriority([...ordered, ...known.filter((n) => !ordered.includes(n))])
        setAutoRetrieve(
          !!(settings.autoRetrieveMissing ??
            settings.autoRetrieveAfterScan ??
            next.autoRetrieveMissing ??
            next.autoRetrieveAfterScan),
        )
      }
    } catch {
      setNote('Provider settings unavailable.')
    }
  }
  useEffect(() => {
    void load()
  }, [])

  const act = async (fn: () => Promise<string>) => {
    setBusy(true)
    setNote('')
    try {
      setNote(await fn())
      await load()
    } catch (e) {
      setNote(e instanceof Error ? e.message : 'Request failed.')
    } finally {
      setBusy(false)
    }
  }

  const save = (provider: Provider) => (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault()
    const f = new FormData(e.currentTarget)
    void act(async () => {
      await api('/providers/' + provider.name, {
        enabled: f.get('enabled') === 'on',
        baseUrl: String(f.get('baseUrl') || ''),
        username: String(f.get('username') || ''),
        secret: String(f.get('secret') || ''),
        clearSecret: f.get('clearSecret') === 'on',
        allowExternalArtwork: f.get('allowExternalArtwork') === 'on',
        allowLegacyHttpArtwork: f.get('allowLegacyHttpArtwork') === 'on',
      })
      return title(provider.name) + ' settings saved.'
    })
  }

  const move = (index: number, delta: number) => {
    settingsDirty.current = true
    setPriority((order) => {
      const next = [...order]
      const target = index + delta
      if (target < 0 || target >= next.length) return order
      ;[next[index], next[target]] = [next[target], next[index]]
      return next
    })
  }

  const unhealthy = state?.providers.filter((p) => !healthy(p)) || []

  return (
    <>
      <section className="panel">
        <h2>Metadata & artwork providers</h2>
        <p>
          Optional and off by default. Nothing is contacted during scans or browsing unless you
          opt in below; providers run only when you refresh a title, run a batch job, or test a
          connection. Artwork is cached locally under the private data directory and served from
          this server.
        </p>
        {!state ? (
          <p role="status">Loading providers…</p>
        ) : (
          <>
            {!!unhealthy.length && (
              <div className="provider-health" role="alert">
                <h3>Provider health</h3>
                {unhealthy.map((p) => (
                  <p key={p.name}>{healthNote(p)}</p>
                ))}
              </div>
            )}
            {state.providers.map((provider) => (
              <form key={provider.name} onSubmit={save(provider)} className="provider-form">
                <h3>{title(provider.name)}</h3>
                <p>{labels[provider.name]?.blurb}</p>
                {!healthy(provider) && (
                  <p role="status" className="provider-health-note">
                    {healthNote(provider)}
                  </p>
                )}
                <label>
                  <input type="checkbox" name="enabled" defaultChecked={provider.enabled} /> Enabled
                </label>
                {provider.name === 'romm' && (
                  <>
                    <label>
                      RomM server URL
                      <input
                        name="baseUrl"
                        type="url"
                        placeholder="http://romm.example.lan:8080"
                        defaultValue={provider.baseUrl}
                      />
                    </label>
                    <label>
                      Username (blank for API token)
                      <input name="username" autoComplete="off" defaultValue={provider.username} />
                    </label>
                    <label>
                      {provider.hasSecret ? 'Password / token (stored; blank keeps it)' : 'Password / token'}
                      <input name="secret" type="password" autoComplete="new-password" />
                    </label>
                    {provider.hasSecret && (
                      <label>
                        <input type="checkbox" name="clearSecret" /> Remove stored secret
                      </label>
                    )}
                    <label>
                      <input
                        type="checkbox"
                        name="allowExternalArtwork"
                        defaultChecked={!!provider.allowExternalArtwork}
                      />{' '}
                      Allow external artwork fallback when RomM has no local cover (fetches the
                      third-party URL RomM reports, without RomM credentials)
                    </label>
                  </>
                )}
                {provider.name === 'xbox-cdn' && (
                  <>
                    <label>
                      <input
                        type="checkbox"
                        name="allowLegacyHttpArtwork"
                        defaultChecked={!!provider.allowLegacyHttpArtwork}
                      />{' '}
                      Allow legacy HTTP artwork (legacy, off by default)
                    </label>
                    <p>
                      Xbox CDN artwork is only served over unencrypted HTTP from{' '}
                      <code>download.xbox.com</code>; that host offers no HTTPS. With this off,
                      Xbox CDN provides catalog metadata over HTTPS only and no artwork is
                      fetched. With it on, artwork is fetched over plain HTTP from that exact
                      host only: no credentials are sent, redirects are revalidated, and images
                      are size-bounded, validated and re-encoded before caching. The transfer
                      itself is still unencrypted, so only enable it if you accept that legacy
                      limitation.
                    </p>
                    {healthy(provider) &&
                      typeof provider.health === 'object' &&
                      provider.health?.detail && (
                        <p role="status" className="provider-health-note">
                          {provider.health.detail}
                        </p>
                      )}
                  </>
                )}
                <div className="lib-art-actions">
                  <button disabled={busy}>Save {title(provider.name)}</button>
                  <button
                    type="button"
                    disabled={busy || !provider.enabled}
                    onClick={() =>
                      void act(async () => {
                        const res = await api<{ ok: boolean; error?: string }>(
                          '/providers/' + provider.name + '/test',
                          {},
                        )
                        return res.ok
                          ? title(provider.name) + ' connection OK.'
                          : title(provider.name) +
                              ' test failed: ' +
                              (res.error === 'provider_unavailable'
                                ? 'provider unavailable (it may be discontinued or unreachable)'
                                : res.error || 'unavailable')
                      })
                    }
                  >
                    Test connection
                  </button>
                </div>
              </form>
            ))}
            <form
              className="provider-form"
              onSubmit={(e) => {
                e.preventDefault()
                void act(async () => {
                  await api('/library/metadata-settings', {
                    providerPriority: priority,
                    autoRetrieveMissing: autoRetrieve,
                  })
                  settingsDirty.current = false
                  return 'Provider priority and auto-retrieve settings saved.'
                })
              }}
            >
              <h3>Provider priority &amp; auto-retrieve</h3>
              <p>
                Enabled providers are tried in this order for each title. Reorder, then save.
              </p>
              <ol className="provider-priority">
                {priority.map((name, i) => (
                  <li key={name}>
                    <span>
                      {i + 1}. {title(name)}
                      {state.providers.find((p) => p.name === name)?.enabled ? '' : ' (disabled)'}
                    </span>
                    <button
                      type="button"
                      aria-label={'Move ' + title(name) + ' up'}
                      disabled={busy || i === 0}
                      onClick={() => move(i, -1)}
                    >
                      <ArrowUp size={15} />
                    </button>
                    <button
                      type="button"
                      aria-label={'Move ' + title(name) + ' down'}
                      disabled={busy || i === priority.length - 1}
                      onClick={() => move(i, 1)}
                    >
                      <ArrowDown size={15} />
                    </button>
                  </li>
                ))}
              </ol>
              <label>
                <input
                  type="checkbox"
                  checked={autoRetrieve}
                  onChange={(e) => {
                    settingsDirty.current = true
                    setAutoRetrieve(e.target.checked)
                  }}
                />
                Automatically retrieve metadata &amp; artwork after each scan (opt-in, off by
                default)
              </label>
              <p>
                When on, enabled providers are contacted after every scan for titles missing
                metadata or covers. When off, providers run only when you start a refresh or
                batch job yourself.
              </p>
              <button disabled={busy}>Save priority &amp; auto-retrieve</button>
            </form>
            <form
              className="provider-form"
              onSubmit={(e) => {
                e.preventDefault()
                const limitMb = Number(new FormData(e.currentTarget).get('limitMb'))
                void act(async () => {
                  await api('/providers/cache', { limitMb })
                  return 'Artwork cache limit saved.'
                })
              }}
            >
              <h3>Artwork cache</h3>
              <p>
                {bytes(state.cache.bytesUsed)} cached in {state.cache.entries} entries · limit{' '}
                {bytes(state.cache.limitBytes)}. Oldest unselected artwork is evicted first.
              </p>
              <label>
                Cache limit (MiB)
                <input
                  name="limitMb"
                  type="number"
                  min={1}
                  max={65536}
                  defaultValue={Math.round(state.cache.limitBytes / 1048576)}
                  key={state.cache.limitBytes}
                />
              </label>
              <button disabled={busy}>Save cache limit</button>
            </form>
          </>
        )}
        {note && <p role="status">{note}</p>}
      </section>
      <ArtworkJobsPanel />
    </>
  )
}
