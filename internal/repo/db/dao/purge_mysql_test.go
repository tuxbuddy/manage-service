package dao

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// TestPurgeMySQLBatches 验证真实 MySQL 的删除语法、单批上限和保留边界。
// 使用独立测试表，不读写已有业务表。
func TestPurgeMySQLBatches(t *testing.T) {
	db := openTestMySQL(t)
	table := fmt.Sprintf("purge_test_%d", time.Now().UnixNano())
	if err := db.Exec("CREATE TABLE " + table +
		" (id BIGINT PRIMARY KEY, state VARCHAR(16) NOT NULL, updated_at DATETIME NOT NULL, INDEX(updated_at))").Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Migrator().DropTable(table); err != nil {
			t.Errorf("drop test table: %v", err)
		}
	})
	cutoff := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	old := cutoff.Add(-time.Hour)
	for i := 1; i <= 8; i++ {
		state, ts := "closed", old
		switch i {
		case 6:
			state = "active"
		case 7:
			ts = cutoff
		case 8:
			ts = cutoff.Add(time.Hour)
		}
		if err := db.Exec("INSERT INTO "+table+" VALUES (?, ?, ?)", i, state, ts).Error; err != nil {
			t.Fatal(err)
		}
	}

	const cond = "state = ? AND updated_at < ?"
	ctx := t.Context()
	first := deleteBatch(ctx, db, table, "id", cond, 2, "closed", cutoff)
	if first.Error != nil || first.RowsAffected != 2 {
		t.Fatalf("first batch = (%d, %v), want (2, nil)", first.RowsAffected, first.Error)
	}
	rows, pause := purgeBatchSettings()
	setPurgeBatchForTest(2, 0)
	t.Cleanup(func() { setPurgeBatchForTest(rows, pause) })
	for _, want := range []int64{3, 0} {
		n, err := deleteBatched(ctx, db, table, "id", cond, "closed", cutoff)
		if err != nil || n != want {
			t.Fatalf("remaining purge = (%d, %v), want (%d, nil)", n, err, want)
		}
	}
	var kept []int
	if err := db.Table(table).Order("id").Pluck("id", &kept).Error; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(kept, []int{6, 7, 8}) {
		t.Fatalf("kept IDs = %v, want active, cutoff and fresh rows", kept)
	}
}
