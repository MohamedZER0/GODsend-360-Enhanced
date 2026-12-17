# GODsend 360 Enhanced NAS · 1.0.0

The Linux service embeds its own React client. It opens the local SQLite inventory and serves a single administrator. It has no console write or installation routes. Phase 5A/5A.1 adds logical game grouping, metadata corrections, optional disabled-by-default artwork/metadata providers and a persistent batch metadata/artwork job; the library mount stays read-only and artwork caches under `/data`. Phase 5B adds the Title Update Manager: opt-in update checks and explicitly requested downloads staged under a separate writable `/downloads` area. Phase 5B.1 adds bulk selection with a hash-bound download plan preview, a global retry-failed-downloads action, download progress aggregates (percent/ETA/unknown-size items, enriched job items), and an opt-in auto-download of the latest missing compatible update after a check (off by default; unknown/incompatible updates are never auto-downloaded). Downloads are staging only; nothing is ever installed or activated on a console. Phase 5C adds the Conversion Workshop; v1.0.0 (schema 8) adds chained conversions, original ISO acquisition, Compressatorium capability discovery and the unified Jobs page: a native Go converter with a persistent job queue that reads the read-only library and writes only to new writable `/workspace` (temporary) and `/output` (completed) mounts, plus an optional disabled-by-default Compressatorium provider for ISO to ZAR. Back up the closed database before upgrading. The existing desktop application and Docker image have separate entry points.

[Phase 4 vulnerability review](security-report.md)

[Conversion Workshop and Compressatorium](conversion-workshop.md) · [TrueNAS deployment and recovery](deployment.md) · [Registry and security reports](registry.md) · [Xbox routes and planning](xbox.md)

[Dashboard](dashboard.png) · [Library](library.png) · [Game details](details.png) · [Mobile](mobile.png) · All examples use synthetic fixtures.

## Build and test

Use Go 1.26.12 or newer, Node 24 and a local Chromium executable on Linux. Rebuild the client before compiling the executable whenever frontend sources change. The server embeds the output at compile time.

```bash
mkdir -p dist
npm ci --prefix src/nas-web
npm run build --prefix src/nas-web
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -C src/server -o ../../dist/godsend-nas ./cmd/godsend-nas
go vet -C src/server ./...
go test -C src/server -race ./...
NAS_BINARY="$PWD/dist/godsend-nas" CHROMIUM_PATH="$(command -v chromium)" npm test --prefix src/nas-web
```

The race run needs a native C toolchain. Playwright creates disposable storage, generates synthetic packages and starts a loopback server. Set SCREENSHOT_DIR to an absolute directory to capture the review images.

## First run and recovery

Use an unprivileged service account. Mount the library read-only at `/library` and private persistent storage separately at `/data`. Mount a writable downloads staging directory at `/downloads` (`NAS_DOWNLOADS` in Compose, `-downloads` flag or `NAS_DOWNLOADS_DIR`); without it, title-update downloads and local imports are disabled while checks and the library keep working. Mount writable conversion areas at `/workspace` (`NAS_WORKSPACE`, `-workspace` or `NAS_WORKSPACE_DIR`) and `/output` (`NAS_OUTPUT`, `-output` or `NAS_OUTPUT_DIR`); without them, conversion is disabled while everything else keeps working. Size `/workspace` for at least the largest game times the conversion concurrency and `/output` for the converted portion of the library. Override with `-library`, `-data`, `-downloads`, `-workspace` and `-output` consistently for every command. Restrict access to backups, private keys and the entire data directory. Use a local filesystem with SQLite locking. Run a single service per catalog.

With the service stopped, run the following in Bash as the service account. Set ADMIN_NAME to your chosen username. Supply 1–64 ASCII letters, digits, underscores, dots or hyphens. Choose a unique password of 12–1024 bytes. Disable shell tracing.

```bash
set +x
read -rsp 'New administrator password ' secret
printf '%s' "$secret" | dist/godsend-nas -admin-init "$ADMIN_NAME"
unset secret
```

Initialization refuses an existing account. For lost passwords stop the service, repeat the command with `-admin-reset` in place of `-admin-init`, then restart and sign in again. Reset requires an existing account. Protect local command access as an administrator privilege. There is no HTTP setup or reset route.

Set ORIGIN to the exact HTTPS browser origin including any nonstandard port and no trailing slash. Use a matching trusted certificate chain and private key. For example, with externally configured variables run

```bash
dist/godsend-nas -listen :8080 -origin "$ORIGIN" -cert "$TLS_CERT" -key "$TLS_KEY"
```

The default listener is :8080. Use direct TLS 1.2 or newer. Forwarded headers confer no trust. For isolated development only, `-local-http -listen 127.0.0.1:8080 -origin http://127.0.0.1:8080` permits HTTP on loopback. Never forward that listener. SIGINT and SIGTERM initiate graceful shutdown.

## Security and data flow

- The private library-index directory uses mode 0700. The 0600 admin.json holds a random salt and Argon2id digest (64 MiB, three iterations, two lanes). Session state stays in memory. Restart revokes it.
- Successful login issues a fresh random 256-bit session ID. HTTPS uses a Secure, HttpOnly, SameSite Strict, host-only `__Host-nas` cookie. Sessions expire after 12 hours. Password changes revoke all sessions. Credential checks are rate limited per client and globally.
- Host must match the configured authority. Supply the exact Origin and application/json on every POST. Include the current session's `csrf` value in `X-CSRF-Token` on every authenticated POST. Never log headers or bodies. The client renders untrusted metadata as text under a same-origin content security policy.
- The API filters sensitive entries before totals, grouping, duplicate evidence and pagination. It excludes local source paths, filesystem identities and fingerprints. Previews include proposed console destinations. Presentation, theme, page size and scan preferences stay in the browser. Logs show recent management actions and HTTP status only.
- A background worker owns each scan. SQLite schema 8 records jobs and prevents competing active jobs. Successful publication commits the catalog and job result together. Failures, cancellation before commit and interrupted jobs retain the previous generation. Restart marks abandoned jobs interrupted. Cancellation can lose a race with publication.
- The dashboard distinguishes an absent root from a changed device or inode. Existing inventory stays browsable offline. Device numbers can change after container recreation and identity cannot prove volume provenance. Inspect the mount locally before approving any replacement. Approval binds to the observed identity and expires on service restart. Empty inventory requires independent approval and can mark all present entries missing.
- External providers are disabled by default and only contacted on explicit refresh/test. XboxUnity uses a fixed host allowlist over HTTPS (legacy HTTP artwork references are upgraded to HTTPS for trusted XboxUnity hosts only). Xbox CDN is a frozen legacy catalog: HTTPS catalog queries, plus plain-HTTP box art from the exact `download.xbox.com` host only when the separate "Allow legacy HTTP artwork" opt-in (`allowLegacyHttpArtwork`, off by default) is enabled (no TLS available there; credentials are never sent over HTTP and images are validated/re-encoded; with the opt-in off it provides metadata only and blocked artwork is reported, not silently skipped); its discontinued CoverArt endpoint is not used, and failure backoff plus health reporting prevent hammering it. RomM uses the operator-configured host (LAN addresses allowed, link-local/cloud-metadata destinations always rejected). Redirects are revalidated and credentials are stripped across hosts. Artwork is validated/re-encoded, cached under `/data` with a size limit, and served locally; provider secrets never appear in responses, logs or URLs. Enabling a provider requires outbound network access from the container to that provider only.
- Title update providers are opt-in and off by default. XboxUnity title updates require both the XboxUnity provider and the separate title-update opt-in; Internet Archive requires its own opt-in plus an operator allowlist of item identifiers, and restricted items or private files are skipped with no credentials ever sent. Checks run sequentially (XboxUnity answers slowly) and results are cached. Downloads are explicit update IDs only: compatible updates may download, unknown compatibility needs an explicit override, incompatible updates never download, and batches need confirmation. Files stream to `/downloads/title-updates/<TITLEID>/` as `.part` files with size caps, free-space checks, SHA-256 hashing, header validation (content type `000B0000`, confirmed TUPD, title/media/base/ContentID evidence) and atomic rename; symlink and traversal escapes are rejected and duplicates are detected by ContentID/SHA-256. Pausing cancels the in-flight download and removes its `.part` file (no Range support upstream), so resume restarts that item. Local imports read operator-placed files from `/downloads/imports` by basename only. Staged updates are never installed or activated.
- Conversion reads `/library` read-only and writes only to `/workspace` (temporary) and `/output` (completed), never overwriting an existing output and with free-space prechecks per item. The converter is native Go with no bundled external binaries; reconstructed ISOs are labelled as such and are not bit-perfect originals. Multi-disc titles convert per disc and are never merged. The optional Compressatorium provider is disabled by default, operator-run, token-authenticated (token write-only, never returned or logged), works on shared-volume file paths, and its path mappings restrict local roots to `/workspace` and `/output`, never `/library`; it serves only ISO to ZAR and those outputs are recorded unverified. Original ISO imports come from operator-placed files in `/downloads/imports` into `/output/originals`.
- Verification reports scanner findings. An external SHA-256 reference match proves only equality to that reference. Xbox signatures and internal STFS/SVOD hash chains remain unverified. No checksum submission, repair or persistent checksum results are offered here.

## HTTP contract

GET /healthz and GET /readyz are public minimal probes. Readiness returns 503 before setup. Static assets are public. The table uses the prefix `/api/v1`. Only session inspection and login are public API operations. POST bodies use JSON objects, including `{}` for empty actions.

| Method | Route | Request or result |
| --- | --- | --- |
| GET | /auth/session | configured, authenticated and, when signed in, username, csrf and expires |
| POST | /auth/login | username and password return session information and set a cookie |
| POST | /auth/logout | End this session |
| POST | /auth/revoke | End other sessions |
| POST | /auth/password | currentPassword and newPassword require a fresh login on success |
| GET | /dashboard | stats, availability, version, current and last jobs, lastIndexedAt and conditional mountConfirmation |
| GET | /library/statistics | packages, distinct titles, playableTitles, relatedOnlyTitles, editions, unknownPackages, bytes, byKind, duplicates, incomplete, invalid and missing |
| GET | /library/games | Grouped logical editions (Games mode): collection=all\|god\|iso\|xex\|xbla, search, sort=name\|size\|discs, desc, limit, offset |
| POST | /library/titles/{titleId}/metadata | Set or clear the user display-name correction (overlay only) |
| POST | /library/packages/{id}/metadata | Per-package display-name correction for unidentified packages |
| POST | /library/titles/{titleId}/artwork/refresh | Manually refresh metadata/artwork from enabled providers (optional provider field) |
| POST | /library/titles/{titleId}/artwork/select | Select cached artwork by artworkId |
| POST | /library/titles/{titleId}/artwork/import | Import local JPEG/PNG/WebP artwork as base64 JSON (validated and re-encoded to JPEG/PNG) |
| POST | /library/titles/{titleId}/artwork/invalidate | Drop cached artwork for a title, optionally one kind |
| GET | /library/artwork/{id} | Locally cached artwork bytes (authenticated) |
| POST | /library/metadata-jobs | Start batch metadata/artwork job {mode: all\|missing-covers\|metadata-only\|artwork-only\|selected, titleIds?, force?}; 202 job |
| GET | /library/metadata-jobs | Batch jobs, newest first |
| GET | /library/metadata-jobs/{id} | One batch job with progress counts |
| GET | /library/metadata-jobs/{id}/items | Per-title job items (status filter, limit, offset) |
| POST | /library/metadata-jobs/{id}/pause\|resume\|cancel\|retry-failed | Control a batch job; 202 job |
| GET/POST | /library/metadata-settings | Provider priority, auto-retrieve-missing (opt-in, default off), concurrency/timeout/rate-limit settings |
| GET | /title-updates/summary | Downloads availability/free bytes, checked/local/compatible/unknown game counts, pending/failed downloads, activeJobId |
| GET | /title-updates/games | Manager games list: search, filter=all\|compatible\|unknown\|local\|unchecked |
| GET | /title-updates/titles/{titleId} | Bases, local catalog updates, discovered/staged updates with computed compatibility, check state |
| POST | /title-updates/titles/{titleId}/check | Start a single-title check job; 202 job |
| POST | /title-updates/check | Start a check job {titleIds? or all}; 202 job |
| POST | /title-updates/download | Start a download job {updateIds, confirm?, allowUnknown?}; 202 job |
| POST | /title-updates/download-plan | Dry-run bulk plan {mode: latest-compatible\|all-compatible, scope: selected\|all, titleIds?}; plan with planHash, counts, totalBytes, skipped reasons, games/updates. Unknown/incompatible never selected |
| POST | /title-updates/download-plan/confirm | Confirm a previewed plan {mode, scope, titleIds?, planHash}; 202 job, 409 plan_changed/nothing_to_download |
| POST | /title-updates/retry-failed-downloads | Retry all failed compatible downloads; 202 job, 409 nothing_to_download |
| GET | /title-updates/jobs | Title update jobs, newest first (percent -1 when indeterminate, etaSeconds -1 when unknown, unknownSizeItems) |
| GET | /title-updates/jobs/{id} | One job with progress counts and byte/speed totals |
| GET | /title-updates/jobs/{id}/items | Per-title/per-update job items with name, tuNumber, provider, filename, errorMessage |
| POST | /title-updates/jobs/{id}/pause\|resume\|cancel\|retry-failed | Control a title update job; 202 job |
| POST | /title-updates/updates/{id}/verify | Rehash and header-check a staged download |
| GET | /title-updates/imports | Files waiting in /downloads/imports and availability |
| POST | /title-updates/import | Import one file by basename into staging; 201 update |
| GET/POST | /title-updates/settings | XboxUnity/Internet Archive opt-ins, archive allowlist, autoDownloadCompatible opt-in (default off), downloads availability, XboxUnity provider state |
| GET | /conversion/summary | Workspace/output/downloads availability and free bytes, route availability, settings, Compressatorium state (no token), stats |
| GET | /conversion/sources | Convertible packages (search, format=god\|iso\|xex\|zar) with per-source routes |
| POST | /conversion/plan | Dry-run plan {packageIds, route} with estimates, output names, conflicts and warnings |
| POST | /conversion/jobs | Start a conversion job {packageIds, route, verify}; 202 job |
| GET | /conversion/jobs | Conversion job history, newest first |
| GET | /conversion/jobs/{id} | One job with progress aggregates |
| GET | /conversion/jobs/{id}/items | Per-disc items with status, bytes, speed, SHA-256 and error message |
| POST | /conversion/jobs/{id}/pause\|resume\|cancel\|retry-failed | Control a conversion job; 202 job |
| GET | /conversion/outputs | Outputs inventory with format, route, provenance, SHA-256 and verified flag |
| GET | /conversion/titles/{titleId} | Conversion sources and previous results for one title |
| GET | /conversion/imports | Original ISOs waiting in /downloads/imports with detected format and match |
| POST | /conversion/import | Import one original ISO by basename into /output/originals; 201 output |
| POST | /conversion/settings | Partial update: concurrency, CPU/memory limits, auto-verify, Compressatorium config (token write-only) |
| POST | /conversion/compressatorium/test | Test Compressatorium; returns version and capabilities |
| GET | /providers | Provider settings without secrets, provider health, plus artwork cache usage/limit |
| POST | /providers/{name} | Save provider enablement/config (RomM: allowExternalArtwork opt-in; Xbox CDN: allowLegacyHttpArtwork opt-in, default off); secret is write-only |
| POST | /providers/{name}/test | Test an enabled provider connection |
| POST | /providers/cache | Set artwork cache limit in MiB |
| GET | /library | Filtered package items and total |
| GET | /library/issues | Same page contract restricted to findings |
| GET | /library/packages/{id} | One visible package by positive decimal catalog ID |
| GET | /library/games/{titleId} | Eight hex digits return titleId, bases, related, updateVersions and matches |
| GET | /scans | Recent jobs in items, up to 100 |
| POST | /scans | Required boolean full, optional allowEmpty, acceptMount and mountConfirmation. Returns 202 and job |
| GET | /scans/{id} | Job by positive decimal ID |
| POST | /scans/{id}/cancel | Request cancellation of this running job |
| GET | /logs | Recent in-memory items with at, action and status |
| GET | /settings | Read-only version, storage, library policy and secure flag |

List routes accept limit (1–500, default 50), offset (default 0), search, kind (including games and other), format, validation, contentType and titleId (eight hex digits each). Sort with `sort=name|size|kind|title_id|validation|id` and `desc=true|false`. Default results cover present packages. Request `missing=true` separately for missing rows. Send each parameter once.

Package fields include id, name (effective display name), originalName, canonicalTitle, userTitle, metadataProvider, coverArtworkId, publisher, kind, format, contentType, titleId, mediaId, contentId, titleHint, typeHint, disc, discs, version, baseVersion, tuNumber, size in bytes, modifiedAt, validation, issues, legacyCache, updateConfirmed and missing. Directory hints are provisional. Missing metadata may be empty or zero. Matches pair baseId and updateId with compatibility and reason. Unknown evidence stays unknown. No result authorizes installation.

Poll the job returned by POST with `{"full":false}` for incremental scans or `{"full":true}` for a full read. Jobs expose id, full, status, started, durationMs, seen and an optional error code. Status progresses from running to completed, failed, interrupted or canceled. For a verified replacement send acceptMount true with the latest dashboard mountConfirmation. Only send allowEmpty true after separately verifying an intentionally empty library.

Clients should handle 400 for invalid input, 401 for authentication, 403 for request protection, 404 for unavailable records, 405 for unsupported methods, 409 for conflicts, 415 for content type, 429 for throttling and 5xx for service errors. Refresh session state on expiry. Never automatically retry an approval.
