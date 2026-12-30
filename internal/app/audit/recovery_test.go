package audit

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func auditDB(t *testing.T) *Service {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.GetDB().AutoMigrate(&model.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	return NewService()
}

func persisted(t *testing.T, n int) []model.AuditLog {
	t.Helper()
	limit := time.Now().Add(15 * time.Second)
	for {
		var rows []model.AuditLog
		if err := db.GetDB().Order("id").Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if len(rows) >= n || time.Now().After(limit) {
			if len(rows) != n {
				t.Fatalf("confirmed %d of %d audit records after database recovery", len(rows), n)
			}
			return rows
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestAuditRecoversCanceledOperation(t *testing.T) {
	svc := auditDB(t)
	ctx, cancel := context.WithCancel(WithRequestID(context.Background(), "operation-1"))
	cancel()
	svc.Record(ctx, Entry{UserID: 7, Username: "operator", Path: "/one", Status: 200})
	row := persisted(t, 1)[0]
	if row.RequestID != "operation-1" || row.ActorID != "7" || row.Path != "/one" || row.Status != 200 {
		t.Fatal("lost identity after cancellation")
	}
}

func TestAuditRecoversBatchWithoutMergingRequestIDs(t *testing.T) {
	svc := auditDB(t)
	sqlDB := db.GetDB()
	if err := sqlDB.Exec("CREATE TRIGGER hold_audit BEFORE INSERT ON audit_logs BEGIN SELECT RAISE(ABORT,'temporary storage refusal'); END").Error; err != nil {
		t.Fatal(err)
	}
	entries := make([]Entry, 64)
	for i := range entries {
		entries[i] = Entry{UserID: 23, Username: "reviewer", Path: fmt.Sprintf("/item/%02d", i), RequestID: "shared", Status: 200}
	}
	svc.RecordBatch(context.Background(), entries)
	if err := sqlDB.Exec("DROP TRIGGER hold_audit").Error; err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, r := range persisted(t, len(entries)) {
		if seen[r.Path] || r.RequestID != "shared" || r.ActorID != "23" || r.Status != 200 {
			t.Fatal("lost or conflated operations sharing one request ID")
		}
		seen[r.Path] = true
	}
	for _, e := range entries {
		if !seen[e.Path] {
			t.Fatal("missing operation", e.Path)
		}
	}
}
