# Conversion Workshop and Compressatorium (v1.0.0)

Phase 5C adds a Conversion Workshop to the Enhanced NAS: a persistent,
queued converter that reads packages from the read-only `/library` mount
and writes results only to a writable `/output` area, using a writable
`/workspace` area for temporary files. It never writes to the library,
never installs or transfers anything to a console, and never overwrites
an existing output. The converter is native Go inside the NAS binary; no
external conversion binaries are bundled in the image. An optional,
disabled-by-default Compressatorium integration can delegate one route
(ISO to ZAR) to an operator-run external service.

All routes were implemented and tested with synthetic fixtures only.
Validate on a copy of a small part of your library before converting a
whole collection, and keep the originals until the outputs are checked.

## Upgrade and schema

v1.0.0 migrates the SQLite catalog to schema 8 (from schema 7 in v0.7.0), adding
`conversion_jobs`, `conversion_job_items` and `conversion_outputs`
(job queue, per-disc items and the outputs inventory). Before upgrading,
stop the service and back up the closed database file (and the rest of
`/data`) so the pre-upgrade catalog can be restored; do not copy the
database while the service is running. The migration runs on first
start. Existing scans, grouping, artwork and title-update data are
preserved.

## Storage mounts

| Mount | Compose variable | Flag / environment | Access | Purpose |
| --- | --- | --- | --- | --- |
| `/library` | `NAS_LIBRARY` | `-library` | read-only | Source packages. Never written. |
| `/data` | `NAS_DATA` | `-data` | writable | Catalog database, settings, artwork cache. |
| `/downloads` | `NAS_DOWNLOADS` | `-downloads` / `NAS_DOWNLOADS_DIR` | writable | Title-update staging and operator-placed imports (`/downloads/imports`). |
| `/workspace` | `NAS_WORKSPACE` | `-workspace` / `NAS_WORKSPACE_DIR` | writable | Conversion temporary files and intermediates. |
| `/output` | `NAS_OUTPUT` | `-output` / `NAS_OUTPUT_DIR` | writable | Completed conversions and imported originals (`/output/originals`). |

Graceful degradation: if `/workspace` or `/output` is absent or
unwritable, conversion is disabled with a clear status in the summary
while the library, metadata and title-update features keep working. If
`/downloads` is absent, title-update downloads and original-ISO imports
are disabled; conversion of library packages still works.

Sizing guidance:

- `/workspace` should hold at least the largest single game being
  converted (intermediates such as a built XISO can approach the source
  size), multiplied by the configured concurrency.
- `/output` should hold the portion of the library you intend to
  convert, at roughly the converted size of each title. Reconstructed
  ISOs are full disc-size images, so budget more for that route.
- Every job runs free-space prechecks for the workspace and output
  areas before starting an item and fails that item with a clear error
  instead of filling a volume. When `/workspace` and `/output` share
  one underlying storage pool (detected by filesystem identity;
  unknown identity is treated as shared), the checks are combined:
  concurrent workspace working sets, intermediate images, the
  destination staging copy and all accumulated outputs are summed
  against the pool's free space once, instead of each side passing
  separately and exhausting the pool mid-job. Estimates are
  conservative approximations, so keep headroom beyond the checks.
- Outputs are never overwritten, merged into, or renamed around. A
  name conflict is reported in the plan, rechecked at publish time,
  and the item is refused with a typed conflict; rename or remove
  the existing output outside the service if you want to redo a
  conversion.
- Publication is staged on the destination filesystem: the result
  is assembled and fsynced in a `.godsend-publish-*` staging
  directory in the destination parent, then renamed into place
  without replacing anything (`renameat2` `RENAME_NOREPLACE` on
  Linux). An interrupted publish therefore never leaves a partial
  directory under the final name; orphaned staging is removed at
  startup. GOD packages publish the `.data` directory first and the
  header last as the commit marker, with an exclusive marker file
  letting recovery roll back an orphaned `.data` (user files without
  the marker are never touched). The intended output is recorded in
  the database before publication, so a crash between the rename
  and the inventory insert is reconciled at startup: a complete
  output gains its inventory entry, a missing one clears the intent
  for a clean retry.

## Conversion matrix

| Route | Source | Target | Availability | Notes |
| --- | --- | --- | --- | --- |
| `god-to-iso` | GOD | Reconstructed ISO (`iso-reconstructed`) | Native | Game partition placed at the XGD3 offset with a zero-filled prefix. Not bit-perfect, not the original disc image, not a Redump match; video/security partitions cannot be restored from a GOD package. |
| `god-to-xex` | GOD | Extracted XEX (`xex-extracted`) | Native | GOD hash chain is fully verified first, then the game partition file tree is extracted (`default.xex` at the root). |
| `iso-to-god` | Original ISO (`iso-original`) | GOD (`god`) | Native | Unsigned GOD header (the same shape iso2god-rs produces), game partition trimmed to the last used sector. |
| `iso-to-xex` | Original ISO | Extracted XEX | Native | Extracts the game partition file tree. |
| `iso-to-xiso` | Original ISO | Trimmed XISO (`xiso-trimmed`) | Native | Keeps only the game partition, trimmed to the last used sector. |
| `xex-to-xiso` | Extracted XEX | Trimmed XISO | Native | Builds an XDVDFS image from the extracted folder. |
| `xex-to-god` | Extracted XEX | GOD | Native | Builds an intermediate XISO in `/workspace`, then converts it to GOD. |
| `iso-to-zar` | Original ISO | ZAR (`zar`) | Compressatorium only | No native ZAR writer. Available only when the optional Compressatorium provider is enabled, tested and reports the `zar_compress` capability. Outputs are recorded with `verified=false`. |

Format taxonomy used in the outputs inventory: `god`,
`iso-original` (an imported original disc image, kept distinct),
`iso-reconstructed`, `xiso-trimmed`, `xex-extracted` and `zar`. A
reconstructed ISO is always labelled as reconstructed; it is never
presented as an original.

## Jobs, queue and resource limits

- Conversions run as a persistent job queue in SQLite. One job is
  active at a time; items inside the job run with a configurable
  concurrency (default 1, maximum 4).
- A CPU limit setting caps the effective concurrency, and a memory
  soft limit bounds the converter's buffering. Raise concurrency only
  if the NAS has the CPU, memory and disk throughput for parallel
  multi-gigabyte copies.
- Pause cancels the in-flight item (partial output is discarded) and
  resume restarts that item from the beginning; completed items are
  kept. Cancel stops the job; retry-failed requeues failed items.
- Restart recovery: a job that was running when the service stopped is
  marked interrupted and can be retried; no partial output is promoted.
- Progress reporting includes per-item bytes done/total, speed and ETA,
  plus job-level aggregates. Job history and per-item logs keep the
  error kind, a human error message and notes (for example the
  reconstructed-ISO warning) after the job finishes.
- Multi-disc titles are converted per disc: each disc is its own item
  with its own provenance (title, media ID, disc number) and its own
  output. Discs are never merged into a single image.
- Verification: a GOD source is fully hash-verified before conversion.
  Each output gets a structural verification pass and a SHA-256 digest
  recorded in the outputs inventory. ZAR outputs from Compressatorium
  are the exception: they are recorded with `verified=false` because
  there is no native ZAR reader to verify them with.

## Original ISO import

Operator-placed original disc images can be imported from
`/downloads/imports` into `/output/originals`. The import detects the
format, reads title/media/disc identity where present, matches the
image against catalog titles and records it in the outputs inventory
with format `iso-original`, distinct from reconstructed images.
Importing a file you own does not by itself prove authorization to
redistribute it; the service only stores and converts what the
operator placed on the NAS. Internet Archive acquisition of original
ISOs is deliberately deferred: the existing Internet Archive provider
remains limited to allowlisted title updates, and originals enter only
through the operator-managed imports folder.

## Compressatorium integration (optional, off by default)

Compressatorium (by pacnpal) is an external compression service with a
documented REST API and token authentication. It has no published
license, so it is never bundled; the operator runs their own instance
and explicitly enables the integration. Notes from the evaluation:

- Upstream authentication is off by default; enable its token auth and
  set the token here before turning the integration on. The token is
  write-only in this service: it is never returned by the API, shown in
  the UI or logged. An empty token field on save keeps the saved token.
- The API works on shared-volume `file_path` references, not uploads.
  Path mappings translate between this service's paths and the paths
  Compressatorium sees. Local mapping roots are restricted to
  `/workspace` and `/output`; a mapping can never expose `/library`.
- Compressatorium has no GOD mode, so it is used only for the
  `iso-to-zar` route (`zar_compress` capability). All other routes stay
  native.
- The integration is disabled by default. Enabling it requires a base
  URL, a token and a successful connection test that reports the
  capability before the ZAR route becomes available.
- The client was tested against a mock of the documented API only; it
  still needs live validation against a real Compressatorium instance.

## Tool evaluation summary

External tools were evaluated as references or optional providers; none
of their binaries or code are bundled in the NAS image.

| Tool | License | Decision |
| --- | --- | --- |
| iso2god-rs | MIT | Not bundled. The native ISO-to-GOD route reaches parity (unsigned header, trimmed partition) without an external binary. |
| extract-xiso | Modified BSD | Not bundled. Native XDVDFS extraction/building instead. Note the upstream rewrite rename hazard (in-place rewrite can rename/replace the source file), one more reason not to run it against the read-only library. |
| rom-converto | MIT | Not bundled. Keyless builds were considered; builds with embedded keys were rejected outright. No key material is shipped or used. |
| GOD2ISO | CC BY-SA, Windows / .NET GUI fork | Rejected: Windows GUI tool, share-alike licensing, and its output would still be a reconstructed image rather than an original. |
| Compressatorium (pacnpal) | No published license | Optional external provider only, disabled by default, operator-run, token auth, shared-volume `file_path` access, no GOD mode. See above. |

## API

All endpoints are authenticated (session plus CSRF token on POST) under
the `/api/v1/conversion` prefix.

| Method | Route | Request or result |
| --- | --- | --- |
| GET | `/api/v1/conversion/summary` | Workspace/output/downloads availability and free bytes, route availability with reasons, settings, Compressatorium state (no token), queue/output stats |
| GET | `/api/v1/conversion/sources` | Convertible catalog packages (`search`, `format=god\|iso\|xex\|zar`) with per-source routes |
| POST | `/api/v1/conversion/plan` | Dry-run plan `{packageIds, route}`: per-item estimates, output names, conflicts, warnings, destination |
| POST | `/api/v1/conversion/jobs` | Start a job `{packageIds, route, verify}`; 202 job |
| GET | `/api/v1/conversion/jobs` | Job history, newest first |
| GET | `/api/v1/conversion/jobs/{id}` | One job with progress aggregates |
| GET | `/api/v1/conversion/jobs/{id}/items` | Per-disc items: status, bytes, speed, output name/size, SHA-256, error kind/message, attempts |
| POST | `/api/v1/conversion/jobs/{id}/pause\|resume\|cancel\|retry-failed` | Control a job; 202 job |
| GET | `/api/v1/conversion/outputs` | Outputs inventory with format, route, provenance, size, SHA-256 and verified flag |
| GET | `/api/v1/conversion/titles/{titleId}` | Sources and previous conversion results for one title |
| GET | `/api/v1/conversion/imports` | Files waiting in `/downloads/imports` with detected format and catalog match |
| POST | `/api/v1/conversion/import` | Import one original ISO by basename into `/output/originals`; 201 output |
| POST | `/api/v1/conversion/settings` | Partial update: concurrency, CPU limit, memory limit, auto-verify, Compressatorium enable/base URL/token (write-only)/path mappings |
| POST | `/api/v1/conversion/compressatorium/test` | Test the configured Compressatorium instance; returns version and capabilities |

## Limitations

- Reconstructed ISOs are not bit-perfect and never will be: GOD
  packages do not contain the video/security partitions, so those
  regions are zero-filled. Keep originals if disc-image fidelity
  matters.
- An extracted XEX tree whose `default.xex` sits at the library root
  (no enclosing game folder) is refused as a source, because the tree
  boundary cannot be determined safely.
- ISO source probing is capped at 500 candidates per listing.
- One conversion job is active at a time; further work waits in the
  queue.
- ZAR output depends entirely on the external Compressatorium
  provider, is recorded unverified, and the integration is mock-tested
  only until validated against a live instance.
- Pause discards the in-flight item's partial output; resume restarts
  that item rather than continuing mid-file.
- Nothing here installs, activates or transfers content to a console,
  modifies source packages, or touches signatures, licensing or DRM.
  Converted GOD packages carry an unsigned header, like iso2god-rs
  output.


## Compressatorium capabilities (v1.0.0)

Compressatorium reports tool plugin ids from `GET /api/tools`.
The Xbox trim tool id is `xiso` (mode `xiso_rewrite`). ISO to ZAR
is provided by the `rom_converto` tool (mode `zar_compress`),
added in Compressatorium v4.6.0. Earlier GODsend versions looked
for a `zar` tool id, so ZAR stayed grayed out against a working
v4.6.0 instance; v1.0.0 maps the real tool ids.

The workshop shows each capability as connected, configured,
available or unsupported, with a reason when unavailable:
unsupported version, tool reported unavailable (missing binary or
prerequisites), missing path mapping, invalid credentials, or
provider unavailable. Provider selection (Native or
Compressatorium) is offered per route where both exist. Route
availability refreshes after saving settings or testing the
connection.

TrueNAS configuration: run Compressatorium as its own app with a
dedicated staging dataset mounted as one of its volumes. Mount
that same dataset into GODsend under its workspace or output area
and add the path mapping (GODsend local path to Compressatorium
remote path) in the workshop settings, then run the mapping and
connection tests. Never share the original library with
Compressatorium. Neither app needs privileged mode or Docker
socket access.

Manual live-test procedure (not automated): with Compressatorium
4.6.0 or newer running and the staging dataset shared both ways,
save the URL and token in GODsend, test the connection, and
confirm both ISO to XISO (external) and ISO to ZAR show available.
Convert one small ISO to ZAR, watch the job in the Jobs page, and
confirm the `.zar` output appears in the output inventory with
provenance. Cancel a second job mid-run and confirm the external
job stops. Record the Compressatorium version shown in GODsend.

## Chained conversions and outputs (v1.0.0)

Completed outputs and imported original ISOs can be selected as
sources for later conversions without moving them into the
library, for example GOD to reconstructed ISO to ZAR, or extracted
XEX to XISO. Provenance chains are preserved. The output inventory
is searchable, shows game, Title ID, Media ID, disc, edition and
state (present, missing or modified), and supports re-verify,
convert again, and safe removal of generated outputs only with
explicit confirmation. Original, reconstructed, trimmed and
extracted formats stay clearly separated. Conversion progress
reports stages: Preparing, Validating source, Converting,
Verifying, Publishing, Completed.
