export type Session = {
  authenticated: boolean
  configured: boolean
  username?: string
  csrf?: string
  expires?: string
}
export type Job = {
  id: number
  full: boolean
  started: string
  status: string
  durationMs: number
  seen: number
  error?: string
}
export type Stats = {
  packages: number
  titles: number
  playableTitles: number
  relatedOnlyTitles: number
  editions: number
  unknownPackages: number
  bytes: number
  duplicates: number
  invalid: number
  missing: number
  incomplete: number
  byKind: Record<string, number>
}
export type Dashboard = {
  stats: Stats
  lastIndexedAt?: string
  mountConfirmation?: string
  availability: string
  current: Job | null
  last: Job | null
  version: string
}
export const messages: Record<string, string> = {
  invalid_credentials: 'Check your username and password.',
  catalog_unavailable: 'Check the library mount and wait for active scans to finish.',
  invalid_plan: 'Selection rejected. Check each source and the destination drive.',
  xbox_disabled: 'The console endpoint is disabled.',
  xbox_unconfigured: 'Save console credentials first.',
  inventory_required: 'Read a fresh inventory before previewing.',
  xbox_failed: 'Unable to read the console. Check the server configuration and credentials.',
  xbox_busy: 'Another console request is running.',
  invalid_password: 'Use a different password of at least 12 characters.',
  rate_limited: 'Too many attempts. Wait a minute before trying again.',
  auth_unavailable: 'Administrator access is unavailable. Check the local configuration.',
  busy: 'Another job is already running. Wait for it to finish, pause it, or cancel it first.',
  downloads_unavailable:
    'The downloads area is unavailable. Configure the downloads mount before staging downloads or local imports.',
  insufficient_space: 'Not enough free space in the downloads area for this download.',
  incompatible_update:
    'That title update is incompatible with your edition and cannot be downloaded.',
  confirmation_required: 'Confirm the download before it can start.',
  invalid_request: 'The request was rejected. Check the selection and try again.',
  unavailable: 'Library unavailable. The previous catalog was kept.',
  mount_changed: 'Mount changed. Confirm the replacement before scanning.',
  empty_inventory: 'No packages found. Confirm an empty library before scanning.',
  source_changed: 'Source changed during the scan. Retry with a stable library.',
  interrupted: 'Service stopped before completion.',
  scan_failed: 'Scan failed. Check library access and data storage.',
  provider_disabled:
    'That provider is disabled. Enable it in Settings (providers are opt-in) before running this.',
  invalid_provider: 'Unknown metadata provider.',
  invalid_provider_config: 'Check the provider configuration.',
  invalid_artwork: 'Artwork must be a JPEG or PNG image within size limits.',
  invalid_title: 'Invalid Title ID.',
  invalid_collection: 'Unknown collection filter.',
  invalid_filter: 'Check the library filters.',
  provider_unavailable:
    'A metadata provider is unavailable (it may be discontinued or unreachable). Other enabled providers still run.',
  malformed_response: 'A metadata provider returned a malformed response.',
  not_found: 'Not found. It may not exist, or no enabled provider has it.',
  artwork_job_busy: 'Another artwork job is already running.',
  job_busy: 'Another artwork job is already running.',
  invalid_job_mode: 'Unknown artwork job mode.',
  invalid_transition: 'That job action is not available in its current state.',
  title_not_found: 'That title is not in the catalog. Run a library scan and try again.',
  plan_changed: 'The download plan changed. Review the refreshed plan and confirm again.',
  nothing_to_download: 'There is nothing to download.',
  workspace_unavailable:
    'The conversion workspace is unavailable. Configure the workspace mount before converting.',
  output_unavailable:
    'The conversion output area is unavailable. Configure the output mount before converting.',
  conversion_unavailable: 'Conversion is unavailable on this server yet.',
  invalid_route: 'That conversion route is not available on this server.',
  route_unavailable: 'That conversion route is not available on this server.',
  source_unavailable: 'The source package is no longer available in the catalog.',
  output_conflict: 'An output with this name already exists and was not overwritten.',
  compressatorium_unavailable:
    'The external Compressatorium service is unavailable. Local routes are unaffected.',
  invalid_settings: 'Check the conversion settings and try again.',
  invalid_import: 'That import file was rejected. Check the file and try again.',
}
let token = ''
export function session(s: Session) {
  token = s.csrf || ''
}
export async function api<T>(path: string, body?: unknown): Promise<T> {
  const res = await fetch(
    '/api/v1' + path,
    body === undefined
      ? {}
      : {
          method: 'POST',
          headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': token },
          body: JSON.stringify(body),
        },
  )
  if (!res.ok) {
    const { error } = await res.json().catch(() => ({}))
    if ((res.status === 401 && error !== 'invalid_credentials') || error === 'csrf')
      window.dispatchEvent(new Event('expired'))
    // Keep the machine-readable code on the error so callers can react to
    // specific failures (e.g. plan_changed) without matching message text.
    const failure = new Error(messages[error] || 'Request failed. Refresh and try again.')
    ;(failure as Error & { code?: string }).code = error
    throw failure
  }
  return res.json()
}
export function bytes(n: number) {
  const unit = Math.min(5, n ? Math.floor(Math.log(n) / Math.log(1024)) : 0)
  return (
    (n / 1024 ** unit).toLocaleString('en', { maximumFractionDigits: 2 }) +
    ' ' +
    ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'][unit]
  )
}
export const when = (s: string) =>
  new Date(s).toLocaleString('en', {
    month: 'short',
    day: 'numeric',
    hour: 'numeric',
    minute: '2-digit',
  })
