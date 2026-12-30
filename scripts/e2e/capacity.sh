#!/usr/bin/env bash
# Rebuild the driver and exercise the pinned A10 artifact on a fresh bridge.
set -euo pipefail
umask 077
if [[ $# -lt 2 || $# -gt 3 || ! "$1" =~ ^(mysql|postgres)$ || ( $# == 3 && "$3" != --smoke ) ]]; then
  echo "usage: $0 {mysql|postgres} NEW_OUTPUT_DIR [--smoke]" >&2
  exit 2
fi
if [[ "$(uname -sm)" != 'Linux aarch64' ]]; then
  echo 'requires a native Linux aarch64 runner with Docker Compose' >&2
  exit 2
fi
out="$(realpath -m "$2")"
test ! -e "$out"
cd "$(dirname "$0")/../.."
tmp="$(mktemp -d)"
trap 'rm -rf -- "$tmp"' EXIT
curl -fsSL --retry 4 --max-time 300 -o "$tmp/service" \
  https://github.com/tuxbuddy/manage-service/releases/download/v0.9.0/manage-service-linux-arm64
curl -fsSL --retry 4 --max-time 90 -o "$tmp/config.yaml" \
  https://raw.githubusercontent.com/tuxbuddy/deploy/58896d547b145e16489c1433e360a6ddfc3dc32e/configs/manage-service.yaml
# The app has no DAC override. This pinned, public template has no credentials.
chmod 0444 "$tmp/config.yaml"
chmod 0555 "$tmp/service"
export GOWORK=off CGO_ENABLED=0
go test -count=1 ./cmd/perf1000
go build -mod=readonly -buildvcs=false -trimpath -o "$tmp/load" ./cmd/perf1000
# Only fetch the database in this run. Compose has pull_policy=never.
python3 - "$1" <<'PY'
import runpy, subprocess, sys
images = runpy.run_path("scripts/e2e/capacity.py")["IMAGES"]
for name in ("base", "redis", sys.argv[1]):
    subprocess.run(["docker", "pull", "--platform", "linux/arm64", images[name]], check=True)
PY
python3 scripts/e2e/capacity.py --app "$tmp/service" --config "$tmp/config.yaml" \
  --load "$tmp/load" --driver "$1" --out "$out" "${@:3}"
{
  uname -srm
  grep -E '^(NAME|VERSION_ID)=' /etc/os-release
  nproc
  grep '^MemTotal:' /proc/meminfo
  go version
  docker version --format '{{.Server.Version}}'
  docker compose version
  git rev-parse HEAD
} > "$out/environment.txt"
