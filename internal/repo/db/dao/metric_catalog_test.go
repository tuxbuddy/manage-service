package dao

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newMetricTestDB 打开独立内存 sqlite 并建齐指标域表（采样 + 维度 + 节点）。
func newMetricTestDB(t testing.TB) (*gorm.DB, *MetricRepository) {
	t.Helper()
	gormDB, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())),
		&gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := gormDB.AutoMigrate(&model.Agent{}, &model.MetricSample{}, &model.MetricCatalog{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return gormDB, &MetricRepository{db: gormDB}
}

// TestNamesFromCatalogScopedAndSorted 维度表查询按项目隔离、按指标名有序
// （唯一索引 (project_id, metric) 保证顺序，免 ORDER BY 排序开销）。
func TestNamesFromCatalogScopedAndSorted(t *testing.T) {
	gormDB, repo := newMetricTestDB(t)
	ctx := context.Background()
	if err := repo.EnsureCatalog(ctx, 1, []string{"cpu_usage", "mem_usage", "cpu_usage"}); err != nil {
		t.Fatalf("ensure catalog p1: %v", err)
	}
	if err := repo.EnsureCatalog(ctx, 2, []string{"disk_usage"}); err != nil {
		t.Fatalf("ensure catalog p2: %v", err)
	}
	names, err := repo.NamesFromCatalog(ctx, 1)
	if err != nil {
		t.Fatalf("names p1: %v", err)
	}
	if len(names) != 2 || names[0] != "cpu_usage" || names[1] != "mem_usage" {
		t.Fatalf("names p1 = %v, want [cpu_usage mem_usage] (dedup + sorted)", names)
	}
	other, err := repo.NamesFromCatalog(ctx, 2)
	if err != nil || len(other) != 1 || other[0] != "disk_usage" {
		t.Fatalf("names p2 = %v err %v, want [disk_usage]", other, err)
	}
	// 幂等：重复登记不产生重复行（唯一索引兜底）。
	if err := repo.EnsureCatalog(ctx, 1, []string{"cpu_usage"}); err != nil {
		t.Fatalf("ensure catalog again: %v", err)
	}
	var count int64
	if err := gormDB.Model(&model.MetricCatalog{}).Count(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 3 {
		t.Fatalf("catalog rows = %d, want 3 (idempotent upsert)", count)
	}
	// 空入参短路：不写库不报错。
	if err := repo.EnsureCatalog(ctx, 0, []string{"x"}); err != nil {
		t.Fatalf("ensure catalog project 0: %v", err)
	}
}

// TestNamesFromCatalogQueryPlan 执行计划断言（issue #68 判据）：
// names 查询走 metric_catalog 唯一索引点查，零采样表扫描、零临时 B-Tree
// 排序——这是「不再全表扫 294 万行」的查询形态证明（比墙钟耗时断言稳定）。
func TestNamesFromCatalogQueryPlan(t *testing.T) {
	gormDB, _ := newMetricTestDB(t)
	plan := explainPlan(t, gormDB,
		"SELECT metric FROM metric_catalog WHERE project_id = ? ORDER BY metric", 1)
	if !strings.Contains(plan, "metric_catalog") {
		t.Fatalf("plan %q does not touch metric_catalog", plan)
	}
	if !strings.Contains(plan, "USING") {
		t.Fatalf("plan %q does not use an index (want SEARCH ... USING INDEX)", plan)
	}
	if strings.Contains(plan, "metric_samples") {
		t.Fatalf("plan %q scans metric_samples — names must not touch the sample table", plan)
	}
	if strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("plan %q sorts via temp b-tree — unique index should provide order", plan)
	}
}

// TestNamesLegacyQueryPlanIsKnownSlow 保留旧路径的执行计划快照：JOIN agents
// + DISTINCT 需要临时 B-Tree 排序（issue #68 的 3.7s 慢 SQL 形态）。本断言
// 钉住「兜底路径确实重」的事实，防止有人误把兜底当快路径调用。
func TestNamesLegacyQueryPlanIsKnownSlow(t *testing.T) {
	gormDB, _ := newMetricTestDB(t)
	plan := explainPlan(t, gormDB,
		"SELECT DISTINCT m.metric FROM metric_samples AS m "+
			"JOIN agents AS a ON a.id = m.agent_id WHERE a.project_id = ? "+
			"ORDER BY m.metric ASC", 1)
	// 别名 m 掩盖了真实表名，用采样表索引名锚定「扫的是采样表」。
	if !strings.Contains(plan, "idx_metric_agent_name_ts") && !strings.Contains(plan, "SCAN m") {
		t.Fatalf("plan %q should scan metric_samples via idx_metric_agent_name_ts", plan)
	}
	if !strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("plan %q should need a temp b-tree for DISTINCT — "+
			"若已不需要说明可移除兜底路径", plan)
	}
}

// explainPlan 返回 SQLite EXPLAIN QUERY PLAN 的 detail 文本。
func explainPlan(t *testing.T, gormDB *gorm.DB, sql string, args ...any) string {
	t.Helper()
	rows, err := gormDB.Raw("EXPLAIN QUERY PLAN "+sql, args...).Rows()
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("explain columns: %v", err)
	}
	var parts []string
	for rows.Next() {
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("explain scan: %v", err)
		}
		// detail 是最后一列（id, parent, notused, detail）。
		parts = append(parts, fmt.Sprint(values[len(values)-1]))
	}
	return strings.Join(parts, " | ")
}

// ===== 查询形态成本对比（证据留存，非墙钟断言——避免 flake）=====
//
// 5 万采样 / 3 项目规模下对比：维度表点查 vs 旧全表扫 DISTINCT。
// 生产 294 万行规模差距按行数同向放大（旧路径 3.7s 见 issue #68）。

func seedNamesBenchmark(b *testing.B, gormDB *gorm.DB, repo *MetricRepository) {
	b.Helper()
	// 幂等：benchmark 框架按 b.N 探针多次进入本函数，同一 t.Name() 共享
	// 同一内存库——采样表非空即已播种，直接跳过（否则重复插桩撞唯一键）。
	var seeded int64
	if err := gormDB.Model(&model.MetricSample{}).Count(&seeded).Error; err != nil {
		b.Fatalf("count samples: %v", err)
	}
	if seeded > 0 {
		return
	}
	ctx := context.Background()
	for p := uint64(1); p <= 3; p++ {
		if err := repo.EnsureCatalog(ctx, p, []string{
			fmt.Sprintf("metric_a_%d", p), fmt.Sprintf("metric_b_%d", p), "metric_shared",
		}); err != nil {
			b.Fatalf("ensure catalog: %v", err)
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := gormDB.Create(&model.Agent{AgentUUID: "uuid-bench", ProjectID: 1,
		Hostname: "bench", Status: model.AgentStatusAllowed, AgentInstalled: true}).Error; err != nil {
		b.Fatalf("create agent: %v", err)
	}
	samples := make([]*model.MetricSample, 0, 50000)
	for i := 0; i < 50000; i++ {
		samples = append(samples, &model.MetricSample{
			AgentID: 1, Metric: fmt.Sprintf("metric_%d", i%3), Value: float64(i),
			TS: now.Add(-time.Duration(i) * time.Second),
		})
	}
	if err := repo.Insert(ctx, samples); err != nil {
		b.Fatalf("insert: %v", err)
	}
}

// BenchmarkNamesFromCatalog 快路径：唯一索引点查（微秒级，行数 = 指标基数）。
func BenchmarkNamesFromCatalog(b *testing.B) {
	gormDB, repo := newMetricTestDB(b)
	seedNamesBenchmark(b, gormDB, repo)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := repo.NamesFromCatalog(ctx, 1); err != nil {
			b.Fatalf("names: %v", err)
		}
	}
}

// BenchmarkNamesLegacyScan 旧路径：JOIN + DISTINCT 全表扫（issue #68 的 3.7s 形态）。
func BenchmarkNamesLegacyScan(b *testing.B) {
	gormDB, repo := newMetricTestDB(b)
	seedNamesBenchmark(b, gormDB, repo)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := repo.Names(ctx, 1); err != nil {
			b.Fatalf("names legacy: %v", err)
		}
	}
}
