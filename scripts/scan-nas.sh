#!/usr/bin/env bash
# Scan the exact local runtime and the shared Go + NAS frontend dependency sets.
set -euo pipefail
image=${1:?Expected a local NAS image}
out=${2:-reports}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$out" "$work/locks"
cp src/server/go.{mod,sum} src/nas-web/package*.json "$work/locks/"
curl -fsSL --retry 3 https://github.com/aquasecurity/trivy/releases/download/v0.77.0/trivy_0.77.0_Linux-64bit.tar.gz -o "$work/trivy.tgz"
echo "c9504e6ff8184b91e8e7266c84ad8538f76347f1e5488e07cb083855883cd9a6  $work/trivy.tgz" | sha256sum -c -
tar -xzf "$work/trivy.tgz" -C "$work" trivy
trivy="$work/trivy"
options=(--no-progress --scanners vuln --list-all-pkgs --format json)
"$trivy" fs "${options[@]}" --include-dev-deps -o "$out/dependencies.json" "$work/locks"
"$trivy" image "${options[@]}" --image-src docker -o "$out/image.json" "$image"
"$trivy" --version > "$out/scanner.txt"
for report in dependencies image; do
    "$trivy" convert --format cyclonedx -o "$out/$report.cdx.json" "$out/$report.json"
    jq -r '.Results[] | [.Target, (.Packages | length), (.Vulnerabilities | length)] | @tsv' "$out/$report.json"
done
# Fail closed if a scanner misses one of the three expected inventories.
jq -e '[.Results[] | select(.Packages | length > 0) | .Type] | contains(["gomod","npm"])' "$out/dependencies.json"
jq -e 'any(.Results[]; .Type == "gobinary" and (.Packages | length > 0))' "$out/image.json"
for report in dependencies image; do
    "$trivy" convert --format table --severity HIGH,CRITICAL --exit-code 1 "$out/$report.json"
done
