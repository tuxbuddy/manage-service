package dao

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestRetryLatestDeadlock(t *testing.T) {
	deadlock := fmt.Errorf("update cache: %w", &mysql.MySQLError{Number: 1213})
	timeout := &mysql.MySQLError{Number: 1205}
	for _, tc := range []struct {
		name     string
		fail     error
		failures int
		attempts int
		want     error
	}{
		{"immediate success", nil, 0, 1, nil},
		{"deadlock then success", deadlock, 1, 2, nil},
		{"bounded retries", deadlock, 10, 3, deadlock},
		{"lock timeout", timeout, 10, 1, timeout},
		{"ordinary error", context.DeadlineExceeded, 10, 1, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := retryLatestDeadlock(context.Background(), func() error {
				calls++
				if calls <= tc.failures {
					return tc.fail
				}
				return nil
			})
			if calls != tc.attempts || !errors.Is(err, tc.want) {
				t.Fatalf("attempts = %d, err = %v", calls, err)
			}
		})
	}
	t.Run("canceled during retry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		err := retryLatestDeadlock(ctx, func() error {
			calls++
			cancel()
			return deadlock
		})
		if !errors.Is(err, context.Canceled) || calls != 1 {
			t.Fatalf("attempts = %d, err = %v", calls, err)
		}
	})
}

func TestLatestConcurrentWritersKeepMostRecentValue(t *testing.T) {
	db, repo := newMetricTestDB(t)
	if err := db.AutoMigrate(&model.MetricLatest{}); err != nil {
		t.Fatal(err)
	}
	// SQLite 内存库只有一个写连接。多个调用者并发排队，以不确定顺序到达。
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	ctx := context.Background()
	const writers = 24
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			<-start
			stamp := int64(i + 1)
			row := &model.MetricLatest{
				AgentID: 1, Metric: "load1", TS: stamp,
				Value: float64(i), UpdatedAt: time.Unix(100+stamp, 0).UTC(),
			}
			if err := repo.LatestUpsert(ctx, []*model.MetricLatest{row}); err != nil {
				t.Errorf("writer %d: %v", i, err)
			}
		})
	}
	close(start)
	wg.Wait()
	var got []model.MetricLatest
	if err := db.Find(&got).Error; err != nil || len(got) != 1 {
		t.Fatalf("rows %d, err = %v", len(got), err)
	}
	if got[0].TS != writers || got[0].Value != writers-1 || got[0].UpdatedAt.Unix() != 100+writers {
		t.Fatalf("inconsistent latest sample: %+v", got[0])
	}
}
