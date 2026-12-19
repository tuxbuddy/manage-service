package audit

import (
	"context"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestRecordBatchCreatesRows(t *testing.T) {
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	svc := NewService()
	entries := []Entry{
		{UserID: 1, Username: "admin", Action: model.AuditActionWrite, Method: "POST", Path: "/api/v1/x", Status: 200, RequestID: "req-1"},
		{UserID: 1, Username: "admin", Action: model.AuditActionWrite, Method: "POST", Path: "/api/v1/y", Status: 201, RequestID: "req-2"},
		{UserID: 1, Username: "admin", Action: model.AuditActionWrite, Method: "DELETE", Path: "/api/v1/z", Status: 204, RequestID: "req-3"},
	}
	svc.RecordBatch(context.Background(), entries)
	rows, _, err := dao.NewAuditRepository().List(context.Background(), dao.AuditFilter{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	seen := map[string]bool{}
	for _, row := range rows {
		seen[row.RequestID] = true
		if row.Username != "admin" || row.ActorID != "1" || row.ActorType != model.ActorTypeUser {
			t.Fatalf("unexpected actor fields: %+v", row)
		}
	}
	for _, id := range []string{"req-1", "req-2", "req-3"} {
		if !seen[id] {
			t.Fatalf("missing request_id %s in %v", id, seen)
		}
	}
}
