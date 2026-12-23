#!/usr/bin/env bash
# Package only a checked-out, tagged SDK. Output must be a new directory.
set -euo pipefail
cd "$(dirname "$0")/../.."
export GOWORK=off
tag=${1:?expected sdk/vX.Y.Z}
dest=${2:-dist/sdk}
[[ "$tag" =~ ^sdk/v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo 'invalid SDK tag' >&2; exit 1; }
version=${tag#sdk/}
[[ "$version" = "v$(cat sdk/VERSION)" ]] || { echo 'SDK version mismatch' >&2; exit 1; }
[[ "$(awk '/^## / { print $2; exit }' sdk/CHANGELOG.md)" = "$version" ]] || { echo 'SDK changelog mismatch' >&2; exit 1; }
sha=$(git rev-parse HEAD)
[[ "$(git rev-parse "refs/tags/$tag^{commit}")" = "$sha" ]] || { echo 'wrong checkout' >&2; exit 1; }
git diff --exit-code HEAD -- sdk idl/manage_rpc.thrift docs/openapi.json
[[ -z "$(git ls-files -o --exclude-standard sdk)" ]] || { echo 'untracked SDK files' >&2; exit 1; }
mkdir -p "$(dirname "$dest")"
mkdir "$dest"
dest=$(cd "$dest" && pwd)
git archive --format=tar.gz --prefix="tuxbuddy-sdk-$version/" --output="$dest/tuxbuddy-sdk-$version.tar.gz" "$sha:sdk"
cp idl/manage_rpc.thrift docs/openapi.json "$dest/"
(
  cd sdk
  for platform in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
    os=${platform%/*}
    arch=${platform#*/}
    file="tuxbuddy-preflight-$os-$arch"
    if [[ "$os" = windows ]]; then file="$file.exe"; fi
    echo "Building $platform"
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -mod=readonly -trimpath -ldflags="-s -w -X main.version=$version" \
      -o "$dest/$file" ./cmd/tuxbuddy-preflight
    go version -m "$dest/$file" | grep -F "GOARCH=$arch" >/dev/null
    go version -m "$dest/$file" | grep -F "GOOS=$os" >/dev/null
  done
  printf '{"module":"github.com/tuxbuddy/manage-service/sdk","version":"%s","commit":"%s","go":"%s","observation_schema":1}\n' \
    "$version" "$sha" "$(go env GOVERSION)" > "$dest/build-manifest.json"
)
(
  cd "$dest"
  shasum -a 256 build-manifest.json manage_rpc.thrift openapi.json tuxbuddy-* > checksums.txt
  shasum -a 256 -c checksums.txt
)
