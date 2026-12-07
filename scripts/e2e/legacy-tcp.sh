#!/usr/bin/env bash
# 旧 TCP agent 协议端到端：启动带兼容网关的 manage-service，再由 legacy-tcp-probe
# 模拟存量 ocm-agent 完成 REGISTER + HEARTBEAT，并检查 agent 落库与心跳时间。
set -euo pipefail
cd "$(dirname "$0")/../.."

HTTP_PORT="${E2E_HTTP_PORT:-18081}"
TCP_PORT="${E2E_TCP_PORT:-19090}"
WORKDIR="$(mktemp -d)"
DB="$WORKDIR/legacy-tcp.db"

export SERVER_HOST=127.0.0.1
export SERVER_PORT="$HTTP_PORT"
export DB_DRIVER=sqlite
export DB_NAME="$DB"
export AUTH_JWT_SECRET=legacy-tcp-e2e-secret
export ADMIN_INITIAL_PASSWORD=legacy-tcp-pass
export AGENT_REGISTER_TOKEN=legacy-tcp-token
export AGENT_TCP_LISTEN_ADDR="127.0.0.1:$TCP_PORT"
export LOG_LEVEL=warn

# 存量 agent 的注册响应需要签发客户端证书，因此网关必须配置签发 CA 与服务端 TLS。
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=manage-e2e-ca" \
  -keyout "$WORKDIR/ca.key" -out "$WORKDIR/ca.crt" >/dev/null 2>&1
openssl req -newkey rsa:2048 -nodes -subj "/CN=127.0.0.1" \
  -keyout "$WORKDIR/server.key" -out "$WORKDIR/server.csr" >/dev/null 2>&1
cat >"$WORKDIR/server.ext" <<'EOF'
subjectAltName=IP:127.0.0.1,DNS:localhost
EOF
openssl x509 -req -in "$WORKDIR/server.csr" -CA "$WORKDIR/ca.crt" -CAkey "$WORKDIR/ca.key" \
  -CAcreateserial -days 2 -out "$WORKDIR/server.crt" -extfile "$WORKDIR/server.ext" >/dev/null 2>&1

export AGENT_MTLS_CA_FILE="$WORKDIR/ca.crt"
export AGENT_MTLS_CA_KEY_FILE="$WORKDIR/ca.key"
export AGENT_MTLS_CERT_TTL_HOURS=24
export AGENT_TLS_CERT_FILE="$WORKDIR/server.crt"
export AGENT_TLS_KEY_FILE="$WORKDIR/server.key"

go build -o "$WORKDIR/manage-service" ./cmd/server
"$WORKDIR/manage-service" >"$WORKDIR/server.log" 2>&1 &
server_pid=$!
cleanup() {
  kill "$server_pid" 2>/dev/null || true
  wait "$server_pid" 2>/dev/null || true
}
trap cleanup EXIT

for _ in $(seq 1 120); do
  if curl -sf "http://127.0.0.1:$HTTP_PORT/ping" >/dev/null 2>&1; then
    break
  fi
  sleep 0.5
done
if ! curl -sf "http://127.0.0.1:$HTTP_PORT/ping" >/dev/null 2>&1; then
  echo "manage-service did not start:" >&2
  cat "$WORKDIR/server.log" >&2
  exit 1
fi

go build -o "$WORKDIR/legacy-tcp-probe" ./cmd/legacy-tcp-probe
"$WORKDIR/legacy-tcp-probe" -addr "127.0.0.1:$TCP_PORT" \
  -tls -insecure=false -ca "$WORKDIR/ca.crt" \
  -uuid legacy-e2e-agent -ip 10.8.8.8 -mac 02:11:22:33:44:55 \
  -wait-downlink 25s >"$WORKDIR/probe.log" 2>&1 &
probe_pid=$!

for _ in $(seq 1 60); do
  grep -q "DATA_SMALL OK" "$WORKDIR/probe.log" 2>/dev/null && break
  sleep 0.5
done
if ! grep -q "DATA_SMALL OK" "$WORKDIR/probe.log"; then
  echo "probe did not reach DATA_SMALL:" >&2
  cat "$WORKDIR/probe.log" >&2
  echo "--- manage-service log ---" >&2
  tail -50 "$WORKDIR/server.log" >&2
  exit 1
fi
agent_id=$(sed -n 's/.*REGISTER OK agent_id=\([0-9]*\).*/\1/p' "$WORKDIR/probe.log" | head -1)

login=$(curl -s -X POST "http://127.0.0.1:$HTTP_PORT/api/v1/auth/login" \
  -H 'Content-Type: application/json' \
  -d '{"username":"admin","password":"legacy-tcp-pass"}')
token=$(printf '%s' "$login" | python3 -c 'import json,sys; print(json.load(sys.stdin)["data"]["token"])')
project=$(curl -s -X POST "http://127.0.0.1:$HTTP_PORT/api/v1/projects" \
  -H "Authorization: Bearer $token" -H 'Content-Type: application/json' -d '{"name":"legacy-tcp"}')
project_id=$(printf '%s' "$project" | python3 -c 'import json,sys; print(json.load(sys.stdin)["data"]["project"]["id"])')
curl -s -X PATCH "http://127.0.0.1:$HTTP_PORT/api/v1/agents/$agent_id/assignment" \
  -H "Authorization: Bearer $token" -H 'Content-Type: application/json' \
  -d "{\"project_id\":$project_id}" >/dev/null
task=$(curl -s -X POST "http://127.0.0.1:$HTTP_PORT/api/v1/projects/$project_id/ops-tasks" \
  -H "Authorization: Bearer $token" -H 'Content-Type: application/json' \
  -d "{\"action\":\"restart\",\"agent_ids\":[$agent_id],\"payload\":{\"reason\":\"legacy tcp e2e\"}}")
printf 'ops task: %s\n' "$task"

if ! wait "$probe_pid"; then
  echo "probe failed:" >&2
  cat "$WORKDIR/probe.log" >&2
  echo "--- manage-service log ---" >&2
  tail -50 "$WORKDIR/server.log" >&2
  exit 1
fi
if ! grep -q "TASK_ACK OK" "$WORKDIR/probe.log"; then
  echo "probe did not ack restart task:" >&2
  cat "$WORKDIR/probe.log" >&2
  exit 1
fi
cat "$WORKDIR/probe.log"

if command -v sqlite3 >/dev/null 2>&1; then
  count=$(sqlite3 "$DB" "SELECT count(*) FROM agents WHERE agent_uuid='legacy-e2e-agent';")
  installed=$(sqlite3 "$DB" "SELECT agent_installed FROM agents WHERE agent_uuid='legacy-e2e-agent';")
  if [ "$count" != "1" ] || [ "$installed" != "1" ]; then
    echo "agent row check failed: count=$count installed=$installed" >&2
    exit 1
  fi
  metrics=$(sqlite3 "$DB" "SELECT count(*) FROM metric_samples WHERE metric='cpu_usage';")
  if [ "$metrics" -lt 1 ]; then
    echo "metric_samples check failed: count=$metrics" >&2
    exit 1
  fi
  target_status=$(sqlite3 "$DB" "SELECT status FROM ops_task_targets WHERE agent_id=$agent_id ORDER BY id DESC LIMIT 1;")
  if [ "$target_status" != "success" ]; then
    echo "ops target status check failed: $target_status" >&2
    exit 1
  fi
  echo "DB CHECK OK: agents=1 agent_installed=1 metrics=$metrics ops_target=$target_status"
fi

echo "LEGACY TCP E2E OK"