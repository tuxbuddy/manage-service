package db

import (
	"strings"
	"testing"
)

// TestSQLiteDSN：生产 DSN 必须同时带 WAL / busy_timeout / immediate 事务三项。
// 缺 immediate 时，WAL 下"先读后写"的事务升级写锁会返回 SQLITE_BUSY_SNAPSHOT
// （busy_timeout 对它无效），并发写瞬时失败。
func TestSQLiteDSN(t *testing.T) {
	dsn := sqliteDSN("/data/app.db")
	for _, want := range []string{
		"_pragma=journal_mode(WAL)",
		"_pragma=busy_timeout(5000)",
		"_pragma=synchronous(NORMAL)",
		"_txlock=immediate",
	} {
		if !strings.Contains(dsn, want) {
			t.Fatalf("dsn %q missing %q", dsn, want)
		}
	}
	mem := sqliteDSN("/tmp/:memory:")
	if !strings.Contains(mem, "_txlock=immediate") {
		t.Fatalf("memory dsn %q missing _txlock=immediate", mem)
	}
	// busy_timeout 必须排在 journal_mode 之前（多副本并发打开新库时先设等待）。
	if strings.Index(dsn, "_pragma=busy_timeout(5000)") > strings.Index(dsn, "_pragma=journal_mode(WAL)") {
		t.Fatalf("dsn %q: busy_timeout must precede journal_mode", dsn)
	}
	// 调用方显式配置的 DSN 原样透传。
	explicit := "file:/x.db?_pragma=busy_timeout(1)"
	if got := sqliteDSN(explicit); got != explicit {
		t.Fatalf("explicit dsn must pass through, got %q", got)
	}
}
