package integration

import (
	"context"
	"testing"
	"time"

	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestMetricNamesReadsCatalogNotSamples 指标名查询走维度表（issue #68）：
// 上报后 Ingest 登记 (project_id, metric)，names 只点查 metric_catalog——
// 清空 metric_samples 后仍返回全部指标名，证明查询不再依赖采样表扫描。
func TestMetricNamesReadsCatalogNotSamples(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := metricsvc.NewService()
	if err := svc.Ingest(ctx, e.agent.ID, []metricsvc.Sample{
		{Metric: "cpu_usage", Value: 1, TS: time.Now().Unix()},
		{Metric: "mem_usage", Value: 2, TS: time.Now().Unix()},
	}); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	names, err := svc.Names(ctx, e.admin, e.project.ID)
	if err != nil {
		t.Fatalf("names: %v", err)
	}
	if len(names) != 2 || names[0] != "cpu_usage" || names[1] != "mem_usage" {
		t.Fatalf("names = %v, want [cpu_usage mem_usage]", names)
	}
	// 维度表行数有界 = 项目指标基数（点查行数，而非 300 万行扫描）。
	var catalogRows int64
	if err := db.GetDB().Model(&model.MetricCatalog{}).
		Where("project_id = ?", e.project.ID).Count(&catalogRows).Error; err != nil {
		t.Fatalf("count catalog: %v", err)
	}
	if catalogRows != 2 {
		t.Fatalf("catalog rows = %d, want 2", catalogRows)
	}
	// 关键判据：采样表清空后 names 依旧返回——查询面不触碰 metric_samples。
	if err := db.GetDB().Where("1 = 1").Delete(&model.MetricSample{}).Error; err != nil {
		t.Fatalf("delete samples: %v", err)
	}
	after, err := svc.Names(ctx, e.admin, e.project.ID)
	if err != nil {
		t.Fatalf("names after purge: %v", err)
	}
	if len(after) != 2 {
		t.Fatalf("names after purge = %v, want catalog-backed [cpu_usage mem_usage]", after)
	}
}

// TestMetricNamesFallbackBackfillsCatalog 维度表为空（升级前存量数据 /
// 直插采样未走上报面）时兜底走旧查询并当场回填：本次返回正确，后续请求
// 进入快路径（采样表清空后仍可读）。
func TestMetricNamesFallbackBackfillsCatalog(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if err := dao.NewMetricRepository().Insert(ctx, []*model.MetricSample{
		{AgentID: e.agent.ID, Metric: "disk_usage", Value: 3, TS: time.Now().UTC()},
		{AgentID: e.agent.ID, Metric: "net_rx", Value: 4, TS: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("insert samples: %v", err)
	}
	svc := metricsvc.NewService()
	names, err := svc.Names(ctx, e.admin, e.project.ID)
	if err != nil {
		t.Fatalf("names: %v", err)
	}
	if len(names) != 2 || names[0] != "disk_usage" || names[1] != "net_rx" {
		t.Fatalf("names = %v, want [disk_usage net_rx]", names)
	}
	// 兜底已回填维度表。
	var catalogRows int64
	if err := db.GetDB().Model(&model.MetricCatalog{}).
		Where("project_id = ?", e.project.ID).Count(&catalogRows).Error; err != nil {
		t.Fatalf("count catalog: %v", err)
	}
	if catalogRows != 2 {
		t.Fatalf("catalog rows = %d, want 2 (fallback backfilled)", catalogRows)
	}
	// 采样清空后：维度已有 → 快路径返回，不再依赖采样表。
	if err := db.GetDB().Where("1 = 1").Delete(&model.MetricSample{}).Error; err != nil {
		t.Fatalf("delete samples: %v", err)
	}
	again, err := svc.Names(ctx, e.admin, e.project.ID)
	if err != nil || len(again) != 2 {
		t.Fatalf("names after purge = %v err %v, want catalog fast path", again, err)
	}
}
