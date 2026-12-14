package bpftelemetry

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

// 真实 ClickHouse 环境验证镜像表 TTL 与 purge（issue #49）。
//
// 未设置 CLICKHOUSE_TEST_URL 时跳过（沿用既有真实依赖模式）；docker compose
// 见 deploy/e2e/compose.yaml，脚本入口 scripts/e2e/run-real.sh。
//
// 四项断言：建表 DDL 含 TTL → 老数据被 purge 删掉（确定性的主动 DELETE 路径，
// 不依赖后台 merge 时机）→ MODIFY TTL 对已存在表生效 → REMOVE TTL 后不再自动过期。

// chExec 执行一条 ClickHouse SQL 并返回响应体（镜像的 exec 不回传 body，
// 断言需要 DDL 与查询结果，这里自带一个）。
//
// withDatabase=false 时不带 database 参数——CREATE DATABASE 不能在目标库
// 不存在时带着 database 参数发起（与 metric/clickhouse.go 的 ensureDatabase 同因）。
func chExec(t *testing.T, baseURL, database, user, password, sql string) string {
	t.Helper()
	return chExecOpts(t, baseURL, database, user, password, sql, true)
}

func chExecOpts(t *testing.T, baseURL, database, user, password, sql string,
	withDatabase bool,
) string {
	t.Helper()
	endpoint := strings.TrimRight(baseURL, "/") + "/?output_format_json_quote_64bit_integers=0"
	if withDatabase {
		endpoint += "&database=" + url.QueryEscape(database)
	}
	endpoint += "&query=" + url.QueryEscape(sql)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		endpoint, bytes.NewReader(nil))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("X-ClickHouse-User", user)
	if password != "" {
		req.Header.Set("X-ClickHouse-Key", password)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("clickhouse request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode >= 400 {
		t.Fatalf("clickhouse HTTP %d: %s", resp.StatusCode, string(body))
	}
	return string(body)
}

// chCount 统计镜像表行数。
func chCount(t *testing.T, baseURL, database, user, password, table string) int {
	t.Helper()
	body := chExec(t, baseURL, database, user, password, "SELECT count() FROM "+table)
	n, err := strconv.Atoi(strings.TrimSpace(body))
	if err != nil {
		t.Fatalf("parse count %q: %v", body, err)
	}
	return n
}

// TestClickHouseMirrorRealEnvTTLAndPurge 真实 ClickHouse 上的 TTL / purge 行为验证。
func TestClickHouseMirrorRealEnvTTLAndPurge(t *testing.T) {
	baseURL := os.Getenv("CLICKHOUSE_TEST_URL")
	if baseURL == "" {
		t.Skip("CLICKHOUSE_TEST_URL is not set")
	}
	database := os.Getenv("CLICKHOUSE_TEST_DATABASE")
	if database == "" {
		database = "manage_e2e"
	}
	user := os.Getenv("CLICKHOUSE_TEST_USER")
	password := os.Getenv("CLICKHOUSE_TEST_PASSWORD")

	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		BPFTelemetry: conf.BPFTelemetryConfig{RetentionHours: 720},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	// 库可能不存在（镜像的 ensureTables 只建表不建库）。
	chExecOpts(t, baseURL, database, user, password,
		"CREATE DATABASE IF NOT EXISTS "+database, false)
	mirror, err := newClickHouseMirror(baseURL, database, user, password)
	if err != nil {
		t.Fatalf("connect clickhouse: %v", err)
	}
	// 表可能是上一轮留下的（TTL 被改过）→ 先显式对齐到 720h，断言从确定状态开始。
	if err := mirror.applyTTL(ctx, chTTLExpr(720)); err != nil {
		t.Fatalf("apply ttl 720: %v", err)
	}
	t.Cleanup(func() {
		// 恢复默认 TTL，避免影响后续使用同一张表的作业。
		_ = mirror.applyTTL(context.Background(), chTTLExpr(720))
	})

	// 1) SHOW CREATE TABLE 含 TTL 表达式（按 observed_at 过期）。
	ddl := chExec(t, baseURL, database, user, password, "SHOW CREATE TABLE "+mirror.bucketTable)
	// ClickHouse 会把表达式规范化：INTERVAL 720 HOUR → toIntervalHour(720)。
	if !strings.Contains(ddl, "toDateTime(observed_at) + toIntervalHour(720)") {
		t.Fatalf("DDL 未含 TTL 表达式：%s", ddl)
	}
	if !strings.Contains(ddl, "TTL") {
		t.Fatalf("DDL 未含 TTL 子句：%s", ddl)
	}
	t.Logf("建表 DDL 含 TTL：toDateTime(observed_at) + toIntervalHour(720)")

	// 2) 老数据 → purge → 行消失；新鲜数据保留。
	//
	// ★ 必须先把表级 TTL 拉到「实际不会触发」的长度（10 年）：否则老数据
	//   会被后台 merge 按 TTL 先删掉，purge 路径就没被真正验证（真实验证
	//   的第一条教训：TTL 与 purge 是两条独立的删除路径）。
	if err := mirror.applyTTL(ctx, chTTLExpr(87600)); err != nil {
		t.Fatalf("apply ttl 87600: %v", err)
	}
	agentID := uint64(time.Now().UnixNano()%1_000_000_000) + 1
	// 表可能被别的作业写过 ⇒ 用基线做相对断言，不假设表是空的。
	baseline := chCount(t, baseURL, database, user, password, mirror.bucketTable)
	t.Cleanup(func() {
		_, _ = mirror.exec(context.Background(), fmt.Sprintf(
			"ALTER TABLE %s.%s DELETE WHERE agent_id = %d",
			database, mirror.bucketTable, agentID))
	})
	oldAt := time.Now().UTC().Add(-1000 * time.Hour)
	freshAt := time.Now().UTC()
	for _, at := range []time.Time{oldAt, freshAt} {
		stmt := fmt.Sprintf(
			"INSERT INTO %s (agent_id, resource_id, kind, le, count, observed_at, ingested_at) "+
				"VALUES (%d, 'res-it', 'blockio.latency', 100, 1, '%s', '%s')",
			mirror.bucketTable, agentID, chTime(at), chTime(at))
		if _, err := mirror.exec(ctx, stmt); err != nil {
			t.Fatalf("insert %v: %v", at, err)
		}
	}
	before := chCount(t, baseURL, database, user, password, mirror.bucketTable)
	if before < baseline+2 {
		t.Fatalf("插入后行数 = %d（基线 %d），want >= %d（老数据可能被后台 merge 按 TTL 删掉）",
			before, baseline, baseline+2)
	}
	if err := mirror.purgeBefore(ctx, time.Now().UTC().Add(-24*time.Hour)); err != nil {
		t.Fatalf("purge: %v", err)
	}
	// ALTER TABLE … DELETE 是异步 mutation：轮询到收敛为止。
	deadline := time.Now().Add(30 * time.Second)
	after := before
	for time.Now().Before(deadline) {
		after = chCount(t, baseURL, database, user, password, mirror.bucketTable)
		if after < before {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if after >= before {
		ddl := chExec(t, baseURL, database, user, password, "SHOW CREATE TABLE "+mirror.bucketTable)
		t.Fatalf("purge 后行数 = %d（purge 前 %d），老数据未被删除；DDL：%s", after, before, ddl)
	}
	// 新鲜数据必须还在（purge 只删 observed_at < cutoff 的行）。
	if after != baseline+1 {
		t.Fatalf("purge 后行数 = %d（基线 %d），want %d（只留新鲜行）",
			after, baseline, baseline+1)
	}

	// 3) MODIFY TTL 对已存在表生效。
	if err := mirror.applyTTL(ctx, chTTLExpr(48)); err != nil {
		t.Fatalf("apply ttl 48: %v", err)
	}
	ddl = chExec(t, baseURL, database, user, password, "SHOW CREATE TABLE "+mirror.bucketTable)
	if !strings.Contains(ddl, "toDateTime(observed_at) + toIntervalHour(48)") {
		t.Fatalf("MODIFY TTL 未生效：%s", ddl)
	}
	t.Logf("MODIFY TTL 生效：toDateTime(observed_at) + toIntervalHour(48)")

	// 4) 保留周期 <= 0 → REMOVE TTL，表上不再有 TTL 子句。
	if err := mirror.applyTTL(ctx, chTTLExpr(0)); err != nil {
		t.Fatalf("remove ttl: %v", err)
	}
	ddl = chExec(t, baseURL, database, user, password, "SHOW CREATE TABLE "+mirror.bucketTable)
	if strings.Contains(ddl, "toDateTime(observed_at)") {
		t.Fatalf("REMOVE TTL 后仍有 TTL 表达式：%s", ddl)
	}
	t.Logf("REMOVE TTL 生效：表上不再带 TTL 表达式")
}
