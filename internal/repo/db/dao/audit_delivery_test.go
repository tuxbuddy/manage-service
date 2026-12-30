package dao

import (
	"bytes"
	"errors"
	"log"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestAuditSQLDoesNotLogContentsDuringRetries(t *testing.T) {
	sql, err := openTestSQLite(t, "file:audit-safe?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	if err := sql.AutoMigrate(&model.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	repo := AuditRepository{db: sql.Session(&gorm.Session{Logger: logger.New(log.New(&buf, "", 0), logger.Config{LogLevel: logger.Info})})}
	if err := repo.db.Exec("SELECT 'test-log-active'").Error; err != nil || !strings.Contains(buf.String(), "test-log-active") {
		t.Fatal("logger not observing SQL")
	}
	buf.Reset()
	k := "private-key-canary"
	rows := []model.AuditLog{{WriteKey: &k, RequestID: "request-canary", Detail: "detail-canary", Path: "/canary", Action: "write"}}
	if err := sql.Exec("CREATE TRIGGER fail_safe BEFORE INSERT ON audit_logs BEGIN SELECT RAISE(ABORT,'private-error-canary'); END").Error; err != nil {
		t.Fatal(err)
	}
	if err := repo.InsertOnce(t.Context(), rows); !AuditRowError(err) {
		t.Fatal("missing refusal")
	}
	if err := sql.Exec("DROP TRIGGER fail_safe").Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := repo.InsertOnce(t.Context(), rows); err != nil {
			t.Fatal(err)
		}
	}
	var n int64
	if err := sql.Model(&model.AuditLog{}).Count(&n).Error; err != nil || n != 1 {
		t.Fatalf("persisted %d", n)
	}
	if strings.Contains(buf.String(), "canary") {
		t.Fatal("audit query or database message leaked to SQL logs")
	}
	if err := repo.db.Exec("SELECT 'normal-tracing'").Error; err != nil || !strings.Contains(buf.String(), "normal-tracing") {
		t.Fatal("other logger settings affected")
	}
}

func TestAuditShortInsertAndDriverClassification(t *testing.T) {
	db, err := openTestSQLite(t, "file:audit-missing?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	repo := AuditRepository{db: db}
	k := "held"
	rows := []model.AuditLog{{WriteKey: &k, Action: "write"}}
	if err := db.Exec("CREATE TRIGGER ignore_log BEFORE INSERT ON audit_logs BEGIN SELECT RAISE(IGNORE); END").Error; err != nil {
		t.Fatal(err)
	}
	if err := repo.InsertOnce(t.Context(), rows); err == nil {
		t.Fatal("silent ignore was considered confirmed")
	}
	if err := repo.InsertOnce(t.Context(), make([]model.AuditLog, 1)); err == nil {
		t.Fatal("missing key")
	}
	if err := repo.InsertOnce(t.Context(), make([]model.AuditLog, AuditBatchSize+1)); err == nil {
		t.Fatal("oversize batch")
	}
	if err := repo.InsertOnce(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if !AuditRowError(&mysql.MySQLError{Number: 1406}) || AuditRowError(&mysql.MySQLError{Number: 1213}) || AuditRowError(errors.New("bad connection")) {
		t.Fatal("driver amplification guard")
	}
}
