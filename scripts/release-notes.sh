#!/usr/bin/env bash
# release-notes.sh —— 从 CHANGELOG.md 抽出某个版本的段落，写入 release-notes.md，
# 供 GitHub Release 的 body_path 使用（manage-service#25）。
#
# 用法：./scripts/release-notes.sh v0.1.0
#
# 按段落边界切（"## [vX.Y.Z]" 起、下一个 "## " 止），比按行数截断稳。
set -euo pipefail
cd "$(dirname "$0")/.."

if [ $# -lt 1 ] || [ -z "$1" ]; then
    echo "用法: $0 <version>（如 v0.1.0）" >&2
    exit 2
fi

VERSION="$1"
OUT="release-notes.md"

awk -v want="$VERSION" '
  /^## / {
    matched = ($0 ~ ("^## \\[" want "\\]"))
    if (matched) { printing = 1 }
    else if (printing) { exit }
  }
  printing { print }
' CHANGELOG.md > "$OUT"

if [ ! -s "$OUT" ]; then
    echo "✗ CHANGELOG.md 里没有 $VERSION 的条目" >&2
    rm -f "$OUT"
    exit 1
fi

echo "✓ release-notes.md 已生成（${VERSION}，$(wc -l < "$OUT" | tr -d ' ') 行）"
