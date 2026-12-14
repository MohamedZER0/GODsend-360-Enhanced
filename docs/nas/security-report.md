# Phase 4 validation snapshot

A local Trivy 0.77.0 scan of the Linux AMD64 scratch image and dependency manifests found the following. The [workflow artifacts](registry.md#review-the-evidence) contain the complete machine-readable reports and CycloneDX bills of materials keyed by each Git commit. Use the reports for the exact build under consideration since advisories and dependency databases change.

| Inventory | Detected packages | Critical | High | Medium |
| --- | ---: | ---: | ---: | ---: |
| Runtime Go executable | 7 | 0 | 0 | 0 |
| NAS npm lockfile including dev dependencies | 75 | 0 | 0 | 0 |
| Shared server Go manifest | 34 | 0 | 0 | 3 |

The remaining medium findings apply to dependencies of the legacy application. They are absent from the scanned NAS binary dependency list. Review them separately before any legacy release.

| Module | Advisory |
| --- | --- |
| github.com/anacrolix/torrent | GHSA-2wrx-84qj-4pcg |
| github.com/nwaples/rardecode | CVE-2025-11579 |
| github.com/ulikunitz/xz | CVE-2025-58058 |

The Go toolchain requirement moved to 1.26 with upgrades to x/crypto, x/sys, x/text and klauspost/compress. The original Dockerfile received the corresponding builder version change only. The NAS workflow also scans the browser lockfile because the Go binary embeds the browser bundle. Vulnerability scans cannot attest to application logic, deployment ACLs, proxy configuration or FTP server identity.
