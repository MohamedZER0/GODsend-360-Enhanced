# Troubleshooting and FAQ

## The app refuses to start after upgrading

Check that all six mounts are configured (`NAS_LIBRARY`,
`NAS_DATA`, `NAS_DOWNLOADS`, `NAS_WORKSPACE`, `NAS_OUTPUT`,
`NAS_TLS`) and that the directories exist and are writable by the
configured UID/GID where required. Compose refuses to create
missing bind sources by design.

## Empty library or scan guard

If the library mount is missing or empty, the last committed
catalog is retained and an empty scan needs explicit approval.
Restore the mount before rescanning. Never recursively change
ownership of an existing library to fix permissions; grant the
service user read and traversal access instead.

## A provider fails

Providers are disabled by default; enable and test them in
Settings first. XboxUnity is slow by design. RomM covers need the
Xbox 360 platform in RomM. Legacy Xbox CDN covers need the
"Allow legacy HTTP artwork" opt-in. Internet Archive sources need
the item ID on the correct allowlist (Title Updates and original
ISOs have separate allowlists).

## Title Update compatibility is unknown

Unknown means the available evidence does not prove the update
matches your edition's Media ID and base version. It is not an
error. Bulk and automatic downloads skip unknown updates.

## ISO to ZAR is grayed out

Open the Conversion Workshop Compressatorium settings and test the
connection. The capability list shows the reason: unsupported
version (ZAR needs Compressatorium 4.6.0 or newer, where the
`rom_converto` tool provides the `zar_compress` mode), tool
reported unavailable (missing binary or prerequisites on the
Compressatorium side), missing path mapping, invalid credentials,
or provider unavailable. Share only a dedicated staging directory,
never the library.

## Conversion says insufficient space

Workspace and output usage is accounted together when they share a
storage pool, including intermediate images. Free space or move
workspace/output to a larger pool. The workspace should hold at
least the largest game being converted.

## Output name conflict

Conversion publication fails closed instead of overwriting or
merging into an existing output. Rename or remove the existing
generated output, or enable human-readable filenames, then retry.

## Backup and rollback

Stop the application, copy the closed `/data` directory, and keep
the previous image digest. To roll back, restore that backup and
start the previous digest. Backups contain provider secrets;
store them privately.
