package metric

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestIngestCachesAgentStateAndCatalog(t *testing.T) {
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ResetMetricCachesForTest()
	t.Cleanup(ResetMetricCachesForTest)

	ctx := context.Background()
	now := time.Now().UTC()
	agent := &model.Agent{
		AgentUUID: "metric-cache-agent", ProjectID: 1, Hostname: "node-1", IP: "10.0.0.1",
		MAC: "aa:bb:cc:dd:ee:01", AgentInstalled: true, Status: model.AgentStatusAllowed,
		RegisteredAt: now, LastSeenAt: now,
	}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}

	var agentsQueries, catalogQueries atomic.Int64
	db.GetDB().Callback().Query().Before("gorm:query").Register("test:metric-cache-count", func(tx *gorm.DB) {
		switch tx.Statement.Table {
		case "agents":
			agentsQueries.Add(1)
		case "metric_catalog":
			catalogQueries.Add(1)
		}
	})
	defer db.GetDB().Callback().Query().Before("gorm:query").Remove("test:metric-cache-count")

	svc := NewService()
	samples := []Sample{{Metric: "cpu_usage", Value: 1.5, TS: now.Unix()}, {Metric: "mem_usage", Value: 2.5, TS: now.Unix()}}
	if err := svc.Ingest(ctx, agent.ID, samples); err != nil {
		t.Fatalf("first ingest: %v", err)
	}
	if agentsQueries.Load() != 1 || catalogQueries.Load() == 0 {
		t.Fatalf("first ingest queries: agents=%d catalog=%d, want agents=1 catalog>0",
			agentsQueries.Load(), catalogQueries.Load())
	}
	agentsQueries.Store(0)
	catalogQueries.Store(0)
	if err := svc.Ingest(ctx, agent.ID, samples); err != nil {
		t.Fatalf("second ingest: %v", err)
	}
	if agentsQueries.Load() != 0 || catalogQueries.Load() != 0 {
		t.Fatalf("second ingest hit catalog/agent DB: agents=%d catalog=%d, want 0/0",
			agentsQueries.Load(), catalogQueries.Load())
	}

	// 新指标名仍会自动登记（缓存只跳过已知集合）。
	if err := svc.Ingest(ctx, agent.ID, []Sample{{Metric: "disk_usage", Value: 3.5, TS: now.Unix()}}); err != nil {
		t.Fatalf("ingest new metric: %v", err)
	}
	if catalogQueries.Load() == 0 {
		t.Fatalf("new metric should query/register metric_catalog")
	}
}
