# GODsend 360 Enhanced NAS v1.0.0 release notes

First stable release of the Enhanced NAS application.

## Highlights

- Read-only Xbox 360 library inventory with multidisc grouping.
- Artwork and metadata providers (opt-in) with batch jobs.
- Title Update Manager with per-edition compatibility, bulk
  download plans and staged downloads.
- Conversion Workshop with native GOD/ISO/XISO/XEX routes, chained
  conversions, atomic publication and shared-pool space accounting.
- Optional Compressatorium provider for ISO to XISO and ISO to ZAR
  (requires Compressatorium 4.6.0 or newer for ZAR).
- Original ISO import and authorized-source acquisition with a
  separate operator allowlist.
- Unified Jobs page with restart recovery.
- Hardened non-root container for TrueNAS and Docker (linux/amd64).

## Images

- `ghcr.io/mohamedzer0/godsend-360-enhanced:v1.0.0`
- `ghcr.io/mohamedzer0/godsend-360-enhanced:latest` (same digest)
- `ghcr.io/mohamedzer0/godsend-360-enhanced:sha-<commit>`

Pin by digest in production. Stable and latest are published only
from main behind the deployment approval gate.

## Upgrade from v0.7.0

Same six mounts. Back up the closed `/data` directory, update the
image digest, and start; the database migrates from schema 7 to
schema 8 in place, preserving settings, artwork and history.
Rollback requires restoring the backup with the previous digest.

## Known limitations

- linux/amd64 image only; no arm64 image is published.
- Reconstructed ISOs are not original or Redump verified images.
- Compressatorium ZAR output is structurally unverified by
  GODsend; verify results with your own tools.
- Provider secrets are stored in the private database without
  additional encryption at rest; protect `/data` backups.
- Single administrator account; no MFA.
- The NAS application has no console write or installation
  operations. Xbox functionality is read-only inventory and
  previews where configured.
