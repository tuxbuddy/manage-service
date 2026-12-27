#!/usr/bin/env bash
# Run the SDK with its own dependency versions first. Then check the actual
# released service handlers against that client without a persistent replace.
set -euo pipefail
cd "$(dirname "$0")/../.."
root=$PWD
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export GOWORK=off
GOTOOLCHAIN=$(go env GOVERSION)
export GOTOOLCHAIN
# The SDK ships docs/openapi.json verbatim, including on tag-only builds.
go test -count=1 ./internal/transport/http/openapi
(
  cd sdk
  go mod tidy -diff
  go mod verify
  # The HTTPS library and the CLI must stay usable without Kitex or server packages.
  deps=$(go list -deps -f '{{if and .Module (not .Module.Main)}}{{.Module.Path}}{{end}}' . ./inventory ./fuxi ./cmd/tuxbuddy-preflight)
  if [[ -n "$deps" ]]; then
    printf 'unexpected dependencies for HTTPS/CLI\n%s\n' "$deps" >&2
    exit 1
  fi
  go vet ./...
  go test -count=1 -race -cover ./...
  go build -mod=readonly -o "$work/consumer" ./testdata/consumer
  go build -mod=readonly -o "$work/tuxbuddy-preflight" ./cmd/tuxbuddy-preflight
)
# Same Kitex output, only the private generated import prefix differs.
mkdir -p "$work/contract/manageservice"
for name in kitex_gen/manageapi/*.go kitex_gen/manageapi/manageservice/*.go; do
  sed 's|github.com/tuxbuddy/manage-service/kitex_gen/|github.com/tuxbuddy/manage-service/sdk/rpc/internal/|g' "$name" > "$work/contract/${name#kitex_gen/manageapi/}"
done
# lifecycle.go is a handwritten adapter. Compare every generated source byte.
test ! -e "$work/contract/manageservice/lifecycle.go"
diff -ru -x lifecycle.go "$work/contract" sdk/rpc/internal/manageapi
(cd "$work" && go work init "$root" "$root/sdk")
export SDK_CONSUMER_BIN="$work/consumer" SDK_PREFLIGHT_BIN="$work/tuxbuddy-preflight"
GOWORK="$work/go.work" go test -count=1 -coverpkg=github.com/tuxbuddy/manage-service/sdk,github.com/tuxbuddy/manage-service/sdk/rpc ./scripts/ci/testdata/sdkcontract
