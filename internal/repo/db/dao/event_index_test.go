package dao

import (
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
)

// TestTaskTerminalCompositeIndexes issue #101：任务终态巡检的四条
// 「水位之后进入终态」查询必须走 (status, updated_at|finished_at) 复合索引
// 的范围扫描——四张表此前没有任何以该两列开头的索引，每 15 秒一轮全表
// 扫描历史终态行（EXPLAIN 是 SCAN + TEMP B-TREE），成本随历史总量线性。
func TestTaskTerminalCompositeIndexes(t *testing.T) {
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	for _, want := range []struct{ table, index string }{
		{"command_actions", "idx_action_status_updated"},
		{"diagnosis_tasks", "idx_diagnosis_status_updated"},
		{"ops_tasks", "idx_ops_task_status_finished"},
		{"repository_tasks", "idx_repo_task_status_finished"},
	} {
		if !db.GetDB().Migrator().HasIndex(want.table, want.index) {
			t.Fatalf("missing composite index %s on %s (issue #101)", want.index, want.table)
		}
	}

	// EXPLAIN QUERY PLAN：四条巡检查询必须是索引范围扫描（SEARCH ...），
	// 不允许全表 SCAN。
	plans := []struct {
		name, query string
		args        []any
		forbidden   string
	}{
		{"command_actions", `SELECT id FROM command_actions
			WHERE updated_at > ? AND status IN ('success','failed','timeout')
			ORDER BY updated_at ASC LIMIT 500`, []any{time.Now().UTC().Add(-time.Hour)}, "SCAN command_actions"},
		{"ops_tasks", `SELECT id FROM ops_tasks
			WHERE finished_at IS NOT NULL AND finished_at > ? AND status IN ('success','failed')
			ORDER BY finished_at ASC LIMIT 500`, []any{time.Now().UTC().Add(-time.Hour)}, "SCAN ops_tasks"},
		{"diagnosis_tasks", `SELECT id FROM diagnosis_tasks
			WHERE updated_at > ? AND status IN ('succeeded','failed')
			ORDER BY updated_at ASC LIMIT 500`, []any{time.Now().UTC().Add(-time.Hour)}, "SCAN diagnosis_tasks"},
		{"repository_tasks", `SELECT id FROM repository_tasks
			WHERE finished_at > ? AND status IN ('success','failed')
			ORDER BY finished_at ASC LIMIT 500`, []any{time.Now().UTC().Add(-time.Hour)}, "SCAN repository_tasks"},
	}
	for _, p := range plans {
		rows, err := db.GetDB().Raw("EXPLAIN QUERY PLAN "+p.query, p.args...).Rows()
		if err != nil {
			t.Fatalf("explain %s: %v", p.name, err)
		}
		var detail string
		cols, _ := rows.Columns()
		detailIdx := len(cols) - 1
		for i := range cols {
			if strings.EqualFold(cols[i], "detail") {
				detailIdx = i
			}
		}
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		for rows.Next() {
			if err := rows.Scan(ptrs...); err != nil {
				_ = rows.Close()
				t.Fatalf("scan plan %s: %v", p.name, err)
			}
			if s, ok := values[detailIdx].(string); ok {
				detail += s + "\n"
			}
		}
		_ = rows.Close()
		if strings.Contains(detail, p.forbidden) {
			t.Fatalf("%s query does a full scan, want index range search:\n%s", p.name, detail)
		}
	}
}
