# Xbox 360 inventory and installation previews

[Desktop comparison](xbox.png) · [Mobile](xbox-mobile.png) · [Installation preview](preview.png)

## Authorization and evidence

The service starts disabled. The operator sets NAS_XBOX_ENDPOINT to one authorized console's literal private IPv4 address and FTP port, separated by a colon. Port 21 or an explicitly selected port from 1024 through 65535 is supported. NAS_XBOX_PASSIVE must match that server's inclusive passive range, for example `50000-50031`. Allocate at most 1024 ports within 49152–65535. Restrict outbound traffic by firewall to this exact console and its dedicated ports. No DNS, automatic discovery, active mode or redirects are used. A passive reply naming another address, the control port or an out-of-range port fails.

Use a dedicated read-only account on a trusted isolated network. Plain FTP exposes credentials to observers and cannot authenticate the server cryptographically. The container stores recoverable credentials bound to the endpoint in a private 0600 console.json under the 0700 library-index directory. Protect the underlying state and backup datasets with encryption and restrictive ACLs. Remove credentials through Connection before changing destinations. Clear both operator variables and recreate to disable the feature.

After signing in, save the credentials and explicitly choose Test connection or Read inventory. Only those actions contact the configured console. The latter lists recognized storage roots, public Content/0000000000000000 folders and Games/*/default.xex. Profiles and save locations are excluded. A successful status refers to the last check. No connection stays open. The in-memory snapshot disappears on restart, credential changes, another test or a failed refresh. Repeat the inventory after changes.

Only bounded UNIX-style LIST results are supported. The reader limits a session to 90 seconds, 4096 lists, 1 MiB per list and 8 MiB combined. Unsupported layouts or incomplete listing operations can prevent inventory. A bare decimal AVBL 213 response supplies free bytes when available. An absent value means unknown. No file retrieval, uploading, deletion, renaming, installation or update activation is implemented.

## API

All routes require the [NAS authentication and CSRF contract](README.md#http-contract). No route accepts a host, port, remote URL or filesystem path. The prefix is `/api/v1/xbox`.

| Method | Suffix | Body and result |
| --- | --- | --- |
| GET | (none) | Current state and cached inventory, no remote request |
| POST | /configure | username and password, 1–128 printable ASCII characters each. Saves locally and clears the snapshot |
| POST | /remove | Empty JSON object. Removes saved credentials and the snapshot |
| POST | /test | Empty JSON object. Explicit login check |
| POST | /inventory | Empty JSON object. Explicit listing and catalog comparison |
| POST | /plan | drive and packageIds. Returns an advisory plan only |

State fields are enabled, configured, endpoint, status and optionally observed (UTC), inventory and comparison. Status values include disabled, unconfigured, configured, connected and failed. Inventory contains drives with name and nullable freeBytes, and items with drive, kind, titleId, contentType, mediaId, contentId, size and partial. Raw listing paths, profile data, FTP banners and credentials are excluded.

The comparison includes a row per visible present NAS package, up to 100,000. Status values have separate meanings.

| Status | Evidence |
| --- | --- |
| available | Eligible NAS package without a recognized destination drive |
| missing | Expected target and matching title/type directory entries absent from observed drives |
| partial | Incomplete target such as a GOD header without segments |
| conflict | Ambiguous occupancy or conflicting metadata or size |
| unknown | Insufficient evidence, including matching names and sizes |
| installed | Requires matching content and media identity in addition to matching target metadata. LIST alone cannot establish this |

An installed-content page reports directory observations. Title IDs and types from directories are hints. XEX sizes describe the executable only. Unsupported layouts and alternate locations can hide content. No signature verification occurs.

## Dry run

Example POST body for a recent inventory and two synthetic catalog IDs

```json
{"drive":"Hdd1","packageIds":[7,11]}
```

Select 1–64 distinct positive IDs and one listed drive. The server requires a snapshot less than 15 minutes old, an available library and no active scan. It checks public package metadata, catalog generation, source identity, bounded header digest and GOD segment metadata. Only supported, validated STFS/SVOD entries with safe destination names qualify. ISO conversion, extracted XEX folder planning, legacy cache layouts and unconfirmed installers are unavailable.

The response includes console, drive, totalBytes, nullable freeBytes, warnings, blockers and items. Items include id, name, kind, titleId, mediaId, disc, discs, size, status, validation, destination, optional dataDirectory, compatibility and reason. Existing targets, case-insensitive collisions, insufficient known space and ambiguous or incompatible updates block the proposal. Unknown capacity produces a warning. Select matching base editions with updates to evaluate the evidence. Plans have no execution endpoint and grant no permission to write.

Invalid requests return 400, disabled or busy services and expired snapshots return 409, remote failures return 502 and unavailable catalog queries can return 503. Refresh inventory explicitly after failures.
