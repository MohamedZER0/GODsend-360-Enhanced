import { FormEvent, useEffect, useState } from 'react'
import { api, bytes } from './api'

type Provider = {
  name: string
  enabled: boolean
  baseUrl: string
  username: string
  hasSecret: boolean
}
type ProviderState = {
  providers: Provider[]
  cache: { bytesUsed: number; entries: number; limitBytes: number }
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
    blurb: 'Cover, background, banner and icon assets from the Xbox catalog by Title ID.',
  },
}

// Provider settings for Phase 5A. Providers stay disabled until explicitly
// enabled here, and are only contacted on manual refresh or connection test.
// Secrets are write-only: the API never returns them.
export function ProvidersPanel() {
  const [state, setState] = useState<ProviderState>()
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)

  const load = () =>
    api<ProviderState>('/providers')
      .then(setState)
      .catch(() => setNote('Provider settings unavailable.'))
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
      })
      return labels[provider.name].title + ' settings saved.'
    })
  }

  return (
    <section className="panel">
      <h2>Metadata & artwork providers</h2>
      <p>
        Optional and off by default. Nothing is contacted during scans or browsing; providers run
        only when you refresh a title or test a connection. Artwork is cached locally under the
        private data directory and served from this server.
      </p>
      {!state ? (
        <p role="status">Loading providers…</p>
      ) : (
        <>
          {state.providers.map((provider) => (
            <form key={provider.name} onSubmit={save(provider)} className="provider-form">
              <h3>{labels[provider.name]?.title || provider.name}</h3>
              <p>{labels[provider.name]?.blurb}</p>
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
                </>
              )}
              <div className="lib-art-actions">
                <button disabled={busy}>Save {labels[provider.name]?.title || provider.name}</button>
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
                        ? labels[provider.name].title + ' connection OK.'
                        : labels[provider.name].title + ' test failed: ' + (res.error || 'unavailable')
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
  )
}
