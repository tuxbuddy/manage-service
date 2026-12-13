#!/usr/bin/env bash
# check-coverage.sh —— 测试覆盖率下限门禁（manage-service#24 判据 5）。
#
# 跑全量测试并统计语句覆盖率，低于下限即退出非零（CI 红）。
# 下限依据：2026-12-14 实测基线 total=21.7%，取 20.0% 留余量，
# 避免「一上线就红」，同时拦住覆盖率塌方式回退。提阈值走 PR 更新本文件。
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
MIN_COVER="${MIN_COVER:-20.0}"
cd "$ROOT"

profile=$(mktemp)
trap 'rm -f "$profile"' EXIT

go test ./... -coverprofile="$profile" -count=1

total=$(go tool cover -func="$profile" | tail -1 | awk '{print $3}' | tr -d '%')

echo "覆盖率 total=${total}% 下限=${MIN_COVER}%"

awk -v t="$total" -v m="$MIN_COVER" 'BEGIN { exit !(t+0 < m+0) }' && {
    echo "✗ 覆盖率 ${total}% 低于下限 ${MIN_COVER}%（判据：先量基线 21.7% 再定阈值）" >&2
    exit 1
}
echo "✓ 覆盖率门禁通过（${total}% >= ${MIN_COVER}%）"
