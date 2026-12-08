#!/usr/bin/env bash
# 生成旧 tRPC 二进制网关使用的 proto 描述符集合。
#
# 用法：
#   scripts/gen-legacy-trpc-descriptors.sh [旧协议目录] [输出文件]
# 默认协议目录自动发现：扫描兄弟目录下含 .proto 的 manager/backend/protocol
# （本地旧控制面检出，目录名不限）；也可用第一个参数或 OCM_PROTO_ROOT 显式指定。
set -euo pipefail
cd "$(dirname "$0")/.."

PROTO_ROOT="${1:-${OCM_PROTO_ROOT:-}}"
if [[ -z "$PROTO_ROOT" ]]; then
  for d in ../*/manager/backend/protocol; do
    if [[ -d "$d" ]] && find "$d" -name '*.proto' -print -quit 2>/dev/null | grep -q .; then
      PROTO_ROOT="$d"; break
    fi
  done
fi
OUT="${2:-internal/transport/legacytrpc/trpcwire/descriptors.pb}"
GOPATH="$(go env GOPATH)"
VALIDATE_PROTO="$(find "$GOPATH/pkg/mod/github.com/envoyproxy" -path '*protoc-gen-validate*/validate/validate.proto' 2>/dev/null | sort | tail -1)"
GOOGLE_PROTO="$(find /opt/homebrew /usr/include /usr/local/include -path '*google/protobuf/timestamp.proto' -print -quit 2>/dev/null || true)"
GOOGLE_INCLUDE="${GOOGLE_PROTO%/google/protobuf/timestamp.proto}"

if [[ ! -d "$PROTO_ROOT" ]]; then
  echo "proto root not found: $PROTO_ROOT" >&2
  exit 1
fi
if [[ -z "$VALIDATE_PROTO" || ! -f "$VALIDATE_PROTO" ]]; then
  echo "validate.proto not found in Go module cache; install protoc-gen-validate first" >&2
  exit 1
fi
if [[ -z "$GOOGLE_INCLUDE" || ! -d "$GOOGLE_INCLUDE/google/protobuf" ]]; then
  echo "google/protobuf include dir not found" >&2
  exit 1
fi

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cp "$VALIDATE_PROTO" "$TMP/validate.proto"
(
  cd "$PROTO_ROOT"
  find . -name '*.proto' | sed 's#^\./##' | sort | xargs protoc \
    -I . -I "$TMP" -I "$GOOGLE_INCLUDE" \
    --include_imports --descriptor_set_out="$TMP/descriptors.pb"
)
mkdir -p "$(dirname "$OUT")"
cp "$TMP/descriptors.pb" "$OUT"
echo "wrote $OUT"
