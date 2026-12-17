# Configuration reference

Environment variables are read by the container command and Compose
files. Application settings (providers, jobs, conversion) are stored
in the private database and edited in the web interface; existing
installations keep their configured preferences across upgrades.

| Variable | Required | Meaning |
|---|---|---|
| `NAS_IMAGE` | Compose | Image reference; pin by digest in production |
| `NAS_LIBRARY` | Yes | Host library directory, mounted read-only at `/library` |
| `NAS_DATA` | Yes | Private state directory at `/data` |
| `NAS_DOWNLOADS` | Yes | Staging and imports at `/downloads` |
| `NAS_WORKSPACE` | Yes | Temporary conversion work at `/workspace` |
| `NAS_OUTPUT` | Yes | Completed outputs at `/output` |
| `NAS_TLS` | Yes | Certificates at `/tls`, read-only |
| `NAS_ORIGIN` | Yes | Public HTTPS origin, no trailing slash |
| `NAS_UID` / `NAS_GID` | No | Service user, default 568 |
| `NAS_BIND` / `NAS_PORT` | No | Host bind and port, default loopback |
| `NAS_PROXY_IP` | No | Literal reverse-proxy peer address |
| `NAS_XBOX_ENDPOINT` | No | Xbox FTP inventory endpoint (deployment-set only) |
| `NAS_XBOX_PASSIVE` | No | Passive FTP port range |
| `TZ` | No | Time zone |

Optional network providers and download automation are disabled by
default for new installations. Provider secrets are write-only in
the API and stored in the private database; see
[SECURITY.md](../../SECURITY.md).
