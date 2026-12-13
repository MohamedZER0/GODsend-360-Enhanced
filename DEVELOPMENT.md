# GODsend 360 Enhanced development guide

The first milestone is **offline inventory**. The scanner runs independently of the legacy server, Electron, Aurora and FTP. It must work on an unchanged RomM tree, including a game folder containing multiple discs, DLC and updates. Never use the existing Transfer directory as the NAS library.

## Try the scanner

From the repository root with Go 1.24 or newer, run against a disposable synthetic directory. Keep paths and output private. The example uses an empty ISO placeholder to exercise discovery.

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

- ISO and XEX discovery uses extensions. For other files, read at most 0x171A bytes of shared LIVE, CON or PIRS metadata. Header fields take precedence over the parent directories. An installer (000B0000) is labeled `update` as a candidate only. Version alone cannot establish compatibility. The [XContentType reference](https://github.com/xenia-project/xenia/blob/master/src/xenia/xbox.h) differs from some legacy FTP labels.
- GOD size includes the header and regular DataNNNN files. The scanner checks for a sibling directory, nonempty segments and gaps starting at Data0000. An orphan record uses the expected header path. Missing final segments, payload corruption and signature validity require deeper checks.
- A duplicate candidate shares a SHA-256 digest of the inspected prefix. No payload comparison is performed. Each path remains separate. Any scan I/O failure aborts the inventory.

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

1. **Read-only CLI and tests (this change).** Discover nested files, classify likely content, inspect package metadata and check GOD sibling structure. Keep each physical package separate. Skip links and special files. Keep all operations local. Report uncertainty rather than guessing missing fields.
2. **Catalog and validation.** Store scan generations, relative paths, size, modification time, parsed fields and diagnostics in SQLite under `/data`. Commit a new generation only after a complete scan. Retain the previous catalog on interruption or an unavailable mount. Bound concurrency and header reads. Cache unchanged entries and offer explicit deep verification. Treat duplicate metadata as a candidate until a local byte digest confirms equality. Never deduplicate files automatically. Group by Title ID, retain edition, Media ID, disc number/count and package identity, and isolate unresolved records. Validate declared SVOD counts, segment sizes and hash chains separately. Expand ISO/XEX inspection with bounded readers.
3. **Authenticated browser and API.** Serve a responsive catalog, detail pages and progress from the NAS process. Deny access until an administrator is configured. Use TLS, password hashing, expiring HttpOnly secure cookies, CSRF protection, origin checks and rate limits. Keep secrets outside source, responses and logs. Use opaque IDs and escape metadata in the UI. Restrict profile-associated data and saves by default. Reject arbitrary local paths and FTP hosts. Disable external telemetry and asset fetches.
4. **Persistent jobs and dry runs.** Persist scans, plans, status, progress and cancellation in SQLite. Workers run independently of browser sessions. An optional read-only console comparison can report installed, missing, conflicting and unknown content. A plan lists console, exact source and destination files, bytes, capacity and blockers. Reject malformed paths, traversal, links, case collisions, incomplete packages and sensitive content. Leave TUs inactive and block unknown or incompatible versions and Media IDs.
5. **Confirmed transfers and Aurora.** Bind explicit approval to a short-lived immutable plan and authenticated principal. Recheck the source, destination and available space immediately before writing. Require verified no-clobber semantics or refuse the transfer. Never assume an FTP existence check followed by STOR is atomic. Stream authorized GOD headers and segments or other packages directly, without ISO conversion. Verify results and flag interruptions for reconciliation before any retry. Restrict FTP to a trusted isolated LAN. Give paired Aurora clients scoped browse, plan and progress capabilities with the same confirmation policy.
6. **Release engineering.** On approved version tags after CI, build Linux AMD64, smoke-test as non-root, generate an SBOM, scan the image, include licenses and publish version and commit tags to GHCR with a recorded digest. Limit package write permissions to the release job. Keep deployment a separate manual decision.

### Target environment for a later release

For TrueNAS SCALE, configure the local address, port, service UID/GID and time zone at deployment. Mount the existing RomM library read-only at `/library` and a separate writable persistent dataset at `/data`. Grant only read and traverse access to the library. Keep indexes, logs, credentials and temporary files outside the source tree. Exclude unrelated host paths.

Use synthetic fixtures to exercise large collections, multiple discs per title and mixed content. Directory counts alone cannot establish package integrity.

### CI and acceptance criteria

Run scanner tests on pull requests and pushes using Linux AMD64 and the Go module's toolchain requirement. Gate changes on deterministic synthetic fixtures, no changes to input files, correct sibling matching, malformed and missing data handling, and path containment. Use no live NAS, console, secrets or commercial packages. Before integrating the server, require the complete Go suite, vet, race checks and a Linux build. Add migration/restart tests, browser authorization and mobile tests, then simulated FTP conflicts and interruptions before enabling each corresponding feature. Never publish images from untrusted pull requests.
