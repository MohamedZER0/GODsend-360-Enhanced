# NAS registry and security reports

The [NAS image workflow](../../.github/workflows/nas-image.yml) builds Linux AMD64 from Dockerfile.nas. Pushes to main and the Phase 4 branch and pull requests targeting main only validate. PR jobs receive read-only repository access and no registry credentials. Validation builds a local image, exercises the Compose lifecycle with synthetic content, then checks the dependency manifests and tested runtime. The legacy Dockerfile keeps its legacy entry point.

## Review the evidence

Download the `nas-security-<commit>` artifact from the exact Actions run. It includes the following files.

| Report | Coverage |
| --- | --- |
| dependencies.json | Shared server go.mod and NAS package-lock.json including development packages |
| image.json | Local container layers and detected Go binary packages |
| dependencies.cdx.json and image.cdx.json | CycloneDX bills of materials. Consult both because the Go executable embeds compiled browser assets |
| scanner.txt | Trivy and advisory database versions |

The pinned Trivy binary is checksum verified. A failed scan, missing expected package inventory or any high or critical finding blocks publication. Review lower severities and unknowns before approving a release. Findings are version matches and can include code outside the executable. The image is built from scratch and carries the upstream MIT notice for Nesquin's GODsend-360 and dependency notices in /licenses.

To reproduce the checks locally on Linux AMD64 with Docker Buildx, curl, jq, OpenSSL and Python 3, run from the repository root

```bash
docker buildx build --platform linux/amd64 --load --provenance=false -f Dockerfile.nas -t nas:review .
bash scripts/test-nas.sh nas:review
bash scripts/scan-nas.sh nas:review "$(mktemp -d)"
```

The scanner downloads advisories. It reads the local image and lockfiles only. No NAS mount is needed for these checks.

## Authorized publication

Before first publication, configure the GitHub environment `nas-publish` with required reviewers, prevent self-review and restrict deployments to protected main. GitHub environment protection is an external repository setting. Ensure the repository has Actions write access to the intended package and the namespace allows package creation. Wait for all required tests on the selected commit to pass.

In **Actions → NAS image → Run workflow**, select main for stable or preview, or `enhanced/phase-5-library-tools` for an explicitly authorized Phase 5 preview only (never stable or latest). For a branch preview, the `nas-publish` environment's deployment branch policy must also allow that branch; remove it again after the preview if it was added only for testing. The default validate choice never publishes. Choose preview or stable only with authorization. The publishing job uses the run's GITHUB_TOKEN with packages write permission, checks that the downloaded image ID matches the tested image and pushes to `ghcr.io/mohamedzer0/godsend-360-enhanced`. It records registry digests in the run summary.

- Both channels publish `sha-<full commit>`.
- Preview publishes `v<version>-preview.<run number>` and moves `preview`.
- Stable publishes `v<version>`. Check the separate latest box only when explicitly promoting this stable release to `latest`.

Version comes from the NAS server constant. Bump it before any new stable release. Treat tags as mutable, preserve prior digests, and avoid redeploying a previously used release number. Archive reports and run summaries before Actions retention expires.

## Pull, upgrade and roll back

GitHub package visibility is configured separately from repository visibility. Check the GHCR package page after an approved publication. Public images support anonymous pulls. Private packages require a user with package read access and a classic personal access token scoped to read:packages, with SSO authorization if required. Use TrueNAS registry credentials or a credential helper. For CLI access use a secret supplied outside the Compose file.

```bash
printf '%s' "$GHCR_READ_TOKEN" | docker login ghcr.io -u "$GHCR_USER" --password-stdin
unset GHCR_READ_TOKEN
```

Use the already published digest as NAS_IMAGE in the [Compose example](../../compose.nas.yml). No image build is required on the NAS.

1. Record the current digest and configuration. Pull the approved digest from the run summary with `docker pull ghcr.io/mohamedzer0/godsend-360-enhanced@sha256:<digest>`.
2. Stop the service and back up the complete private data directory, including SQLite sidecars and administrator and console secrets, preserving ownership and modes. Restrict backup access. Never copy only a live database.
3. Set NAS_IMAGE to the complete new digest reference. Recreate with `docker compose -f compose.nas.yml up -d --no-build`. Verify health, login, catalog generation and mount identity before authorizing scans.
4. To roll back, stop the new service, retain its data separately and restore the matching pre-upgrade backup into an empty private directory. Restore the previous digest and configuration, recreate and verify. Avoid opening a migrated catalog with an older executable.
