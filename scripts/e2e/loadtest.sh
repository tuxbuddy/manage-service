#!/usr/bin/env bash
# 本地压测入口：启动一个独立 manage-service，创建示例项目后运行 cmd/loadtest。
# 用法：scripts/e2e/loadtest.sh [额外的 loadtest 参数...]
set -euo pipefail
cd "$(dirname "$0")/../.."

PORT="${LOADTEST_PORT:-18082}"
WORKDIR="$(mktemp -d)"
DB="$WORKDIR/loadtest.db"
PASSWORD="loadtest-pass"
BASE="http://127.0.0.1:$PORT"

export SERVER_HOST=127.0.0.1
export SERVER_PORT="$PORT"
export DB_DRIVER=sqlite
export DB_NAME="$DB"
export AUTH_JWT_SECRET=loadtest-only-secret
export ADMIN_INITIAL_PASSWORD="$PASSWORD"
export AGENT_REGISTER_TOKEN=loadtest-agent-token
export LOG_LEVEL=warn

go build -o "$WORKDIR/manage-service" ./cmd/server
"$WORKDIR/manage-service" >"$WORKDIR/server.log" 2>&1 &
server_pid=$!
cleanup() {
  kill "$server_pid" 2>/dev/null || true
  wait "$server_pid" 2>/dev/null || true
}
trap cleanup EXIT

for _ in $(seq 1 120); do
  if curl -sf "$BASE/healthz" >/dev/null 2>&1; then
    break
  fi
  sleep 0.5
done

login=$(curl -s -X POST "$BASE/api/v1/auth/login" -H 'Content-Type: application/json' \
  -d "{\"username\":\"admin\",\"password\":\"$PASSWORD\"}")
token=$(printf '%s' "$login" | python3 -c 'import json,sys; print(json.load(sys.stdin)["data"]["token"])')
project=$(curl -s -X POST "$BASE/api/v1/projects" -H "Authorization: Bearer $token" \
  -H 'Content-Type: application/json' -d '{"name":"loadtest"}')
project_id=$(printf '%s' "$project" | python3 -c 'import json,sys; print(json.load(sys.stdin)["data"]["project"]["id"])')
rand=$(python3 -c 'import random; print(f"{random.randrange(0xffffff):06x}")')
register=$(curl -s -X POST "$BASE/api/v1/agents/register" -H 'X-Agent-Token: loadtest-agent-token' \
  -H 'Content-Type: application/json' \
  -d "{\"agent_uuid\":\"loadtest-$rand\",\"hostname\":\"loadtest-$rand\",\"ip\":\"10.99.0.1\",\"mac\":\"02:$rand:aa:bb\"}")
agent_id=$(printf '%s' "$register" | python3 -c 'import json,sys; print(json.load(sys.stdin)["data"]["agent"]["id"])')
curl -s -X PATCH "$BASE/api/v1/agents/$agent_id/assignment" -H "Authorization: Bearer $token" \
  -H 'Content-Type: application/json' -d "{\"project_id\":$project_id}" >/dev/null

export LOADTEST_PASSWORD="$PASSWORD"
export AGENT_REGISTER_TOKEN=loadtest-agent-token
go run ./cmd/loadtest -base "$BASE" -agent "$agent_id" "$@"