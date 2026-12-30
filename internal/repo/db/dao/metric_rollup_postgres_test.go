package dao

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/oekit/gormx"
	"github.com/oekit/gormx/postgresdrv"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Use only a dedicated local test database and an isolated, freshly created
// schema. Both writers must see the same rows, so temporary tables won't do.
func rollupPostgres(t *testing.T) (*gorm.DB, string) {
	t.Helper()
	port := os.Getenv("METRIC_TEST_POSTGRES_PORT")
	if port == "" {
		t.Skip("set METRIC_TEST_POSTGRES_PORT for the dedicated local tuxbuddy_metric_test database")
	}
	if value, err := strconv.Atoi(port); err != nil || value < 1 || value > 65535 {
		t.Fatal("invalid port")
	}
	endpoint := url.URL{Scheme: "postgres", User: url.UserPassword(os.Getenv("METRIC_TEST_POSTGRES_USER"), os.Getenv("METRIC_TEST_POSTGRES_PASSWORD")),
		Host: net.JoinHostPort("127.0.0.1", port), Path: "/tuxbuddy_metric_test", RawQuery: "sslmode=disable&connect_timeout=10"}
	db, err := postgresdrv.Open(endpoint.String(), gormx.WithLogger(logger.Discard), gormx.WithConnectionPool(6, 3, time.Minute))
	if err != nil {
		t.Fatal("cannot open local rollup database")
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	var name string
	if err = db.Raw("SELECT current_database()").Scan(&name).Error; err != nil || name != "tuxbuddy_metric_test" {
		t.Fatal("dedicated test database required")
	}
	schema := fmt.Sprintf("rollup_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	if err = db.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Exec("DROP SCHEMA " + schema + " CASCADE").Error; err != nil {
			t.Errorf("drop temporary schema: %v", err)
		}
	})
	err = db.Exec("CREATE TABLE " + schema + `.metric_rollups (
        id BIGSERIAL PRIMARY KEY, agent_id BIGINT NOT NULL, metric VARCHAR(64) NOT NULL,
        step_sec INT NOT NULL, bucket BIGINT NOT NULL, avg DOUBLE PRECISION, min DOUBLE PRECISION,
        max DOUBLE PRECISION, sum DOUBLE PRECISION, cnt BIGINT, updated_at TIMESTAMPTZ,
        UNIQUE(agent_id,metric,step_sec,bucket))`).Error
	if err != nil {
		t.Fatal(err)
	}
	return db, schema
}

type rollupWriterKey struct{}
type rollupWriter struct {
	pid   chan int
	first chan struct{}
	once  sync.Once
}

// Two writers touch the same 180 keys in opposite input order. Pause the
// first writer at the real 90-row GORM boundary. Release both only after
// observing a database wait or two distinct half-batches. No sleep decides
// which interleaving occurred.
func TestRollupPostgresReverseWriters(t *testing.T) {
	db, schema := rollupPostgres(t)
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
	defer cancel()
	release := make(chan struct{})
	finish := make(chan error, 2)
	workers := [2]*rollupWriter{}
	for i := range workers {
		workers[i] = &rollupWriter{pid: make(chan int, 1), first: make(chan struct{})}
	}
	err := db.Callback().Create().After("gorm:create").Before("gorm:after_create").Register("test:observe_first_rollup", func(tx *gorm.DB) {
		w, ok := tx.Statement.Context.Value(rollupWriterKey{}).(*rollupWriter)
		if !ok || tx.Error != nil {
			return
		}
		w.once.Do(func() {
			close(w.first)
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	start := func(i int) {
		w := workers[i]
		c := context.WithValue(ctx, rollupWriterKey{}, w)
		rows := rollupInputs(i + 1)
		if i == 1 {
			slices.Reverse(rows)
		}
		go func() {
			finish <- db.WithContext(c).Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec("SET LOCAL search_path TO " + schema).Error; err != nil {
					return err
				}
				var pid int
				if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
					return err
				}
				w.pid <- pid
				return (&MetricRepository{db: tx}).UpsertRollups(c, rows)
			})
		}()
	}
	readPID := func(i int) int {
		t.Helper()
		select {
		case pid := <-workers[i].pid:
			return pid
		case err := <-finish:
			t.Fatalf("writer quit before first statement: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return 0
	}
	start(0)
	first := readPID(0)
	select {
	case <-workers[0].first:
	case err := <-finish:
		t.Fatalf("first batch: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	start(1)
	second := readPID(1)
	waiting := false
observe:
	for {
		select {
		case <-workers[1].first:
			break observe
		case err := <-finish:
			t.Fatalf("writer quit while observing: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(25 * time.Millisecond):
			err := db.WithContext(ctx).Raw("SELECT ? = ANY(pg_blocking_pids(?))", first, second).Scan(&waiting).Error
			if err != nil {
				t.Fatal(err)
			}
			if waiting {
				break observe
			}
		}
	}
	close(release)
	t.Logf("first batch serialized=%v", waiting)
	for range workers {
		select {
		case err := <-finish:
			if err != nil {
				t.Errorf("concurrent upsert: %v", err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if !waiting {
		t.Error("opposite inputs acquired different first batches")
	}
	var result []model.MetricRollup
	if err = db.WithContext(ctx).Raw("SELECT * FROM " + schema + ".metric_rollups").Scan(&result).Error; err != nil {
		t.Fatal(err)
	}
	verifyRollupRows(t, result, 2)
}
