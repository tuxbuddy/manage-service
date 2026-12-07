package metric

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestClickHouseStoreIntegration 连接真实 ClickHouse（CLICKHOUSE_TEST_URL）。
// 未设置环境变量时跳过；docker compose 见 deploy/e2e/compose.yaml。
func TestClickHouseStoreIntegration(t *testing.T) {
	baseURL := os.Getenv("CLICKHOUSE_TEST_URL")
	if baseURL == "" {
		t.Skip("CLICKHOUSE_TEST_URL is not set")
	}
	database := os.Getenv("CLICKHOUSE_TEST_DATABASE")
	if database == "" {
		database = "manage_e2e"
	}
	table := os.Getenv("CLICKHOUSE_TEST_TABLE")
	if table == "" {
		table = "metrics_it"
	}
	store, err := newClickHouseStore(conf.ClickHouseConfig{
		URL: baseURL, Database: database, Table: table,
		User: os.Getenv("CLICKHOUSE_TEST_USER"), Password: os.Getenv("CLICKHOUSE_TEST_PASSWORD"),
	})
	if err != nil {
		t.Fatalf("connect ClickHouse: %v", err)
	}
	ctx := context.Background()
	agentID := uint64(time.Now().UnixNano()%1_000_000_000) + 1
	now := time.Now().UTC().Truncate(time.Millisecond)
	samples := []*model.MetricSample{
		{AgentID: agentID, Metric: "e2e_cpu", Value: 1.5, Tags: `{"host":"e2e"}`, TS: now.Add(-2 * time.Second)},
		{AgentID: agentID, Metric: "e2e_cpu", Value: 2.5, Tags: `{"host":"e2e"}`, TS: now.Add(-time.Second)},
		{AgentID: agentID, Metric: "e2e_load", Value: 0.7, Tags: "", TS: now.Add(-time.Second)},
	}
	if err := store.Insert(ctx, samples); err != nil {
		t.Fatalf("insert: %v", err)
	}
	// MergeTree 写入是异步可见的，给一个短暂窗口。
	deadline := time.Now().Add(10 * time.Second)
	var rows []*model.MetricSample
	for {
		rows, err = store.Query(ctx, []uint64{agentID}, "e2e_cpu",
			now.Add(-time.Minute), now.Add(time.Minute), 10)
		if err == nil && len(rows) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("query rows = %d err %v", len(rows), err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if rows[0].Value != 1.5 || rows[1].Value != 2.5 {
		t.Fatalf("rows = %+v", rows)
	}
	latest, err := store.Latest(ctx, agentID)
	if err != nil || len(latest) != 2 {
		t.Fatalf("latest = %+v err %v", latest, err)
	}
	for _, row := range latest {
		if row.Metric == "e2e_cpu" && row.Value != 2.5 {
			t.Fatalf("latest cpu = %+v", row)
		}
	}
	names, err := store.Names(ctx, []uint64{agentID})
	if err != nil || len(names) != 2 || names[0] != "e2e_cpu" || names[1] != "e2e_load" {
		t.Fatalf("names = %+v err %v", names, err)
	}
}
