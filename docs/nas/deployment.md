# Enhanced NAS deployment on TrueNAS SCALE

This guide covers the standalone Linux AMD64 image. The legacy Dockerfile and headless API serve a separate application. There is no console write path. No deployment or publication is triggered by reading these instructions or merging a PR.

## Prepare the application

Use the [Compose example](../../compose.nas.yml) with a Docker-based SCALE Custom App. Select an approved [GHCR image](registry.md) by digest. Until an operator publishes a build there is no phase-specific registry image to pull. Never substitute the desktop or legacy server image.

Set variables in the app environment, or use a private environment file alongside compose.nas.yml for Docker Compose. Where the SCALE editor lacks interpolation, substitute the values in a private copy of the YAML. Keep the container paths unchanged.

```dotenv
NAS_IMAGE=ghcr.io/mohamedzer0/godsend-360-enhanced@sha256:REPLACE_WITH_APPROVED_DIGEST
NAS_LIBRARY=/example/library
NAS_DATA=/example/state
NAS_DOWNLOADS=/example/downloads
NAS_WORKSPACE=/example/workspace
NAS_OUTPUT=/example/output
NAS_TLS=/example/certificates
NAS_UID=568
NAS_GID=568
NAS_BIND=127.0.0.1
NAS_PORT=8443
NAS_ORIGIN=https://catalog.example.test:8443
TZ=UTC
```

1. Create the six separate directories (library, state, downloads, workspace, output, certificates) before starting. Grant the service user traversal and read access to the library, exclusive write access to private state, downloads, workspace and output, and read access to the certificate chain, key and trust bundle. Check effective ACLs. Never recursively change ownership of an existing library. Keep backups outside all six directories.
2. The default binding accepts local connections only. For direct access choose the intended host interface and restrict inbound access by firewall. The externally visible hostname and port must match NAS_ORIGIN. Omit a default HTTPS port and any trailing slash. Internally HTTPS always uses port 8080.
3. The root filesystem is read-only. The 128 MiB /temp tmpfs is disposable. The service drops capabilities and uses a 1 GiB memory limit, two CPUs, bounded logs and a 30 second stop window. Adjust resources for the inventory size. Do not grant access to the Docker socket.
4. If the source bind is absent, Compose refuses to create it. A service that loses access after startup retains the last committed catalog. Restore the mount before restarting. If the device or inode changes after recreation, independently check the mounted volume and contents before approving the replacement. A device and inode pair cannot prove provenance. Empty inventory needs separate approval.

## HTTPS and reverse proxies

For direct HTTPS use a server certificate issued by a trusted CA with the public hostname or IP in the subject alternative name. To generate a private key and signing request on a trusted machine, run

```bash
umask 077
openssl req -new -newkey rsa:3072 -nodes -subj /CN=catalog.example.test \
  -addext subjectAltName=DNS:catalog.example.test -keyout tls.key -out server.csr
```

Have the CA issue a server-auth certificate preserving the SAN. Place the leaf and intermediates in tls.crt, the key in tls.key and the issuing root bundle in ca.crt. Keep the CA signing key off the NAS. Install the verified root in the operating system and browser trust stores on clients. Restrict key access to the service user. Renew before expiry, replace matching files atomically while stopped, restart and check health. The container probe dials loopback, verifies the configured hostname and CA, sends the public Host and does not follow redirects.

For an HTTPS reverse proxy set NAS_PROXY_IP to the single literal peer address seen by the container. Supply /tls/proxy-ca.crt from a **dedicated** CA used only to issue this proxy's client certificate. Configure the proxy to present the client-auth certificate and private key, verify upstream TLS with the correct SNI and CA, preserve public Host and Origin and strip incoming forwarding headers. Remove Forwarded, X-Real-IP and X-Forwarded-For. Only a single matching X-Forwarded-Host and X-Forwarded-Proto of https are permitted. Credentials and session checks stay in the application. Rate limits apply to the proxy peer. Allow at least 110 seconds for inventory requests.

Keep the service port on a restricted backend network accessible only to the proxy. Shared bridge addresses alone cannot authenticate a proxy. The service requires both the peer address and verified client certificate for every route except the container's loopback GET /healthz. If a proxy such as Zoraxy cannot meet those requirements, use direct HTTPS instead. Never expose loopback development HTTP through a proxy.

## Administrator initialization and recovery

Run these Bash commands from the Compose directory with the service stopped. Use the same project, mounts and UID/GID as the service. Choose ADMIN_NAME according to the [account rules](README.md#first-run-and-recovery).

```bash
set +x
nas_compose() { docker compose -f compose.nas.yml "$@"; }
nas_compose pull nas
nas_compose stop nas
read -rsp 'Administrator password ' secret
printf '%s' "$secret" | nas_compose run --rm -T nas -admin-init "$ADMIN_NAME"
unset secret
nas_compose up -d --wait nas
nas_compose exec -T nas /godsend-nas -healthcheck
```

Verify each command succeeds before continuing. For recovery use -admin-reset in place of -admin-init. The command consumes stdin privately. Restart invalidates all sessions. Never put passwords in environment files, command arguments or Compose YAML.

## Stopped backup, upgrade and rollback

1. Record the current image digest and deployment settings. Finish or cancel scans. Stop the service and all catalog CLI processes and confirm they have exited.
2. Take a protected dataset snapshot or archive **the whole state directory** including SQLite sidecars, administrator and console records. For example, as an authorized backup operator with NAS_DATA and BACKUP_DIR exported, use the commands below. Ensure the backup directory is private and encrypted.

```bash
umask 077
archive=$(mktemp "$BACKUP_DIR/catalog.XXXXXXXX")
tar --numeric-owner -C "$NAS_DATA" -cpf "$archive" .
tar -tf "$archive" >/dev/null
```

3. Restore into a fresh private directory for a trial. Preserve numeric ownership and modes. Check SQLite integrity on that copy and verify the application can open it with the expected UID. Never copy only a live catalog.sqlite file.
4. Select the new approved digest. Pull and recreate the service. Verify HTTPS, administrator login, prior counts, scan history and storage identity before running a scan. SQLite migrations run at startup.
5. For rollback stop the new service, retain its state separately and select the previous image digest **and its matching stopped backup**. Restore the backup into an empty directory, point NAS_DATA there, recreate, and repeat the checks. Rotate any restored credentials that should no longer be valid. Never downgrade a migrated database in place.


## Mounts and sizing (v1.0.0)

| Mount | Purpose | Access |
|---|---|---|
| `/library` | Original Xbox 360 library | Read-only |
| `/data` | Database, settings, artwork cache, credentials | Writable, private |
| `/downloads` | Title Update staging and imported files (`imports/`) | Writable |
| `/workspace` | Temporary conversion work | Writable, at least the largest game |
| `/output` | Completed conversions and imported originals | Writable |
| `/tls` | TLS certificate, key and CA bundle | Read-only |

Recommended resources: 2 CPUs and 1 GiB RAM for inventory and
artwork; conversions benefit from more CPU and fast storage.
Workspace and output may share one storage pool; the application
accounts for combined usage, including intermediates, before
starting a conversion. Directories must be writable by the
configured UID/GID (default 568:568) except the read-only mounts.
Never recursively change ownership of an existing library.

## Compressatorium shared staging

Compressatorium is optional and disabled by default. If used, share
only a dedicated conversion staging directory between the two
applications: mount the same host directory into GODsend under its
workspace or output area and into Compressatorium as one of its
configured volumes, then add the matching path mapping in the
Conversion Workshop settings. Never grant Compressatorium access
to the original library. Neither application needs privileged mode
or Docker socket access. See
[conversion-workshop.md](conversion-workshop.md) for capability
reasons and the manual live-test procedure.

## Upgrade from v0.7.0 previews

1. Stop the application and back up the closed `/data` directory.
2. Keep the same mounts and environment; v1.0.0 uses the same six
   mounts as v0.7.0. No new mount is required.
3. Update the image to the verified v1.0.0 digest and start. The
   database migrates in place from schema 7 to schema 8; existing
   settings, provider configuration, artwork and job history are
   preserved.
4. Rollback: stop the application, restore the backed-up `/data`,
   and start the previous image digest. Do not run an older image
   against a migrated database without restoring the backup.
