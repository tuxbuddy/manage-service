package bpftelemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

// fakeClickHouse 记录收到的 SQL（ClickHouse HTTP 接口把语句放在 query 参数里）。
type fakeClickHouse struct {
	mu     sync.Mutex
	sqls   []string
	failOn string // 命中该子串的语句返回 500
}

func (f *fakeClickHouse) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		f.mu.Lock()
		f.sqls = append(f.sqls, q)
		fail := f.failOn != "" && strings.Contains(q, f.failOn)
		f.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeClickHouse) queries() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sqls...)
}

func (f *fakeClickHouse) has(sub string) bool {
	for _, q := range f.queries() {
		if strings.Contains(q, sub) {
			return true
		}
	}
	return false
}

// withRetention 临时设置保留周期并在测试后恢复全局配置。
func withRetention(t *testing.T, hours int) {
	t.Helper()
	prev := conf.GlobalConfig
	if conf.GlobalConfig == nil {
		conf.GlobalConfig = &conf.Config{}
	}
	conf.GlobalConfig.BPFTelemetry.RetentionHours = hours
	t.Cleanup(func() { conf.GlobalConfig = prev })
}

// TestEnsureTablesAppliesTTL 镜像表建表即带表级 TTL，并显式 MODIFY TTL
// （老表也会被修正），且 TTL 按 observed_at——与关系库删除列同语义。
func TestEnsureTablesAppliesTTL(t *testing.T) {
	withRetention(t, 720)
	fake := &fakeClickHouse{}
	srv := fake.start(t)

	mirror, err := newClickHouseMirror(srv.URL, "telemetry_db", "u", "p")
	if err != nil {
		t.Fatalf("newClickHouseMirror: %v", err)
	}
	if mirror == nil {
		t.Fatal("mirror is nil")
	}

	wantTTL := "TTL toDateTime(observed_at) + INTERVAL 720 HOUR"
	wantExpr := "toDateTime(observed_at) + INTERVAL 720 HOUR"
	if !fake.has("CREATE TABLE IF NOT EXISTS telemetry_db.bpf_histogram_buckets") {
		t.Error("missing bucket table create statement")
	}
	if !fake.has("CREATE TABLE IF NOT EXISTS telemetry_db.manage_bpf_kernel_events") {
		t.Error("missing event table create statement")
	}
	if !fake.has(wantTTL) {
		t.Errorf("missing TTL clause %q in statements: %v", wantTTL, fake.queries())
	}
	if !fake.has("ALTER TABLE telemetry_db.bpf_histogram_buckets MODIFY TTL " + wantExpr) {
		t.Error("bucket table TTL not applied via ALTER TABLE")
	}
	if !fake.has("ALTER TABLE telemetry_db.manage_bpf_kernel_events MODIFY TTL " + wantExpr) {
		t.Error("event table TTL not applied via ALTER TABLE")
	}
	if fake.has("MODIFY TTL TTL") {
		t.Errorf("duplicated TTL keyword in ALTER statement: %v", fake.queries())
	}
}

// TestEnsureTablesAppliesConfiguredRetention 配置变更后 ensureTables 会把
// 新保留周期应用到已存在的表（CREATE IF NOT EXISTS 不改 TTL，只能靠 ALTER）。
func TestEnsureTablesAppliesConfiguredRetention(t *testing.T) {
	withRetention(t, 720)
	fake := &fakeClickHouse{}
	srv := fake.start(t)

	mirror, err := newClickHouseMirror(srv.URL, "telemetry_db", "u", "p")
	if err != nil {
		t.Fatalf("newClickHouseMirror: %v", err)
	}

	withRetention(t, 48)
	if err := mirror.ensureTables(context.Background()); err != nil {
		t.Fatalf("ensureTables: %v", err)
	}
	if !fake.has("MODIFY TTL toDateTime(observed_at) + INTERVAL 48 HOUR") {
		t.Errorf("configured retention not applied: %v", fake.queries())
	}
}

// TestEnsureTablesRemovesTTLWhenDisabled 保留周期 <= 0 时与关系库同语义：
// 禁用自动清理（REMOVE TTL），建表语句也不带 TTL。
func TestEnsureTablesRemovesTTLWhenDisabled(t *testing.T) {
	withRetention(t, 0)
	fake := &fakeClickHouse{}
	srv := fake.start(t)

	if _, err := newClickHouseMirror(srv.URL, "telemetry_db", "u", "p"); err != nil {
		t.Fatalf("newClickHouseMirror: %v", err)
	}
	if fake.has("TTL toDateTime(observed_at) + INTERVAL") {
		t.Errorf("TTL must be absent when retention disabled: %v", fake.queries())
	}
	if !fake.has("ALTER TABLE telemetry_db.bpf_histogram_buckets REMOVE TTL") {
		t.Error("bucket table TTL not removed")
	}
	if !fake.has("ALTER TABLE telemetry_db.manage_bpf_kernel_events REMOVE TTL") {
		t.Error("event table TTL not removed")
	}
}

// TestEnsureTablesTolerateTTLFailure ALTER 失败不应让镜像不可用
// （镜像本身是 best-effort 面，清理由 RunRetention 的 purge 兜底）。
func TestEnsureTablesTolerateTTLFailure(t *testing.T) {
	withRetention(t, 720)
	fake := &fakeClickHouse{failOn: "ALTER TABLE"}
	srv := fake.start(t)

	if _, err := newClickHouseMirror(srv.URL, "telemetry_db", "u", "p"); err != nil {
		t.Fatalf("TTL apply failure must not break the mirror: %v", err)
	}
	if !fake.has("CREATE TABLE IF NOT EXISTS telemetry_db.manage_bpf_kernel_events") {
		t.Error("tables should still be created when ALTER fails")
	}
}

// TestPurgeBefore 按 observed_at 主动删除过期行（表级 TTL 的及时兜底）。
func TestPurgeBefore(t *testing.T) {
	withRetention(t, 720)
	fake := &fakeClickHouse{}
	srv := fake.start(t)

	mirror, err := newClickHouseMirror(srv.URL, "telemetry_db", "u", "p")
	if err != nil {
		t.Fatalf("newClickHouseMirror: %v", err)
	}
	cutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := mirror.purgeBefore(context.Background(), cutoff); err != nil {
		t.Fatalf("purgeBefore: %v", err)
	}
	want := "ALTER TABLE telemetry_db.bpf_histogram_buckets DELETE WHERE observed_at < '2026-12-01 00:00:00.000'"
	if !fake.has(want) {
		t.Errorf("missing purge statement %q: %v", want, fake.queries())
	}
	if !fake.has("ALTER TABLE telemetry_db.manage_bpf_kernel_events DELETE WHERE observed_at <") {
		t.Error("event table purge statement missing")
	}
}

// TestPurgeBeforeNilMirror 未启用 ClickHouse 时不报错。
func TestPurgeBeforeNilMirror(t *testing.T) {
	var mirror *clickhouseMirror
	if err := mirror.purgeBefore(context.Background(), time.Now()); err != nil {
		t.Fatalf("nil mirror purge must be no-op: %v", err)
	}
}

// TestChTTLSuffix 表达式口径：按 observed_at、按小时、禁用时为空。
func TestChTTLSuffix(t *testing.T) {
	if got := chTTLSuffix(720); got != " TTL toDateTime(observed_at) + INTERVAL 720 HOUR" {
		t.Errorf("unexpected TTL suffix: %q", got)
	}
	if got := chTTLSuffix(0); got != "" {
		t.Errorf("disabled retention must yield empty suffix, got %q", got)
	}
	if got := chTTLSuffix(-1); got != "" {
		t.Errorf("negative retention must yield empty suffix, got %q", got)
	}
}

// TestChTTLExpr ALTER 用的表达式不带 TTL 关键字（避免 MODIFY TTL TTL …）。
func TestChTTLExpr(t *testing.T) {
	if got := chTTLExpr(720); got != "toDateTime(observed_at) + INTERVAL 720 HOUR" {
		t.Errorf("unexpected TTL expr: %q", got)
	}
	if got := chTTLExpr(0); got != "" {
		t.Errorf("disabled retention must yield empty expr, got %q", got)
	}
	if got := chTTLExpr(-1); got != "" {
		t.Errorf("negative retention must yield empty expr, got %q", got)
	}
}
