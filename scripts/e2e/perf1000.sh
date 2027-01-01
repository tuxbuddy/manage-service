#!/usr/bin/env bash
# 1000 节点规模压测一键入口（manage-service#15）：
#   起独立 manage-service（默认 SQLite 临时库）→ 建项目 → 跑 cmd/perf1000
#   → 报告直接打到 stdout（数据归档见 docs/PERF_1000.md）。
#
# 用法：
#   scripts/e2e/perf1000.sh [perf1000 额外参数...]
#   PERF_AGENTS=1000 PERF_DURATION=60s scripts/e2e/perf1000.sh
#   scripts/e2e/perf1000.sh -json-out /tmp/perf1000.json
#
# 数据库：默认 SQLite（每跑一个临时库）。要打 MySQL：先按
# deploy/e2e/compose.yaml 起 mysql:8.4，再设 DB_DRIVER=mysql DB_HOST=...
# （脚本只在未设置时写默认值，不覆盖已有 DB_*）。
set -euo pipefail
cd "$(dirname "$0")/../.."

# 上层目录可能存在未纳入本仓库的 go.work（工作区构建会直接失败），显式关闭。
export GOWORK=off

PORT="${PERF_PORT:-18083}"
WORKDIR="$(mktemp -d /tmp/perf1000.XXXXXX)"
PASSWORD="perf-pass"
BASE="http://127.0.0.1:$PORT"

export SERVER_HOST=127.0.0.1
export SERVER_PORT="$PORT"
export DB_DRIVER="${DB_DRIVER:-sqlite}"
if [ "$DB_DRIVER" = "sqlite" ]; then
  export DB_NAME="$WORKDIR/perf1000.db"
fi
export AUTH_JWT_SECRET="${AUTH_JWT_SECRET:-perf1000-only-secret}"
export ADMIN_INITIAL_PASSWORD="${ADMIN_INITIAL_PASSWORD:-$PASSWORD}"
export AGENT_REGISTER_TOKEN="${AGENT_REGISTER_TOKEN:-perf1000-agent-token}"
# issue #66 后 /metrics 需 Bearer token，未配置则关闭；压测默认开启，保证
# goroutine/RSS/审计队列水位/BPF 计数可观测（issue #91）。
export METRICS_TOKEN="${METRICS_TOKEN:-perf1000-metrics-token}"
export LOG_LEVEL=warn

echo "workdir: $WORKDIR (server log: $WORKDIR/server.log)"
go build -o "$WORKDIR/manage-service" ./cmd/server
"$WORKDIR/manage-service" >"$WORKDIR/server.log" 2>&1 &
server_pid=$!
cleanup() {
  kill "$server_pid" 2>/dev/null || true
  wait "$server_pid" 2>/dev/null || true
}
trap cleanup EXIT

up=0
for _ in $(seq 1 120); do
  if curl -sf "$BASE/healthz" >/dev/null 2>&1; then
    up=1
    break
  fi
  sleep 0.5
done
if [ "$up" != "1" ]; then
  echo "server failed to start; log tail:" >&2
  tail -50 "$WORKDIR/server.log" >&2
  exit 1
fi

# 项目（-project 0 时 perf1000 自动取第一个；这里确保至少有一个）。
login=$(curl -s -X POST "$BASE/api/v1/auth/login" -H 'Content-Type: application/json' \
  -d "{\"username\":\"admin\",\"password\":\"$PASSWORD\"}")
token=$(printf '%s' "$login" | python3 -c 'import json,sys; print(json.load(sys.stdin)["data"]["token"])')
project=$(curl -s -X POST "$BASE/api/v1/projects" -H "Authorization: Bearer $token" \
  -H 'Content-Type: application/json' -d '{"name":"perf1000"}')
project_id=$(printf '%s' "$project" | python3 -c 'import json,sys; print(json.load(sys.stdin)["data"]["project"]["id"])')

export LOADTEST_PASSWORD="$PASSWORD"
export AGENT_REGISTER_TOKEN="${AGENT_REGISTER_TOKEN}"

set +e
go run ./cmd/perf1000 -base "$BASE" -project "$project_id" \
  -agents "${PERF_AGENTS:-1000}" -duration "${PERF_DURATION:-60s}" "$@"
rc=$?
set -e
if [ $rc -ne 0 ]; then
  echo "perf1000 failed (rc=$rc); server log tail:" >&2
  tail -80 "$WORKDIR/server.log" >&2
fi
exit $rc
