package dao

import (
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestRollupMySQLBuckets 使用连接级临时表，覆盖非整点、桶边界和相邻序列。
func TestRollupMySQLBuckets(t *testing.T) {
	ctx := t.Context()
	err := openTestMySQL(t).Connection(func(conn *gorm.DB) error {
		conn = conn.Session(&gorm.Session{NewDB: true})
		if err := conn.Exec(`CREATE TEMPORARY TABLE metric_samples (
			id BIGINT AUTO_INCREMENT PRIMARY KEY, agent_id BIGINT, metric VARCHAR(64),
			value DOUBLE, ts DATETIME(3), ts_unix BIGINT, INDEX(ts))`).Error; err != nil {
			return err
		}
		if err := conn.Exec(`CREATE TEMPORARY TABLE metric_rollups (
			id BIGINT AUTO_INCREMENT PRIMARY KEY, agent_id BIGINT, metric VARCHAR(64),
			step_sec INT, bucket BIGINT, avg DOUBLE, min DOUBLE, max DOUBLE, sum DOUBLE,
			cnt BIGINT, updated_at DATETIME(3), UNIQUE KEY (agent_id, metric, step_sec, bucket))`).Error; err != nil {
			return err
		}
		if err := conn.Exec(`CREATE TEMPORARY TABLE metric_rollup_states (
			step_sec INT PRIMARY KEY, last_bucket BIGINT, updated_at DATETIME(3))`).Error; err != nil {
			return err
		}
		const start int64 = 1800000000
		for _, s := range []struct {
			agent  int
			offset int64
			value  int
		}{{1, -1, 80}, {1, 0, 10}, {1, 61, 20}, {1, 299, 30}, {2, 299, 50}, {1, 300, 40}, {1, 600, 90}} {
			if err := conn.Exec("INSERT INTO metric_samples(agent_id,metric,value,ts,ts_unix) VALUES (?, 'cpu', ?, ?, ?)",
				s.agent, s.value, time.Unix(start+s.offset, 0).UTC(), start+s.offset).Error; err != nil {
				return err
			}
		}
		repo := &MetricRepository{db: conn}
		rows, err := repo.AggregateRawBucketRange(ctx, start, start+600, 300)
		if err != nil {
			return err
		}
		if len(rows) != 3 {
			t.Fatalf("got %d buckets, want 3", len(rows))
		}
		for i := range 2 {
			if err := repo.StoreRollupRange(ctx, start, start+600, 300); err != nil {
				return err
			}
			state, err := repo.RollupStateGet(ctx, 300)
			if err != nil || state == nil || state.LastBucket != start+300 {
				t.Fatalf("wrong rollup state on pass %d: %+v, %v", i+1, state, err)
			}
			var got []model.MetricRollup
			if err := conn.Order("agent_id,bucket").Find(&got).Error; err != nil {
				return err
			}
			if len(got) != 3 || got[0].Bucket != start || got[0].AgentID != 1 ||
				got[0].Cnt != 3 || got[0].Sum != 60 || got[0].Avg != 20 || got[0].Min != 10 || got[0].Max != 30 ||
				got[1].Bucket != start+300 || got[1].Cnt != 1 || got[1].Sum != 40 ||
				got[2].AgentID != 2 || got[2].Bucket != start || got[2].Sum != 50 {
				t.Fatalf("incorrect rollup on pass %d: %+v", i+1, got)
			}
		}
		// 用五分钟桶计算一小时统计，必须按目标时间桶合并并按样本数加权。
		combined, err := repo.AggregateRollup(ctx, []uint64{1}, "cpu",
			time.Unix(start, 0), time.Unix(start+599, 0), 300, 3600, 10)
		if err != nil || len(combined) != 1 || combined[0].Cnt != 4 || combined[0].Avg != 25 {
			t.Fatalf("combined buckets = %+v, err = %v", combined, err)
		}
		if err := repo.StoreRollupRange(ctx, start, start+7200, 3600); err != nil {
			return err
		}
		state, err := repo.RollupStateGet(ctx, 3600)
		if err != nil || state == nil || state.LastBucket != start+3600 {
			t.Fatalf("missing cursor for empty hour: %+v, %v", state, err)
		}
		// 本段游标写入失败时，数据也须回滚。该表只存在于本连接。
		if err := conn.Exec("ALTER TABLE metric_rollup_states RENAME COLUMN last_bucket TO absent").Error; err != nil {
			return err
		}
		if err := repo.StoreRollupRange(ctx, start+600, start+900, 300); err == nil {
			t.Fatal("missing cursor column should fail")
		}
		var count int64
		if err := conn.Model(&model.MetricRollup{}).Where("step_sec = ? AND bucket = ?", 300, start+600).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("uncommitted snapshot persisted: count=%d, err=%v", count, err)
		}
		if err := conn.Exec("ALTER TABLE metric_rollup_states RENAME COLUMN absent TO last_bucket").Error; err != nil {
			return err
		}
		checkRollupRepair(t, repo)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
