package db

import (
	gormLogger "gorm.io/gorm/logger"
	"strings"
	"testing"
)

func TestTruncateSQLForLog(t *testing.T) {
	if got := truncateSQLForLog("SELECT 1", 1024); got != "SELECT 1" {
		t.Fatalf("short sql changed: %q", got)
	}
	long := strings.Repeat("x", 2000)
	got := truncateSQLForLog(long, 1024)
	if len(got) <= 1024 || !strings.Contains(got, "truncated, total 2000 bytes") {
		t.Fatalf("long sql not truncated with metadata: len=%d %q", len(got), got[len(got)-60:])
	}
}

func TestTruncatingGormLoggerLogMode(t *testing.T) {
	base := newTruncatingGormLogger(gormLogger.Config{LogLevel: gormLogger.Warn}, 32)
	mode := base.LogMode(gormLogger.Info)
	if _, ok := mode.(*truncatingGormLogger); !ok {
		t.Fatalf("LogMode lost logger type: %T", mode)
	}
}
