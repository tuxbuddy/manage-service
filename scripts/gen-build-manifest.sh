#!/usr/bin/env bash
# gen-build-manifest.sh —— 生成构建清单 build-manifest.json（manage-service#25 判据 1、4）。
#
# 清单字段：version / commit / build_time / go_version / go_mod_sha256（依赖摘要）
# / binaries（产物名 + sha256 + 字节数）。与 checksums.txt 一起挂到 GitHub Release，
# 平台可按 tag 钉版本并对产物做完整性校验（等价于 provenance 的 manifest 路线）。
#
# 用法: ./scripts/gen-build-manifest.sh <version> <outdir>
#   version  形如 v0.1.0（发布 tag）
#   outdir   产物目录（如 dist/），扫其中的普通文件做 sha256
set -euo pipefail
cd "$(dirname "$0")/.."

VERSION="${1:?用法: $0 <version> <outdir>}"
OUTDIR="${2:?用法: $0 <version> <outdir>}"
[ -d "$OUTDIR" ] || { echo "✗ 产物目录不存在: $OUTDIR" >&2; exit 1; }

COMMIT=$(git rev-parse HEAD)
BUILD_TIME=$(date -u '+%Y-%m-%dT%H:%M:%SZ')
GO_VERSION=$(go version | awk '{print $3}')
# 依赖摘要：go.mod+go.sum 的 sha256（内容变即变，可作「同 tag 是否同依赖」的快速对账）
DEPS_SHA=$(cat go.mod go.sum | shasum -a 256 | awk '{print $1}')

# 逐产物累计 sha256 清单（排除清单与校验和文件自身）
bins_json="["
first=1
for f in "$OUTDIR"/*; do
    [ -f "$f" ] || continue
    base=$(basename "$f")
    case "$base" in
        build-manifest.json|checksums.txt) continue ;;
    esac
    sha=$(shasum -a 256 "$f" | awk '{print $1}')
    size=$(wc -c < "$f" | tr -d ' ')
    [ "$first" -eq 1 ] || bins_json+=","
    first=0
    bins_json+=$(printf '\n  {"name": "%s", "sha256": "%s", "size": %s}' "$base" "$sha" "$size")
done
bins_json+=$'\n]'

cat > "$OUTDIR/build-manifest.json" <<EOF
{
  "schema": "build-manifest/v1",
  "repo": "github.com/tuxbuddy/manage-service",
  "version": "$VERSION",
  "commit": "$COMMIT",
  "build_time": "$BUILD_TIME",
  "go_version": "$GO_VERSION",
  "go_mod_sha256": "$DEPS_SHA",
  "binaries": $bins_json
}
EOF

echo "✓ 已生成 $OUTDIR/build-manifest.json（version=$VERSION commit=${COMMIT:0:7} deps=${DEPS_SHA:0:12}…）"
