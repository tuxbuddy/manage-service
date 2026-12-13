#!/usr/bin/env bash
# govulncheck.sh —— 依赖漏洞扫描门禁（manage-service#24）。
#
# 运行 govulncheck ./...，把发现的 GO-ID 与存量豁免清单
# scripts/ci/vuln-allowlist.txt 比对：清单外的新漏洞 → 退出非零（CI 红）；
# 清单内存量条目 → 放行但打印提示（保持可见，不掩盖）。
# govulncheck 退出码：0=无漏洞，3=发现漏洞，其余=扫描出错（一律按失败处理）。
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
ALLOW="$ROOT/scripts/ci/vuln-allowlist.txt"
cd "$ROOT"

if [ ! -f "$ALLOW" ]; then
    echo "✗ 豁免清单不存在: $ALLOW" >&2
    exit 1
fi

out=$(mktemp)
trap 'rm -f "$out"' EXIT

set +e
govulncheck ./... >"$out" 2>&1
code=$?
set -e
cat "$out"

if [ "$code" -ne 0 ] && [ "$code" -ne 3 ]; then
    echo "✗ govulncheck 扫描出错（退出码 ${code}）" >&2
    exit 1
fi

# 提取本次发现的 GO-ID（形如 GO-2026-5932），去重排序。
found=$(grep -oE 'GO-[0-9]{4}-[0-9]+' "$out" | sort -u || true)

if [ -z "$found" ]; then
    echo "✓ govulncheck: 未发现已知漏洞"
    exit 0
fi

# 清单里的 GO-ID（忽略注释与空行）。
allowed=$(grep -E '^GO-[0-9]{4}-[0-9]+' "$ALLOW" | awk '{print $1}' | sort -u || true)

new=$(comm -23 <(echo "$found") <(echo "$allowed") || true)

if [ -n "$new" ]; then
    echo "✗ govulncheck: 发现豁免清单外的新漏洞：" >&2
    echo "$new" >&2
    echo "→ 修复依赖，或经 PR 评审后把 GO-ID 追加进 scripts/ci/vuln-allowlist.txt" >&2
    exit 1
fi

echo "✓ govulncheck: 发现的漏洞均在存量豁免清单内（$(echo "$found" | tr '\n' ' ')）"
