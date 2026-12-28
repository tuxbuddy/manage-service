package bpftelemetry

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func evaluationStore(t *testing.T) *Service {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatal(err)
	}
	return &Service{repo: dao.NewBPFTelemetryRepository()}
}

func TestEvaluationEventPages(t *testing.T) {
	checkEventPages(t, evaluationStore(t))
}

func TestClickHouseEventPages(t *testing.T) {
	baseURL := os.Getenv("CLICKHOUSE_TEST_URL")
	if baseURL == "" {
		t.Skip("CLICKHOUSE_TEST_URL not set")
	}
	database := os.Getenv("CLICKHOUSE_TEST_DATABASE")
	if database == "" {
		database = "manage_e2e"
	}
	user, password := os.Getenv("CLICKHOUSE_TEST_USER"), os.Getenv("CLICKHOUSE_TEST_PASSWORD")
	chExecOpts(t, baseURL, database, user, password, "CREATE DATABASE IF NOT EXISTS "+database, false)
	mirror, err := newClickHouseMirror(baseURL, database, user, password)
	if err != nil {
		t.Fatal(err)
	}
	checkEventPages(t, &Service{ch: mirror})
}

func checkEventPages(t *testing.T, svc *Service) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	id := uint64(now.UnixMilli())
	rows := make([]*model.BPFKernelEvent, 2002)
	for i := range rows {
		rows[i] = &model.BPFKernelEvent{EventID: fmt.Sprintf("%d-evt-%04d", id, i), AgentID: id,
			Kind: "memory.oom", Quality: model.BPFQualityValid, Severity: "critical", Unit: "count", ObservedAt: now, IngestedAt: now}
	}
	rows[1].Quality = model.BPFQualityStale
	if svc.ch != nil {
		if err := svc.ch.InsertEvents(ctx, rows); err != nil {
			t.Fatal(err)
		}
	} else if err := db.GetDB().CreateInBatches(rows, 300).Error; err != nil {
		t.Fatal(err)
	}
	visited := map[string]bool{}
	err := svc.WalkValidEvents(ctx, []uint64{id}, "memory.oom", now.Add(-time.Minute), now.Add(time.Second), func(event *model.BPFKernelEvent) {
		if visited[event.EventID] || event.Quality != model.BPFQualityValid {
			t.Fatalf("invalid or duplicate event %s", event.EventID)
		}
		visited[event.EventID] = true
	})
	if err != nil || len(visited) != 2001 || !visited[rows[0].EventID] {
		t.Fatalf("events=%d err=%v", len(visited), err)
	}
}

func TestEvaluationHistogramPagesAndParentQuality(t *testing.T) {
	svc := evaluationStore(t)
	now := time.Now().UTC()
	const kind = "sched.runqlat"
	samples := []model.BPFHistogramSample{
		{AgentID: 1, EventID: "tail", BucketCount: 1, TotalCount: 1, Kind: kind, Unit: "us", ObservedAt: now, IngestedAt: now, Quality: model.BPFQualityValid},
		{AgentID: 2, EventID: "busy", BucketCount: 20001, TotalCount: 20001, Kind: kind, Unit: "us", ObservedAt: now, IngestedAt: now, Quality: model.BPFQualityValid},
		{AgentID: 3, EventID: "stale", BucketCount: 1, TotalCount: 1, Kind: kind, Unit: "us", ObservedAt: now, IngestedAt: now, Quality: model.BPFQualityStale},
	}
	if err := db.GetDB().Create(&samples).Error; err != nil {
		t.Fatal(err)
	}
	var buckets []model.BPFHistogramBucket
	for i, sample := range samples {
		n := 1
		if i == 1 {
			n = 20001
		}
		for j := 0; j < n; j++ {
			buckets = append(buckets, model.BPFHistogramBucket{SampleID: sample.ID, AgentID: sample.AgentID,
				Kind: kind, LE: float64(j + 1), Count: uint64(j + 1), ObservedAt: now, IngestedAt: now})
		}
	}
	if err := db.GetDB().CreateInBatches(buckets, 500).Error; err != nil {
		t.Fatal(err)
	}
	series, err := svc.AgentQuantileSeries(context.Background(), []uint64{1, 2, 3}, kind, now.Add(-time.Minute), now, 1)
	if err != nil || len(series) != 2 || series[0].AgentID != 1 || series[1].AgentID != 2 || series[1].Slices[0].TotalCount != 20001 || series[1].Slices[0].P95 != 19001 || series[0].Slices[0].LastUnix != now.Unix() {
		t.Fatalf("incomplete window: %+v err=%v", series, err)
	}
}
