#!/usr/bin/env bash
# 旧 tRPC 二进制帧兼容入口 E2E：
#   启动真实 manage-service（同时开启 HTTP 与 tRPC 监听），用 legacy-trpc-probe
#   走 protobuf 帧完成项目/仓库/节点注册调用，并校验响应。
set -euo pipefail
cd "$(dirname "$0")/../.."

HTTP_PORT="${LEGACY_TRPC_HTTP_PORT:-18083}"
TRPC_PORT="${LEGACY_TRPC_PORT:-19091}"
DB="${LEGACY_TRPC_DB:-${TMPDIR:-/tmp}/manage-service-trpc-e2e-$$.db}"
LOG="${LEGACY_TRPC_LOG:-${TMPDIR:-/tmp}/manage-service-trpc-e2e-$$.log}"
SERVER_BIN="${TMPDIR:-/tmp}/manage-service-trpc-e2e-server-$$"
PROBE_BIN="${TMPDIR:-/tmp}/manage-service-trpc-e2e-probe-$$"

cleanup() {
  if [[ -n "${SERVER_PID:-}" ]]; then kill "$SERVER_PID" 2>/dev/null || true; fi
  rm -f "$DB" "$DB-shm" "$DB-wal" "$SERVER_BIN" "$PROBE_BIN"
}
trap cleanup EXIT

go build -o "$SERVER_BIN" ./cmd/server
go build -o "$PROBE_BIN" ./cmd/legacy-trpc-probe

export SERVER_HOST=127.0.0.1
export SERVER_PORT="$HTTP_PORT"
export SERVER_MODE=debug
export DB_DRIVER=sqlite
export DB_NAME="$DB"
export AUTH_JWT_SECRET="legacy-trpc-e2e-secret"
export ADMIN_INITIAL_PASSWORD="legacy-trpc-pass"
export AGENT_REGISTER_TOKEN="legacy-trpc-agent-token"
export LOG_LEVEL=warn
export LEGACY_TRPC_LISTEN_ADDR="127.0.0.1:$TRPC_PORT"

"$SERVER_BIN" >"$LOG" 2>&1 &
SERVER_PID=$!
for _ in $(seq 1 60); do
  if curl -sf "http://127.0.0.1:$HTTP_PORT/ping" >/dev/null; then break; fi
  if ! kill -0 "$SERVER_PID" 2>/dev/null; then echo "service exited"; tail -30 "$LOG"; exit 1; fi
  sleep 1
done
curl -sf "http://127.0.0.1:$HTTP_PORT/ping" >/dev/null || { echo "service not ready"; tail -30 "$LOG"; exit 1; }

TOKEN=$(curl -s -X POST "http://127.0.0.1:$HTTP_PORT/api/v1/auth/login" \
  -H 'Content-Type: application/json' \
  -d '{"username":"admin","password":"legacy-trpc-pass"}' |
  python3 -c 'import sys,json;print(json.load(sys.stdin)["data"]["token"])')
[[ -n "$TOKEN" ]] || { echo "login failed"; exit 1; }

PROBE=("$PROBE_BIN" -addr "127.0.0.1:$TRPC_PORT" -token "$TOKEN")

# 项目创建仍走 HTTP 兼容入口（二进制入口也支持，但这里用最小请求准备项目）。
PROJECT=$(curl -s -X POST "http://127.0.0.1:$HTTP_PORT/trpc.ocmanager.footstone.Footstone/CreateProject" \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"trpc-e2e","en_name":"trpc-e2e","organization":"e2e"}')
PROJECT_ID=$(printf '%s' "$PROJECT" | python3 -c 'import sys,json;print(json.load(sys.stdin)["data"]["id"])')
[[ "$PROJECT_ID" != "0" ]] || { echo "create project failed: $PROJECT"; exit 1; }

PING=$("${PROBE[@]}" -service trpc.ocmanager.common.NullService -method Ping)
[[ "$PING" == "{}" ]] || { echo "Ping failed: $PING"; exit 1; }

CREATE=$("${PROBE[@]}" -service trpc.ocmanager.repository.RepositoryService -method CreateRepository \
  -json "{\"spec\":{\"project_id\":\"$PROJECT_ID\",\"system_product\":\"opencloudos\",\"product_version\":\"9\",\"name\":\"trpc-repo\",\"description\":\"e2e\",\"architecture\":\"REPOSITORY_ARCHITECTURE_X86_64\",\"type\":\"REPOSITORY_TYPE_PRIVATE\",\"gpg_policy\":\"REPOSITORY_GPG_POLICY_ENFORCE\",\"sync_mode\":\"REPOSITORY_SYNC_MODE_APPEND\",\"bandwidth_limit_bytes\":\"2048\",\"max_parallel_downloads\":2,\"metadata_signing_key_ref\":\"e2e-key\"}}")
printf '%s' "$CREATE" | grep -q '"trpc-repo"' || { echo "CreateRepository failed: $CREATE"; exit 1; }
printf '%s' "$CREATE" | grep -q 'REPOSITORY_TYPE_PRIVATE' || { echo "legacy repo type missing: $CREATE"; exit 1; }

LIST=$("${PROBE[@]}" -service trpc.ocmanager.repository.RepositoryService -method ListRepositories \
  -json "{\"project_id\":\"$PROJECT_ID\",\"page_request\":{\"page_number\":1,\"page_size\":10}}")
printf '%s' "$LIST" | grep -q '"trpc-repo"' || { echo "ListRepositories failed: $LIST"; exit 1; }

FAV=$("${PROBE[@]}" -service trpc.ocmanager.footstone.UserFavorite -method ModifyFavorite \
  -json '{"page_key":"/manage/instances","json_value_str":"cluster-1"}')
[[ "$FAV" == "{}" ]] || { echo "ModifyFavorite failed: $FAV"; exit 1; }
FAVLIST=$("${PROBE[@]}" -service trpc.ocmanager.footstone.UserFavorite -method ListFavorites -json '{}')
printf '%s' "$FAVLIST" | grep -q '"cluster-1"' || { echo "ListFavorites failed: $FAVLIST"; exit 1; }

BROWSE=$("${PROBE[@]}" -service trpc.ocmanager.footstone.Audit -method AddBrowseLog \
  -json '{"request_path":"/manage/instances","module_id":"instance"}')
[[ "$BROWSE" == "{}" ]] || { echo "AddBrowseLog failed: $BROWSE"; exit 1; }
BROWSELIST=$("${PROBE[@]}" -service trpc.ocmanager.footstone.Audit -method ListBrowseLog \
  -json '{"request_path":"/manage/instances","page_request":{"page_number":1,"page_size":5}}')
printf '%s' "$BROWSELIST" | grep -q '"staff_name"' || { echo "ListBrowseLog failed: $BROWSELIST"; exit 1; }

# 注册一个 agent 并挂到项目/集群，给 Overview 提供非零计数
REGISTER=$(curl -s -X POST "http://127.0.0.1:$HTTP_PORT/api/v1/agents/register" \
  -H "X-Register-Token: legacy-trpc-agent-token" -H 'Content-Type: application/json' \
  -d '{"agent_uuid":"trpc-e2e-agent","hostname":"trpc-node","ip":"10.7.7.7","mac":"02:07:07:07:07:07","os_name":"OpenCloudOS","os_family":"rhel","os_version_id":"9","arch":"x86_64","agent_version":"1.0"}')
printf '%s' "$REGISTER" | grep -q '"agent"' || { echo "agent register failed: $REGISTER"; exit 1; }
CREATE_CLUSTER=$(curl -s -X POST "http://127.0.0.1:$HTTP_PORT/trpc.ocmanager.footstone.Instance/CreateCluster" \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d "{\"project_id\":$PROJECT_ID,\"name\":\"trpc-cluster\",\"description\":\"e2e\"}")
printf '%s' "$CREATE_CLUSTER" | grep -q '"cluster"' || { echo "CreateCluster failed: $CREATE_CLUSTER"; exit 1; }
CLUSTER_ID=$(printf '%s' "$CREATE_CLUSTER" | python3 -c 'import sys,json;print(json.load(sys.stdin)["data"]["cluster"]["id"])')
IMPORT=$(curl -sf -X POST "http://127.0.0.1:$HTTP_PORT/trpc.ocmanager.footstone.Instance/ImportClusterInstanceMapping" \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d "{\"project_id\":$PROJECT_ID,\"cluster_id\":$CLUSTER_ID,\"instances\":[{\"ip\":\"10.7.7.7\"}]}")

OVERVIEW_JSON=$(printf '{"project_id":"%s"}' "$PROJECT_ID")
OVERVIEW=$("${PROBE[@]}" -service trpc.ocmanager.footstone.Instance -method Overview -json "$OVERVIEW_JSON")
printf '%s' "$OVERVIEW" | grep -q '"machine_count"' || { echo "Overview failed: $OVERVIEW"; exit 1; }

CLUSTERS_JSON=$(printf '{"project_id":"%s"}' "$PROJECT_ID")
CLUSTERS=$("${PROBE[@]}" -service trpc.ocmanager.footstone.Cluster -method ListClusters -json "$CLUSTERS_JSON")
printf '%s' "$CLUSTERS" | grep -q '"instance_count"' || { echo "ListClusters failed: $CLUSTERS"; exit 1; }

ENROLL=$("${PROBE[@]}" -service trpc.ocmanager.repository.RepositoryService -method CreateRepositoryNodeEnrollment \
  -json "{\"spec\":{\"project_id\":\"$PROJECT_ID\",\"name\":\"trpc-node\",\"control_base_url\":\"https://trpc-node:9443\",\"expected_architecture\":\"REPOSITORY_ARCHITECTURE_X86_64\",\"tms_agent_id\":\"7\"}}")
printf '%s' "$ENROLL" | grep -q '"bootstrap_token"' || { echo "enrollment failed: $ENROLL"; exit 1; }
printf '%s' "$ENROLL" | grep -q '"task"' || { echo "enrollment task missing: $ENROLL"; exit 1; }

echo "LEGACY tRPC E2E OK project=$PROJECT_ID"
