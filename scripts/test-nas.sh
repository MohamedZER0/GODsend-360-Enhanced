#!/usr/bin/env bash
# Exercise the actual Compose service using disposable bind mounts only.
set -euo pipefail
cd "$(dirname "$0")/.."
umask 077
export NAS_IMAGE=${1:?Pass a locally built image}
test "$(docker image inspect "$NAS_IMAGE" -f '{{.Config.User}}')" = 568:568
tmp=$(mktemp -d)
export NAS_DATA="$tmp/data" NAS_LIBRARY="$tmp/library" NAS_TLS="$tmp/tls" NAS_DOWNLOADS="$tmp/downloads" NAS_WORKSPACE="$tmp/workspace" NAS_OUTPUT="$tmp/output"
export NAS_PORT=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')
export NAS_ORIGIN="https://127.0.0.1:$NAS_PORT" NAS_BIND=127.0.0.1 NAS_UID=568 NAS_GID=568
export NAS_PROXY_IP='' NAS_XBOX_ENDPOINT='' NAS_XBOX_PASSIVE=''
compose() { docker compose --env-file /dev/null -p "fixture$$" -f compose.nas.yml "$@"; }
helper() {
  docker run --rm -i --network none -v "$tmp:/fixture" -w /fixture \
    python:3.13-slim@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7 "$@"
}
cleanup() {
  compose down || true
  # The helper's root UID may differ from the host user.
  helper python -c 'import shutil; shutil.rmtree("data", ignore_errors=True)' || true
  rm -rf -- "$tmp"
}
trap cleanup EXIT
mkdir -m 755 "$NAS_DATA" "$NAS_LIBRARY" "$NAS_TLS" "$NAS_DOWNLOADS" "$NAS_WORKSPACE" "$NAS_OUTPUT"
printf synthetic > "$NAS_LIBRARY/test.iso"
chmod 644 "$NAS_LIBRARY/test.iso"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=fixture -addext subjectAltName=IP:127.0.0.1 \
  -keyout "$NAS_TLS/tls.key" -out "$NAS_TLS/tls.crt" 2>/dev/null
cp "$NAS_TLS/tls.crt" "$NAS_TLS/ca.crt"
chmod 644 "$NAS_TLS/"*
helper chown 568:568 data downloads workspace output
export FIXTURE_PASSWORD=$(openssl rand -hex 24)
printf '%s' "$FIXTURE_PASSWORD" | compose run --rm -T nas -admin-init fixture
check() {
  local cid
  cid=$(compose ps -q nas)
  test "$(docker inspect "$cid" -f '{{range .Mounts}}{{if eq .Destination "/library"}}{{.RW}}{{end}}{{end}}')" = false
  test "$(docker inspect "$cid" -f '{{range .Mounts}}{{if eq .Destination "/downloads"}}{{.RW}}{{end}}{{end}}')" = true
  test "$(docker inspect "$cid" -f '{{range .Mounts}}{{if eq .Destination "/workspace"}}{{.RW}}{{end}}{{end}}')" = true
  test "$(docker inspect "$cid" -f '{{range .Mounts}}{{if eq .Destination "/output"}}{{.RW}}{{end}}{{end}}')" = true
  compose exec -T nas /godsend-nas -healthcheck
  python3 scripts/test-nas-client.py "$1"
}
compose up -d --wait --wait-timeout 90
check scan
compose restart
compose up -d --wait --wait-timeout 90
check restart
compose down
# Optional second argument exercises a real image swap on the same mounts.
export NAS_IMAGE=${2:-$NAS_IMAGE}
# Exercise an upgrade from a v2 catalog and verify the stopped backup.
helper python - <<'PY'
import os, shutil, sqlite3
root = "data/library-index"
assert os.stat(root).st_mode & 0o777 == 0o700
for name in os.listdir(root):
    st = os.stat(root + "/" + name)
    assert st.st_uid == st.st_gid == 568 and st.st_mode & 0o777 == 0o600
shutil.copytree(root, "data/backup")
with sqlite3.connect("data/backup/catalog.sqlite") as db:
    assert db.execute("pragma integrity_check").fetchone() == ("ok",)
    assert db.execute("select count(*) from packages").fetchone() == (1,)
with sqlite3.connect(root + "/catalog.sqlite") as db:
    db.executescript("drop table iso_candidates; drop table conversion_job_items; drop table conversion_jobs; drop table conversion_outputs; drop table title_update_job_items; drop table title_update_jobs; drop table title_updates; drop table title_update_checks; drop table scan_jobs; drop table title_metadata; drop table package_metadata; drop table provider_config; drop table app_settings; drop table artwork; drop table metadata_job_items; drop table metadata_jobs; pragma user_version=2;")
PY
compose up -d --wait --wait-timeout 90
check upgrade
compose down
helper python - <<'PY'
import sqlite3
with sqlite3.connect("data/library-index/catalog.sqlite") as db:
    db.execute("insert into scan_jobs(full,status,started_ms) values(1,'running',1)")
PY
mv "$NAS_LIBRARY" "$tmp/old"
if compose up -d; then echo 'Missing bind mount unexpectedly accepted'; exit 1; fi
mkdir -m 755 "$NAS_LIBRARY"
compose up -d --force-recreate --wait --wait-timeout 90
check replacement
