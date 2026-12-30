package db

import (
	"context"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

// Hold a writer while a second request tries to persist an independent receipt.
// Shared-cache memory DBs can return SQLITE_LOCKED (262) without waiting for busy_timeout.
func TestSQLiteMemoryWaitsForWriter(t *testing.T) {
	old := DB
	if err := Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Close(); DB = old })
	pool, err := DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err = pool.ExecContext(ctx, "CREATE TABLE receipts (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, "INSERT INTO receipts VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	before := pool.Stats().WaitCount
	result := make(chan error, 1)
	go func() {
		next, err := pool.BeginTx(ctx, nil)
		if err == nil {
			defer func() { _ = next.Rollback() }()
			if _, err = next.ExecContext(ctx, "INSERT INTO receipts VALUES (2)"); err == nil {
				err = next.Commit()
			}
		}
		result <- err
	}()
	for pool.Stats().WaitCount == before {
		select {
		case err := <-result:
			t.Fatalf("second writer returned before commit: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = <-result; err != nil {
		t.Fatalf("waiting writer: %v", err)
	}
	var total int
	if err = pool.QueryRowContext(ctx, "SELECT COUNT(*) FROM receipts").Scan(&total); err != nil || total != 2 {
		t.Fatalf("receipts=%d, error=%v", total, err)
	}
}
