package command

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 多副本并发启动兜底（issue #110）：N 个 goroutine 同时 SeedBuiltins 打
// 同一个库——唯一键冲突必须被兜成「已存在」，任何一方不得报错。
func TestSeedBuiltinsConcurrentReplicas(t *testing.T) {
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	const replicas = 4
	errs := make([]error, replicas)
	createds := make([]int, replicas)
	var wg sync.WaitGroup
	for i := 0; i < replicas; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			svc := NewService()
			// sqlite 内存库不支持并发写（表锁）：锁冲突属测试环境限制，
			// 重试即可；唯一键冲突（真多副本形态）由 isDuplicateKeyErr
			// 兜底路径消化，两处都不允许以错误告终。
			for attempt := 0; attempt < 20; attempt++ {
				createds[slot], errs[slot] = svc.SeedBuiltins(context.Background())
				if errs[slot] == nil || !strings.Contains(errs[slot].Error(), "locked") {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}(i)
	}
	wg.Wait()
	for i := 0; i < replicas; i++ {
		if errs[i] != nil {
			t.Fatalf("replica %d seed error: %v", i, errs[i])
		}
	}
	// 终态：内置命令恰好一套（重复插入被兜掉），总数与单副本种子一致。
	var builtin int64
	if err := db.GetDB().WithContext(context.Background()).
		Model(&model.Command{}).
		Where("project_id = 0 AND builtin = ?", true).
		Count(&builtin).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if int(builtin) != len(builtinCommands) {
		t.Fatalf("builtin rows = %d, want %d（并发不得产生重复）", builtin, len(builtinCommands))
	}
	_ = createds
}
