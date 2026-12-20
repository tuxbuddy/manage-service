#!/usr/bin/env bash
# 真实依赖端到端：MySQL / ClickHouse / rpmkeys。
# 依赖 Docker；容器保留运行便于排障，结束可执行 docker compose -f deploy/e2e/compose.yaml down -v。
set -euo pipefail
cd "$(dirname "$0")/../.."

docker compose -f deploy/e2e/compose.yaml up -d --wait mysql clickhouse

export MYSQL_TEST_HOST=127.0.0.1
export MYSQL_TEST_PORT=13306
export MYSQL_TEST_USER=root
export MYSQL_TEST_PASSWORD=manage
export MYSQL_TEST_DATABASE=manage_e2e
export CLICKHOUSE_TEST_URL=http://127.0.0.1:18123
export CLICKHOUSE_TEST_DATABASE=manage_e2e
export CLICKHOUSE_TEST_TABLE=metrics_it

echo "== MySQL AutoMigrate/CRUD =="
go test ./internal/repo/db -run TestMySQLAutoMigrateIntegration -v

echo "== ClickHouse store =="
go test ./internal/app/metric -run TestClickHouseStoreIntegration -v

echo "== MySQL control plane =="
go test ./internal/app/integration -run TestMySQLControlPlaneIntegration -v

echo "== Legacy MySQL migration reads =="
# cmd/migrate-legacy 已随兼容面下线移除（2026-12-20），旧 MySQL 源读取测试不再存在。
true

echo "== ClickHouse bpf 镜像 TTL / purge（#49）=="
go test ./internal/app/bpftelemetry -run TestClickHouseMirrorRealEnvTTLAndPurge -v

echo "== MySQL rollup 真实环境占用与分位一致性（#52）=="
go test ./internal/app/bpftelemetry -run TestRollupRealEnvOccupancyAndQuantiles -v

echo "== rpmkeys signature =="
bash scripts/e2e/make-rpm-fixture.sh
rpm_file=$(ls deploy/e2e/rpm-fixture/*.rpm | head -1)
export RPMKEYS_TEST_SIGNED_RPM="$(pwd)/$rpm_file"
export RPMKEYS_TEST_PUBLIC_KEY="$(pwd)/deploy/e2e/rpm-fixture/RPM-GPG-KEY-manage-e2e"
if command -v rpmkeys >/dev/null 2>&1; then
  go test ./internal/app/repository -run TestRPMSignatureIntegration -v
  # 迁移元数据增强测试随 migrate-legacy 移除；RPM 签名校验仍在 repository 域（rpmkeys 容器内跑）。
true
else
  # macOS 没有 rpmkeys：把 Linux 测试二进制放进 rocky 容器执行真实校验。
  case "$(uname -m)" in
    arm64|aarch64) goarch=arm64 ;;
    x86_64|amd64) goarch=amd64 ;;
    *) echo "unsupported arch: $(uname -m)" >&2; exit 1 ;;
  esac
  testdir=$(mktemp -d)
  GOOS=linux GOARCH="$goarch" CGO_ENABLED=0 go test -c -o "$testdir/repository.test" ./internal/app/repository
  docker run --rm \
    -v "$testdir:/e2e:ro" \
    -v "$(pwd)/deploy/e2e/rpm-fixture:/fixture:ro" \
    -e RPMKEYS_TEST_SIGNED_RPM="/fixture/$(basename "$rpm_file")" \
    -e RPMKEYS_TEST_PUBLIC_KEY=/fixture/RPM-GPG-KEY-manage-e2e \
    rockylinux:9 bash -c 'dnf -y install rpm >/dev/null 2>&1 && /e2e/repository.test -test.run TestRPMSignatureIntegration -test.v'
  # （迁移元数据增强测试已随 migrate-legacy 移除。）
  GOOS=linux GOARCH="$goarch" CGO_ENABLED=0 go test -c -o "$testdir/migrate.test" ./cmd/migrate-legacy
  docker run --rm -v "$testdir:/e2e:ro" -v "$(pwd)/deploy/e2e/rpm-fixture:/fixture:ro" \
    -e RPMKEYS_TEST_SIGNED_RPM="/fixture/$(basename "$rpm_file")" \
    rockylinux:9 /e2e/migrate.test -test.run TestEnrichedRPMMetadata -test.v
fi