#!/usr/bin/env bash
# Native ARM64, throwaway Docker host. No existing target, credentials or published ports.
set -euo pipefail
umask 077
if [[ $# != 3 || ! "$1" =~ ^(mysql|postgres)$ || "$(uname -sm)" != "Linux aarch64" || "${C01_DISPOSABLE:-}" != yes ]]; then
  echo 'C01_DISPOSABLE=yes bash run.sh {mysql|postgres} PINNED_B01 NEW_RESULTS' >&2
  exit 2
fi
base="$(realpath "$2")"
out="$(realpath -m "$3")"
mkdir "$out"
tmp="$(mktemp -d)"
trap 'rm -rf -- "$tmp"' EXIT
src="$(cd "$(dirname "$0")" && pwd)"
cd "$src/../../.."
if [[ "${C01_DELIVERY:-}" == yes && "${C01_OBSERVED:-}" == yes ]]; then
  echo "choose either the delivery controls or the monitored load" >&2
  exit 2
fi
export GOWORK=off CGO_ENABLED=0
python3 -B "$src/prepare.py" "$base" "$tmp/driver"
(
  cd "$tmp/driver"
  go test -mod=readonly -tags c01lab -count=1 .
  go build -mod=readonly -tags c01lab -trimpath -buildvcs=false -o "$tmp/load" .
)
go test -count=1 ./scripts/e2e/c01/edge
go build -mod=readonly -trimpath -buildvcs=false -o "$tmp/edge" ./scripts/e2e/c01/edge
curl -fsSL --retry 4 --max-time 300 -o "$tmp/service" \
  https://github.com/tuxbuddy/manage-service/releases/download/v0.9.0/manage-service-linux-arm64
curl -fsSL --retry 4 --max-time 90 -o "$tmp/config.yaml" \
  https://raw.githubusercontent.com/tuxbuddy/deploy/58896d547b145e16489c1433e360a6ddfc3dc32e/configs/manage-service.yaml
chmod 0444 "$tmp/config.yaml"
chmod 0555 "$tmp/service" "$tmp/load" "$tmp/edge"
python3 -B - "$base" "$1" <<'PY'
from pathlib import Path
import hashlib, runpy, subprocess, sys
p = Path(sys.argv[1]) / "scripts/e2e/capacity.py"
if hashlib.sha256(p.read_bytes()).hexdigest() != "21ff973ea13925fa158491f2b8b96b52593c8ca1d79e5ff5546255fe5fb1ea07":
    raise ValueError("B01 template mismatch")
images = runpy.run_path(str(p))["IMAGES"]
for name in ("base", "redis", sys.argv[2]):
    subprocess.run(["docker", "pull", "--platform", "linux/arm64", images[name]], check=True)
PY
if [[ "${C01_OBSERVED:-}" == yes ]]; then
  python3 -B - "$src" <<'PY'
import runpy, subprocess, sys
config = runpy.run_path(sys.argv[1] + "/monitor.py")
for image in (config["PROM"], config["ALERT"]):
    subprocess.run(["docker", "pull", "--platform", "linux/arm64", image], check=True)
PY
fi
{
  uname -srm
  grep -E '^(NAME|VERSION_ID)=' /etc/os-release
  nproc
  grep '^MemTotal:' /proc/meminfo
  go version
  docker version --format '{{.Server.Version}}'
  docker compose version
  git rev-parse HEAD
} >"$out/environment.txt"
if [[ "${C01_DELIVERY:-}" == yes ]]; then
  python3 -Bu "$src/lab.py" "$1" "$base" "$tmp" "$out/delivery" --smoke
  exit
fi
python3 -Bu "$src/lab.py" "$1" "$base" "$tmp" "$out/smoke" --smoke
python3 -Bu "$src/lab.py" "$1" "$base" "$tmp" "$out/full"
