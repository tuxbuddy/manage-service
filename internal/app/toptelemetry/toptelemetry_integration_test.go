// toptelemetry_integration_test.go 路径 A 的运行时背书（ADR-0002 §决策 1）：
// 进程级 Top-K 必须随指标面**选层**进 ClickHouse——启用 CH 时只写镜像面、
// 查询也从镜像面读回，而不是永远只落关系库（原实现直插 dao，与 ADR 把
// Top-K 归给 ClickHouse 的口径相反，且 CH 启用时两面数据分处两库）。
package toptelemetry

import (
	"context"
	"os"
	"testing"
	"time"

	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func TestTopKIngestAndQueryThroughClickHouse(t *testing.T) {
	baseURL := os.Getenv("CLICKHOUSE_TEST_URL")
	if baseURL == "" {
		t.Skip("CLICKHOUSE_TEST_URL is not set")
	}
	agentID, admin := newTopKTestEnv(t)

	// 全局配置注入 CH（用独立表，避免与指标面集成用例互踩），并清掉
	// 进程内 store 单例让它按新配置重建。
	conf.GlobalConfig.ClickHouse = conf.ClickHouseConfig{
		URL:      baseURL,
		Database: envOr("CLICKHOUSE_TEST_DATABASE", "manage_e2e"),
		Table:    "topk_metrics_it",
		User:     os.Getenv("CLICKHOUSE_TEST_USER"),
		Password: os.Getenv("CLICKHOUSE_TEST_PASSWORD"),
	}
	metricsvc.ResetClickHouseStoreForTest()
	t.Cleanup(metricsvc.ResetClickHouseStoreForTest)

	ctx := context.Background()
	svc := NewService()
	metricName := MetricPrefix + "it." + time.Now().UTC().Format("20060102150405.000000000")
	ts := time.Now().UTC()
	result, err := svc.Ingest(ctx, agentID, Snapshot{
		Metric: metricName, TS: ts.Unix(),
		Entries: []Entry{
			{PID: 7, Comm: "cpu-hog", Value: 87.5},
			{PID: 9, Comm: "db", Value: 12.5},
		},
	})
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if result.Accepted != 2 || result.Dropped != 0 {
		t.Fatalf("ingest result = %+v, want accepted=2 dropped=0", result)
	}

	// 选层断言：CH 启用时关系库不留副本（否则就是双写，与指标面口径不符）。
	if n := countRows(t, agentID, metricName); n != 0 {
		t.Fatalf("relational rows = %d, want 0（CH 启用时不应写关系库）", n)
	}

	store := metricsvc.NewService()
	t.Cleanup(func() {
		// 用独立表，测试收尾整表清空，避免跨次运行累积。
		_, _ = store.PurgeBefore(context.Background(), time.Now().UTC().Add(time.Hour))
	})

	// MergeTree 写入异步可见，轮询直到镜像面可读。
	agent, err := dao.NewAgentRepository().GetByID(ctx, agentID)
	if err != nil {
		t.Fatalf("load agent: %v", err)
	}
	from, to := ts.Add(-time.Minute), ts.Add(time.Minute)
	deadline := time.Now().Add(15 * time.Second)
	var rows []*model.MetricSample
	for {
		rows, err = store.QuerySamples(ctx, agent.ProjectID, agentID, metricName, from, to, 10)
		if err == nil && len(rows) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("mirror query rows = %d err = %v（Top-K 未进 CH）", len(rows), err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if rows[0].Value != 87.5 && rows[1].Value != 87.5 {
		t.Fatalf("mirror rows = %+v, want 含 87.5", rows)
	}

	// 查询面同样从镜像面读回：TopK 结果与关系库路径一致。
	list, err := svc.TopK(ctx, admin, Query{
		ProjectID: agent.ProjectID, AgentID: agentID,
		Metric: metricName, From: from, To: to,
	}, 10)
	if err != nil {
		t.Fatalf("topk query: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("topk series = %d, want 2", len(list))
	}
	if list[0].Rank != 1 || list[0].PID != 7 || list[0].Comm != "cpu-hog" || list[0].Sum != 87.5 {
		t.Fatalf("topk[0] = %+v, want rank=1 pid=7 comm=cpu-hog sum=87.5", list[0])
	}
}
