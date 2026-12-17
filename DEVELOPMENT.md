# GODsend 360 Enhanced development guide

## v1.0.0 stable (schema 8)

Final milestone: Compressatorium capability fix (upstream tool id
`rom_converto` provides `zar_compress` from v4.6.0), chained
conversions from outputs/imports, searchable output inventory with
re-verify and safe removal, original ISO acquisition with a
separate Internet Archive allowlist, unified Jobs page, UI polish,
fork documentation and production deployment configuration.
Stable publication: main only, approval gate, tags `v1.0.0`,
`latest` and `sha-<commit>` at one verified digest.

## Phase 5C Conversion Workshop and Compressatorium (version 0.7.0 preview)

Phase 5C adds conversion to the Enhanced NAS without weakening the
read-only library boundary. Schema 7 adds `conversion_jobs`,
`conversion_job_items` and `conversion_outputs`; back up the closed
database before upgrading. Sources are read from `/library` (read-only)
and `/downloads/imports`; temporary files go to the new writable
`/workspace` mount and completed results to `/output`
(`NAS_WORKSPACE`/`NAS_OUTPUT` in Compose, `-workspace`/`-output` flags,
`NAS_WORKSPACE_DIR`/`NAS_OUTPUT_DIR` environment overrides). Without
`/workspace` or `/output`, conversion is disabled with a clear status
while the library, metadata and title updates keep working. Outputs
are never overwritten and every item runs free-space prechecks.
Sizing: workspace at least the largest game times concurrency, output
at least the converted portion of the library (reconstructed ISOs are
full disc size).

The converter is native Go; no external binaries are bundled. Routes
implemented and tested with synthetic fixtures: GOD to reconstructed
ISO (game partition at the XGD3 offset, zero-filled prefix, not
bit-perfect, not the original, not a Redump match, video/security
partitions unrestorable), GOD to extracted XEX, ISO to GOD (unsigned
header like iso2god-rs output, trimmed to the last used sector), ISO
to extracted XEX, ISO to trimmed XISO, extracted XEX to XISO (native
XDVDFS builder) and extracted XEX to GOD via an intermediate XISO.
ISO to ZAR has no native writer and exists only through the optional
Compressatorium provider (`zar_compress` capability), with outputs
recorded `verified=false`. Format taxonomy: `god`, `iso-original`,
`iso-reconstructed`, `xiso-trimmed`, `xex-extracted`, `zar`;
reconstructed images are always labelled as such.

Jobs form a persistent queue with one active job; item concurrency
defaults to 1 and caps at 4, a CPU limit caps effective concurrency
and a memory soft limit bounds buffering. Pause cancels the in-flight
item and discards its partial output; resume restarts that item.
Cancel and retry-failed are supported, restart marks a running job
interrupted for retry, and items report bytes, speed and ETA with
history/logs keeping error kinds, messages and notes. Multi-disc
titles convert as per-disc items with provenance and are never merged.
A GOD source is fully hash-verified before conversion; outputs get a
structural verification pass plus a recorded SHA-256 (ZAR excepted,
unverified). Original ISOs import from `/downloads/imports` to
`/output/originals` with catalog matching; ownership of a file is not
treated as authorization to redistribute it, and Internet Archive
acquisition of originals is deferred (the IA provider stays
title-update only).

Tool evaluation (nothing bundled): iso2god-rs (MIT) reached native
parity instead of bundling; extract-xiso (modified BSD) not bundled,
with its rewrite rename hazard noted as a further reason to keep it
away from the library; rom-converto (MIT) not bundled, keyless builds
considered and embedded-keys builds rejected, no key material shipped;
GOD2ISO (CC BY-SA, Windows/.NET GUI fork) rejected. Compressatorium
(pacnpal, no published license) is an optional, disabled-by-default,
operator-run external provider over its documented REST API with token
auth (upstream auth is off by default, so operators must enable it;
the token here is write-only and never returned or logged). It works
on shared-volume `file_path` references only, has no GOD mode, and
path mappings restrict local roots to `/workspace` and `/output`,
never `/library`. It is mock-tested only and needs live validation.

API surface is `/api/v1/conversion` (summary, sources, plan, jobs and
job items/control, outputs, per-title sources/results, imports/import,
settings, compressatorium/test); see
[docs/nas/conversion-workshop.md](docs/nas/conversion-workshop.md) for
the conversion matrix, endpoint table and limitations (extracted XEX
at the library root refused, ISO probe cap 500, one active job, ZAR
unverified). Nothing installs, activates or transfers content to a
console, and source packages, signatures, licensing and DRM are never
modified.

## Phase 5B.1 Bulk title-update downloads (backend, version 0.6.1 preview)

Phase 5B.1 builds on the Phase 5B Title Update Manager below without a
schema change. Bulk downloads go through a dry-run plan
(`POST /title-updates/download-plan`): mode `latest-compatible` picks
the highest TU number per distinct base edition (media ID + base
version), `all-compatible` picks every missing compatible update;
scope is `selected` (explicit catalog titles, at most 10000) or `all`.
Already downloaded, already local (catalog update with the same
media + TU number or ContentID), duplicate-content, unknown and
incompatible candidates are skipped and counted; unknown/incompatible
updates are never selected in bulk flows. The plan carries a SHA-256
hash over mode, scope, scoped titles and chosen updates; confirming
recomputes the plan and refuses with `plan_changed` if anything
changed, so the operator downloads exactly what was previewed.
`POST /title-updates/retry-failed-downloads` retries every failed
update that is currently compatible with an enabled provider.
Jobs report percent (indeterminate `-1` for unknown-size downloads),
ETA seconds and unknown-size item counts; job items carry the game
name, TU number, provider, filename and a human error message.
The `autoDownloadCompatible` setting (off by default) stages the
latest missing compatible update for successfully checked titles
after a check job finishes; it silently skips when downloads are
unavailable, providers are disabled, another job is active or the
engine is closing. Staging remains `/downloads` only; nothing is
installed or activated and the library stays read-only.

## Phase 5B Title Update Manager (backend, version 0.6.0 preview)

The Title Update Manager discovers updates for catalog titles, stages
explicitly requested downloads under a separate writable `/downloads`
area (`-downloads` flag, `NAS_DOWNLOADS_DIR` environment override,
`NAS_DOWNLOADS` bind mount in `compose.nas.yml`) and validates package
headers. It never installs or activates an update, never writes to the
read-only library or a console, and never modifies packages, signatures
or licensing. When `/downloads` is absent or unwritable, downloads and
local imports are disabled with a clear status while checks, metadata
and the library keep working.

Verified provider evidence (live, read-only, 2026-12-17; sanitized
fixtures in tests):

- **XboxUnity** `TitleUpdateInfo.php?titleid=<TITLEID>` returns JSON with
  string leaves: `Version` is the TU number, `BaseVersion` is 8-hex,
  `Size` is KiB exactly, and `hash` is the package ContentID (header
  SHA1 at 0x32C), not a whole-file hash. Type 2 with empty updates means
  no updates, not an error. Requests take about 11 s, so check jobs are
  sequential (concurrency 1), timeouts are at least 45 s and results are
  cached in SQLite, with failure backoff so a failing endpoint is not hammered per title. Downloads use `TitleUpdate.php?tuid=<id>`, preserve
  the `tu<base>_00000000` Content-Disposition filename after path
  sanitization, and have no Range support, so pausing cancels the
  in-flight item, removes its `.part` file and restarts it on resume.
- **Internet Archive** is limited to an operator allowlist of item
  identifiers. Metadata comes from `archive.org/metadata/<id>`; unknown
  ids return `{}`. Restricted items (`access-restricted-item`) and
  private files are skipped entirely, no credentials are ever sent, and
  downloads redirect only within `archive.org`/`*.archive.org`. Only
  TU-like files whose path or filename encodes the Title ID are listed
  for a game; Media ID and TU number are confirmed by header validation
  after download, so compatibility is usually unknown beforehand.
- An official-source provider is interface-only and deferred: none was
  verified live.

Enablement is opt-in and off by default: XboxUnity title updates require
both the XboxUnity metadata provider and the separate title-update
opt-in; Internet Archive requires its own opt-in plus a non-empty
allowlist. Settings persist in `app_settings`; there are no TU secrets.

Real TU packages carry content type `000B0000`, ContentID at 0x32C,
Media ID at 0x354, execution/base version at 0x358/0x35C, Title ID at
0x360 and a `TUPD` tag at 0x971A whose second word packs
`(TU number << 8) | base version` with a zero first word. The scanner
now decodes that packed form into `Item.TUNumber` (the legacy plain-word
form remains a fallback when the first word is nonzero), and
compatibility requires a confirmed TU with positive TU number plus
title, media and base-version match; the TU number need not exceed the
base version. `00005000` is not a TU type.

Schema 6 adds `title_update_checks`, `title_updates`,
`title_update_jobs` and `title_update_job_items` (one active job,
restart reconciliation, pause/resume/cancel/retry-failed). Compatibility
is computed on read against catalog bases, never stored. Downloads are
explicit update IDs only: compatible updates may download, unknown
compatibility needs an explicit per-request override, incompatible
updates never download, and batches over one need confirmation.
Streaming enforces a 2 GiB cap and declared sizes, hashes while
copying, checks free space (size plus 64 MiB margin when known),
validates the header against candidate evidence, detects duplicates by
ContentID/SHA-256, and atomically renames `.part` files into
`/downloads/title-updates/<TITLEID>/` with symlink/traversal rejection.
Local imports come from operator-placed files in `/downloads/imports`
(basename only, header-validated, provenance `local-import`). A verify
action rehashes staged files. Local TU detection reuses catalog
`kind=update` packages read-only.

## Phase 5A.1 provider fixes and batch artwork retrieval

Real-world TrueNAS testing of 5A found three provider failures, diagnosed
against live endpoints on 2026-12-17 with Title IDs 5345080E, 415608C3 and
57520828 (read-only; sanitized fixtures in tests, no live bodies committed):

- **XboxUnity** `malformed_response`: cover rows carry `rating` as a string
  or null and artwork URLs as plain HTTP on `assets.xboxunity.net`; the same
  paths serve JPEG over HTTPS. Parsing now accepts string/number/null
  ratings and hex/decimal/numeric Title IDs, upgrades artwork URLs to HTTPS
  only for trusted XboxUnity hosts, and returns partial results instead of
  discarding covers when the title lookup fails (or vice versa). The service
  is slow (~11 s/request observed); batch concurrency/timeouts account for it.
- **Xbox CDN** `provider_unavailable`: the queried catalog host dropped
  HTTPS. The frozen legacy catalog at `catalog.xboxlive.com` still answers
  (Atom feed, decimal `live:titleId`, relationship type 33 is box art), and
  predictable `download.xbox.com` box-art paths still serve images, but that
  host is HTTP-only and the direct CoverArt endpoint is discontinued (404).
  Direct cover retrieval is independent of the catalog request; missing
  titles, unavailable service, malformed responses and network failures are
  distinguished; failure backoff (1m-30m) and provider health reporting mark
  the provider as legacy. Plain-HTTP artwork is a separate operator opt-in,
  "Allow legacy HTTP artwork" (`allowLegacyHttpArtwork`, persisted per
  provider, off by default): with it off, Xbox CDN returns HTTPS catalog
  metadata only, HTTP artwork candidates are dropped with a
  `legacy_http_artwork_disabled` warning and a blocked cover fetch reports a
  typed `provider_disabled` error naming the setting. With it on, plain HTTP
  is permitted for the exact `download.xbox.com` host only, with host
  allowlist, public-IP pinning, default-port rule, redirect revalidation,
  no credentials over HTTP, and bounded JPEG/PNG re-encoding in the cache.
  Existing Xbox CDN users must enable the opt-in to keep fetching covers.
- **RomM** covers not cached: search is now restricted to the resolved
  Xbox 360 platform, local `path_cover_large`/`path_cover_small` artwork is
  fetched authenticated (subpath-aware, login-page responses detected),
  WebP covers (lossy/lossless/alpha stills, via `golang.org/x/image/webp`)
  are decoded and re-encoded to JPEG/PNG in the cache; only
  animated/malformed WebP falls back to its PNG/JPEG sibling, then reports
  `unsupported_media` rather than silent success. An explicit opt-in
  external-artwork fallback may fetch the third-party URL RomM reports,
  never with RomM credentials. Metadata-only outcomes are partial, never
  complete success.

A persistent batch metadata/artwork job (schema 5 `metadata_jobs` /
`metadata_job_items`, foundation for the Phase 5D unified queue) processes
each unique title once in modes all / missing-covers / metadata-only /
artwork-only / selected, with progress counts, pause/cancel/retry-failed,
restart reconciliation, configurable provider priority, conservative
concurrency (default 2), rate limiting and retry backoff. Optional
auto-retrieve of missing covers after scans is opt-in and off by default.
Manually imported/selected artwork is never overwritten by provider refresh.

Games mode respects collection filters (`collection=all|god|iso|xex|xbla`);
base packages are filtered before grouping, so XBLA titles no longer appear
in the GOD collection. Covers render in a portrait area with
`object-fit: contain`.

## Phase 5A artwork, metadata and logical grouping

The library presents two modes over the same physical packages: **Games**
(one card per logical edition, grouped by authoritative Title ID plus
edition evidence such as cleaned name and region tag) and **Packages**
(individual records). Editions that cannot be told apart reliably stay
separate and are flagged ambiguous; multi-disc sets report missing discs.
Statistics distinguish playable titles, physical packages, editions and
titles represented only by related content. Grouping is presentation only:
nothing is merged, renamed or modified in the read-only library.

Display names resolve user correction, then provider canonical title, then
the cleaned scanned name (disc/region/format suffixes stripped); the
original package name and provider provenance are always retained.
Corrections live in overlay tables (schema 4) and survive rescans.

Optional metadata/artwork providers (XboxUnity, RomM, Xbox CDN, local
import, placeholder fallback) are **disabled by default** and only run on
explicit per-title refresh or connection test. Provider traffic uses
per-provider host allowlists, validated DNS destinations, redirect
revalidation and credential stripping across hosts. Downloaded artwork is
validated and re-encoded (JPEG/PNG/WebP input, stored as JPEG/PNG), cached content-addressed under
`/data/library-index/artwork` with a configurable size limit, and served
locally to authenticated browsers; browsers never contact providers.
Provider secrets are stored only in the private catalog, sent only as
headers to the configured host, and never returned by the API.

## Phase 4 deployment and comparison

[Deployment](docs/nas/deployment.md) · [Registry controls](docs/nas/registry.md) · [Console contract](docs/nas/xbox.md). The dedicated image embeds the NAS client and runs a static Go process. A TLS boundary checks direct or mutually authenticated proxy access. Authenticated requests can explicitly list one operator-pinned console. The inventory lives in memory. The planner reopens selected catalog sources through rooted APIs and returns advisory results only. No transfer worker or console write route exists.

## Phase 3 architecture

[Build, security, API and screenshots](docs/nas/README.md). The Linux godsend-nas command embeds src/nas-web and owns TLS, shutdown and exclusive service startup. internal/nas enforces authentication and projects filtered catalog queries into HTTP responses. services/library owns SQLite, filesystem checks and cancellable scan jobs independently of HTTP. The legacy server remains separate.

The first milestone is **offline inventory**. The scanner runs independently of the legacy server, Electron, Aurora and FTP. It must work on an unchanged RomM tree, including a game folder containing multiple discs, DLC and updates. Never use the existing Transfer directory as the NAS library.

## Try the scanner

From the repository root with Go 1.26.12 or newer, run against a disposable synthetic directory. Keep paths and output private. The example uses an empty ISO placeholder to exercise discovery.

```sh
cd src/server
fixture=$(mktemp -d)
mkdir -p "$fixture/Example"
touch "$fixture/Example/Disc 1.iso"
go run ./cmd/library-scan "$fixture"
```

[The CLI](src/server/cmd/library-scan) emits a JSON array from [the scanner](src/server/services/library). Supply a trusted directory root. The scanner keeps paths relative and treats ISO and XEX extensions as hints. For package files it reads a bounded common XContent header, including raw version and disc fields where available. The raw version is not necessarily a human-readable TU number. Content type 000B0000 identifies an installer, so treat any update classification as provisional. See [Xenia's content types](https://github.com/xenia-project/xenia/blob/master/src/xenia/xbox.h).

For a GOD pair, size includes the header and recognized data segments. Review `Issues` before counting records. A duplicate candidate indicates matching header data, not a byte-for-byte comparison of payloads. Treat the entire report as sensitive even when individual records have no sensitivity flag. The scanner does not extract games, verify signatures or walk STFS and SVOD hash trees. A filename, a matching directory or readable metadata alone cannot prove that a package is complete, authentic, licensed or compatible. No installation decision should be based on this output alone.

### Reading the inventory

Each JSON item has a slash-relative `Path`, `Kind`, hexadecimal IDs and content type when available, a display name, disc numbers, raw unsigned package version, logical byte size, sensitivity flag and issues. Zero or empty metadata can mean unknown. Keep all output private, including paths for saves. The chosen root is a trusted operator input. Use a stable read-only mount with no unrelated nested mounts.

- Inspect at most 0x9726 prefix bytes per regular file and up to four 28-byte ISO descriptor probes. Parse shared LIVE, CON and PIRS metadata. Header fields take precedence over the parent directories. An installer (000B0000) is labeled `update` as a candidate only. Version alone cannot establish compatibility. The [XContentType reference](https://github.com/xenia-project/xenia/blob/master/src/xenia/xbox.h) differs from some legacy FTP labels.
- GOD size includes the header and regular DataNNNN files. The scanner checks for a sibling directory, nonempty segments and gaps starting at Data0000. An orphan record uses the expected header path. Check nonzero declared SVOD file counts and combined lengths. Missing trailing segments without declarations can escape detection.
- A duplicate candidate shares a SHA-256 digest of the inspected prefix. No payload comparison is performed. Each path remains separate. Any scan I/O failure aborts the inventory.

## Persistent offline catalog

The CLI still prints an array when called with just a root. Add `-data` to maintain an index and print a scan report instead. The scanner runs as a separate process and requires no service, network, provider keys, or console. This example uses only generated placeholders. Run it in `src/server`.

```sh
data=$(mktemp -d)
root=$(mktemp -d)
touch "$root/sample.iso"
go run ./cmd/library-scan -data "$data" -progress "$root"
go run ./cmd/library-scan -data "$data" "$root"
go run ./cmd/library-scan -data "$data" -full "$root"
```

An empty ISO is an unsupported candidate. The second scan reuses its classification. The third rereads headers and probes, without hashing entire packages. Progress goes to stderr. The final JSON includes generation, start time, duration in nanoseconds, records seen, header reuse, additions, modifications, moves, newly missing paths, restorations and records with issues. Reuse counts headers even when a segment changed. Diagnostics can overlap. Read errors return a nonzero exit and leave the preceding generation available. The Go API returns partial progress and an error. Only successful reports persist.

### Storage and migrations

Supply a trusted, private, persistent application directory such as `/data` on a local filesystem supporting SQLite locking. Keep the database and its journal on the same volume. The embedded SQLite driver uses wazero and builds with CGO disabled. The server and existing container entry point are unchanged.

| Schema version | Tables and behavior |
| --- | --- |
| 1 | `catalog` binds the singleton to an absolute root, Unix device/inode and generation. `packages` stores an integer ID, unique slash-relative path, kind, title_id, format, validation, name, logical size, duplicate and missing flags, and the complete Item JSON in body. Indexes support title and kind lookups by presence. |
| 2 | `scans` stores the successful report JSON keyed by generation. A presence/validation index supports reports. |
| 3 | scan_jobs records progress and terminal outcomes. A partial unique index limits running jobs. |
| 6 | Phase 5B title updates: `title_update_checks`, `title_updates`, `title_update_jobs` and `title_update_job_items` with a partial unique index allowing one active job. Provider refs are opaque IDs; compatibility is computed on read. |
| 5 | Phase 5A.1 batch jobs: `metadata_jobs` and `metadata_job_items` with a partial unique index allowing one active job. Settings reuse `app_settings`. |
| 4 | Phase 5A overlays: `title_metadata` (canonical/user titles and provider provenance), `package_metadata`, `provider_config`, `app_settings` and `artwork` cache index. Scanned package rows are never rewritten by corrections. |

On opening `library-index/catalog.sqlite`, the driver applies pending SQL in order and advances `PRAGMA user_version` within one transaction. It refuses newer schemas or a different root. Add future migrations at the end of the list, preserve old fixtures and test upgrades. Back up the closed database before upgrades. Downgrades require restoring the matching backup. The index contains private paths and metadata in plaintext. On Linux the catalog requires an owner-only directory (0700) and enforces 0600 on the database, rollback journal and WAL/SHM sidecars. Keep application data and its parent under trusted control. Protect backups.

### Publication and recovery

1. Snapshot the catalog in a short transaction. Walk the rooted tree without holding the database connection. Queries continue to see the last committed inventory. Only one scan per Index runs at once.
2. Reuse active headers when path, device/inode, byte size and nanosecond modification time match. Linux also checks change time for headers and GOD segments, catching rewrites that restore modification time. A metadata-only change can also cause a refresh. Restat GOD segments and recompute structural and duplicate diagnostics every time. Explicit full mode handles same-stat rewrites. Segment rewrites invisible to all available stat fields require separate digest verification. Memory scales with record and segment counts, including retained missing entries, independent of payload size.
3. Keep IDs for paths, including restored paths. Infer a move to a new path only for a unique active file identity with matching fingerprint and bounded header digest and absent original path. Ambiguous moves and cross-device copies can appear as missing plus added. A path replacement can change metadata while retaining its row ID. Treat IDs as catalog handles, never proof of byte identity.
4. Compare the committed generation inside an immediate write transaction. A stale scanner returns ErrBusy. Publish changed rows, mark missing paths, record the report and advance the generation atomically. Cancellation and failed writes roll back. Reads may briefly wait during publication. No automatic purge occurs.
5. Unreadable or absent roots abort. A changed Unix mount identity requires `-accept-mount`, which forces fresh reads. Zero records independently require `-allow-empty`. Confirm the mount before either option. A partially available tree on the same mount can resemble real deletions, so missing rows remain queryable. Non-Unix systems lack the Unix identity check and header reuse. Use stable canonical paths and separate read-only library and private writable data mounts without nested mounts or aliases. Do not let untrusted users modify either mount during scans.

### Internal queries and updates

Use `library.Open(dataDir, root)`, defer Close, and call Scan with a context and Options. LastScan returns the last committed report. The read-only Catalog interface exposes Query, Game and Stats. The NAS API uses separate filtered projections. Query defaults to 50 results, caps pages at 500, supports offset, descending order and sorting by path, name, size, title_id, kind or validation. Search matches literal substrings in name, path and title ID with ASCII case folding. Combine kind, hex content type, title ID, format and validation filters. Use Missing for missing rows only. Filter validation by `duplicate-candidate` or `incomplete` to investigate findings. Stats includes active counts, byte totals, kinds and missing counts.

Game uses authoritative Title IDs and preserves each path, edition, disc and Media ID as a separate record. Unknown IDs remain searchable outside groups. Related content is association only. Legacy Cache/TU filenames are hints. A complete TUPD prefix identifies update metadata. Potential compatibility requires trusted metadata, a confirmed TUPD tag with a positive TU number, matching title and media, and matching base version; the TU number need not exceed the base version. Known mismatches can be incompatible. Missing evidence, conflicts or unconfirmed installers yield unknown. Distinct versions are reported without activation or automatic selection. Large groups above 100,000 pair comparisons require paginated inspection.

### Evidence and trust limits

Discovery starts at `discovered`. Format checks can establish `structurally-valid`, and readable fields can establish `metadata-validated`. Diagnostics distinguish `invalid`, `incomplete` and `unsupported`. Matching bounded header digests, total size and segment count yield `duplicate-candidate` only. Never merge based on a Title ID or a matching header.

The optional Go function `Verify(ctx, root, item, expected)` streams one selected record against operator-trusted SHA-256 hex digests keyed by relative file path, including all GOD segments. It returns an `integrity-verified` copy only for a complete match. This evidence is intentionally ephemeral. No automatic payload hashing, signature verification, internal STFS/SVOD hash-chain validation or license checks occur. Directory hints and filenames never authorize installation. Keep all inventory, saved games and profile metadata private.

ISO recognition probes XDVDFS descriptors and does not extract embedded executables or establish console generation. XEX2 execution records and XBE certificates must fit the bounded prefix. Obscure or encrypted metadata, opaque cache updates, localization variants and unknown editions can remain unresolved. A zero numeric field or empty string represents unavailable metadata. No remote enrichment occurs.

## Repository audit

Paths in this table are relative to [src/server](src/server) unless noted.

| Area | Existing capability | Decision for the NAS application |
| --- | --- | --- |
| Go server | `main.go` wires the download pipeline, caches, HTTP and pending FTP recovery. `interfaces/http/router.go` registers game, content and management operations. `middleware.go` wraps handlers for panic recovery. | Create a separate NAS entry point with an explicit route list. Starting legacy services can resume pending transfers. The existing LAN API lacks general authentication and exposes state-changing operations, including GET requests. Do not proxy it to a browser. |
| Local games | `services/local/scanner.go` lists top-level ISO basenames under Transfer. `infrastructure/helpers.DetectGodStructure` returns the first candidate it finds. | Keep both legacy contracts. The NAS needs recursive discovery, all package siblings, diagnostics and stable identity per relative path. |
| Xbox formats | `infrastructure/helpers.ParseXboxHeader` and `services/content.parseXboxHeaderBytes` check LIVE, PIRS and CON magic and read big-endian content type and Title ID at 0x344 and 0x360. `utils/iso2god.go` reads XDVDFS and executable metadata and writes GOD. | Reuse field knowledge and isolate bounded reads. The legacy content name map labels 00000001 as DLC and 00009000 as DLC, which would misclassify saves and avatar items. Never invoke conversion or the profile extraction and save rewriting paths in `services/saves` during inventory. |
| FTP | `infrastructure/ftp/client.go` offers per-host locking, retries, progress, tree transfers and pending job files. `manager.go` tracks jobs in memory and provides broad file operations, including delete and rename. | Adapt the connection and progress code behind a constrained interface. Plain FTP exposes credentials on the network. Upload uses STOR, which can overwrite targets. Automatic retry of a partially written tree is unsafe. |
| Desktop | [React renderer](src/electron-app/renderer/App.tsx) calls `window.godsendApi` through preload and Electron IPC. Playwright specs exercise desktop flows. | Reuse presentation components where separable. Replace IPC, process management and desktop filesystem access with a typed, same-origin client. |
| Aurora | [Lua menu](aurora-scripts/menu.lua) and [services](aurora-scripts/services.lua) use browse, trigger, queue and status endpoints keyed largely by game name. | Preserve existing protocols. Add a separately authorized catalog adapter using opaque item IDs. A title string cannot identify a disc or authorize a transfer. |
| Containers | [Dockerfile](Dockerfile) builds the headless Go server for Alpine, runs as UID 1000 and exposes 8080. [Compose](docker-compose.yml) mounts /data and includes FlareSolverr. The existing ARM64 workflow builds the solver. | Build a minimal AMD64 NAS image separately. Exclude scrapers, the solver, remote artwork lookups and external metadata services. |
| Tests | Go tests cover configuration, API/MCP mapping, TU filename heuristics, archives, ISO directory parsing and pipeline behavior. | Add synthetic tests for local inventory and trust boundaries independently of online providers. Filename heuristics cannot establish TU compatibility. |

### Parser and license review

Keep [the MIT license](LICENSE), the 2026 Nesquin notice and attribution to [ghostyshell/GODSend-360](https://github.com/ghostyshell/GODSend-360) in source and distributions. The existing Go readers are the starting point. No third-party parser is required for this milestone.

| Reference | Relevance and obligations if reused |
| --- | --- |
| [Xenia STFS container reader](https://github.com/xenia-project/xenia/blob/master/src/xenia/vfs/devices/stfs_container_device.cc) | Distinguishes STFS and SVOD volume layouts. Its [BSD three-clause terms](https://github.com/xenia-project/xenia/blob/master/LICENSE) require retention of notices, conditions and disclaimers in source and binary distributions and prohibit implied endorsement. |
| [iso2god-rs](https://github.com/iliazeus/iso2god-rs) | Reference for GOD output layout cited by the Go converter. [MIT](https://github.com/iliazeus/iso2god-rs/blob/master/LICENSE) requires retaining the copyright and permission notice for copies or substantial portions. |
| [extract-xiso](https://github.com/XboxDev/extract-xiso) | XDVDFS reference for disc images. [Custom terms](https://github.com/XboxDev/extract-xiso/blob/master/LICENSE.TXT) require attribution, no claim of authorship and acknowledgement of the warranty disclaimer. |

These are reference projects. Before importing code, pin and review the exact revision, file-level notices, embedded assets and transitive licenses. Include applicable notices in the image. Do not bundle keys or copyrighted fixtures.

## Proposed architecture and delivery order

1. **Read-only CLI and tests (Phase 1).** Discover nested files, classify likely content, inspect package metadata and check GOD sibling structure. Keep each physical package separate. Skip links and special files. Keep all operations local. Report uncertainty rather than guessing missing fields.
2. **Catalog and validation (Phase 2).** Store scan generations, relative paths, size, modification time, parsed fields and diagnostics in SQLite under `/data`. Commit a new generation only after a complete scan. Retain the previous catalog on interruption or an unavailable mount. Bound concurrency and header reads. Cache unchanged entries and offer explicit deep verification. Treat duplicate metadata as a candidate until a local byte digest confirms equality. Never deduplicate files automatically. Group by Title ID, retain edition, Media ID, disc number/count and package identity, and isolate unresolved records. Use bounded ISO/XEX inspection. Internal hash-chain verification remains future work.
3. **Authenticated browser and API (implemented).** Serve a responsive catalog, detail pages and progress from the NAS process. Deny access until an administrator is configured. Use TLS, password hashing, expiring HttpOnly secure cookies, CSRF protection, origin checks and rate limits. Keep secrets outside source, responses and logs. Use opaque IDs and escape metadata in the UI. Restrict profile-associated data and saves by default. Reject arbitrary local paths and FTP hosts. Disable external telemetry and asset fetches.
4. **Deployment and read-only previews (implemented).** Persistent scans are independent of the browser. Console snapshots and advisory plans are ephemeral. Preview revalidates package IDs and identifies capacity, compatibility and target conflicts. Strong identity evidence remains unavailable from standard FTP listings.
5. **Confirmed transfers and Aurora.** Bind explicit approval to a short-lived immutable plan and authenticated principal. Recheck the source, destination and available space immediately before writing. Require verified no-clobber semantics or refuse the transfer. Never assume an FTP existence check followed by STOR is atomic. Stream authorized GOD headers and segments or other packages directly, without ISO conversion. Verify results and flag interruptions for reconciliation before any retry. Restrict FTP to a trusted isolated LAN. Give paired Aurora clients scoped browse, plan and progress capabilities with the same confirmation policy.
6. **Release engineering.** On approved version tags after CI, build Linux AMD64, smoke-test as non-root, generate an SBOM, scan the image, include licenses and publish version and commit tags to GHCR with a recorded digest. Limit package write permissions to the release job. Keep deployment a separate manual decision.

### Target environment for a later release

For TrueNAS SCALE, configure the local address, port, service UID/GID and time zone at deployment. Mount the existing RomM library read-only at `/library` and a separate writable persistent dataset at `/data`. Grant only read and traverse access to the library. Keep indexes, logs, credentials and temporary files outside the source tree. Exclude unrelated host paths.

Use synthetic fixtures to exercise large collections, multiple discs per title and mixed content. Directory counts alone cannot establish package integrity.

### CI and acceptance criteria

Run scanner tests on pull requests and pushes using Linux AMD64 and the Go module's toolchain requirement. Gate changes on deterministic synthetic fixtures, no changes to input files, correct sibling matching, malformed and missing data handling, and path containment. Use no live NAS, console, secrets or commercial packages. Before integrating the server, require the complete Go suite, vet, race checks and a Linux build. Add migration/restart tests, browser authorization and mobile tests, then simulated FTP conflicts and interruptions before enabling each corresponding feature. Never publish images from untrusted pull requests.
