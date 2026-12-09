#!/usr/bin/env bash
# 启动一个全新的 manage-service 实例，供浏览器 E2E 使用。
# 数据落在 data/e2e-ui.db，每次启动前删除，保证用例可重复。
set -euo pipefail
cd "$(dirname "$0")/.."

# 本机若存在上级 go.work（上游开发工作区），仓内构建必须脱离 workspace 模式。
export GOWORK="${GOWORK:-off}"

export SERVER_HOST="${E2E_SERVICE_HOST:-127.0.0.1}"
export SERVER_PORT="${E2E_SERVICE_PORT:-18080}"
export SERVER_MODE="${SERVER_MODE:-debug}"
export DB_DRIVER=sqlite
export DB_NAME="${E2E_DB:-$(pwd)/data/e2e-ui.db}"
export AUTH_JWT_SECRET="${AUTH_JWT_SECRET:-e2e-only-jwt-secret}"
export ADMIN_INITIAL_PASSWORD="${ADMIN_INITIAL_PASSWORD:-e2e-admin-pass}"
export AGENT_REGISTER_TOKEN="${AGENT_REGISTER_TOKEN:-e2e-agent-token}"
export LOG_LEVEL="${LOG_LEVEL:-warn}"

mkdir -p "$(dirname "$DB_NAME")"
rm -f "$DB_NAME" "$DB_NAME-shm" "$DB_NAME-wal"

# 直接运行编译产物：避免 "go run" 的子进程在 Playwright 终止 webServer 后残留。
BIN="${TMPDIR:-/tmp}/manage-service-e2e-$$"
go build -o "$BIN" ./cmd/server
exec "$BIN"