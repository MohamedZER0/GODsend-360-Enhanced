# Security policy

GODsend 360 Enhanced NAS is a single-administrator, self-hosted
application. Report vulnerabilities privately to the repository
owner through GitHub security advisories on
MohamedZER0/GODsend-360-Enhanced. Do not open public issues with
exploit details or credentials.

## Security model

- Administrator authentication (Argon2id), secure session cookie,
  CSRF and Origin checks on state-changing requests, login rate
  limiting. Administrator setup is CLI-only.
- The original library mount is read-only. The application never
  writes to the library, never installs or activates content on a
  console, and has no console write routes.
- Optional network providers (XboxUnity, RomM, legacy Xbox CDN,
  Internet Archive, Compressatorium) and download automation are
  disabled by default for new installations. Provider destinations
  are restricted with SSRF protections: host allowlists, DNS
  pinning, redirect revalidation, and refusal of link-local and
  cloud-metadata addresses. Operator-configured LAN services (RomM,
  Compressatorium) may use private addresses; configure them only
  on trusted networks and prefer HTTPS where supported.
- Provider secrets are write-only through the API: they are never
  returned, logged, or placed in URLs. They are stored in the
  private application database (and the Xbox FTP password, if
  configured, in a 0600 file) without additional encryption at
  rest. Protect `/data` and its backups accordingly; anyone with
  the database file can read stored provider secrets.
- Path traversal and symlink protections apply to library reads,
  staging areas, imports, conversion publication and output
  removal. Output publication is atomic and fails closed on name
  collisions.
- The container runs non-root with a read-only root filesystem,
  dropped capabilities and no Docker socket or privileged mode.

## Supported versions

v1.0.0 is the first stable NAS release. Security fixes are applied
to the latest stable release.
