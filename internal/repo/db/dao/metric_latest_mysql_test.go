package dao

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestLatestMySQLContention 仅在明确指定的临时测试库中建立独立表。
// 同时覆盖并发批量 upsert、同键乱序补报、超过单批上限及同秒更正。
func TestLatestMySQLContention(t *testing.T) {
	db := openTestMySQL(t)
	table := fmt.Sprintf("metric_latest_test_%d", time.Now().UnixNano())
	if err := db.Table(table).Migrator().CreateTable(&model.MetricLatest{}); err != nil {
		t.Fatalf("create test table: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Migrator().DropTable(table); err != nil {
			t.Errorf("clean up test table: %v", err)
		}
	})
	repo := &MetricRepository{db: db.Table(table)}
	const agents, writers, width, rounds = 6, 12, 45, 10
	ctx := t.Context()
	batch := func(id uint64, ts int64, width int) []*model.MetricLatest {
		rows := make([]*model.MetricLatest, width)
		for i := range rows {
			rows[i] = &model.MetricLatest{AgentID: id, Metric: fmt.Sprintf("m_%03d", i), TS: ts,
				Value: float64(ts), UpdatedAt: time.Unix(1700000000+ts, 0).UTC()}
		}
		return rows
	}
	// 第一次写入独立的多批次数据，预填唯一索引，后续覆盖更新和插入交错。
	if err := repo.LatestUpsert(ctx, batch(100, 1, 125)); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			<-start
			id := uint64(w%agents + 1)
			for round := range rounds {
				ts := int64(round*writers + w + 1)
				rows := batch(id, ts, width)
				if err := repo.LatestUpsert(ctx, rows); err != nil {
					t.Errorf("agent %d stamp %d: %v", id, ts, err)
					return
				}
				if rows[0].ID != 0 {
					t.Error("attempt leaked generated ID into caller data")
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
	for id := 1; id <= agents; id++ {
		if err := repo.LatestUpsert(ctx, batch(uint64(id), 1, width)); err != nil {
			t.Fatal(err)
		}
		var got []model.MetricLatest
		if err := db.Table(table).Where("agent_id = ?", id).Find(&got).Error; err != nil || len(got) != width {
			t.Fatalf("agent %d count = %d, err = %v", id, len(got), err)
		}
		want := int64(rounds*writers - agents + id)
		for _, row := range got {
			if row.TS != want || row.Value != float64(want) || row.UpdatedAt.Unix() != 1700000000+want {
				t.Fatalf("agent %d, want latest %d, got %+v", id, want, row)
			}
		}
	}
	correction := batch(100, 1, 125)
	correction[0].Value = 55
	if err := repo.LatestUpsert(ctx, correction); err != nil {
		t.Fatal(err)
	}
	var first model.MetricLatest
	if err := db.Table(table).Where("agent_id = ? AND metric = ?", 100, "m_000").First(&first).Error; err != nil || first.Value != 55 {
		t.Fatalf("same-time correction = %v, err = %v", first.Value, err)
	}
}
