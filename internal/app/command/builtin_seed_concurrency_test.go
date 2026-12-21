package command

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 多副本并发启动兜底（issue #110）：N 个 goroutine 同时 SeedBuiltins 打
// 同一个库——唯一键冲突必须被兜成「已存在」，任何一方不得报错。
func TestSeedBuiltinsConcurrentReplicas(t *testing.T) {
	// 用 WAL 文件库而不是 :memory: 共享缓存：后者并发写报 SQLITE_LOCKED(262)
	// 且不受 busy_timeout 节制，只能靠重试掩盖环境限制，无法验证真实多副本
	// 并发写语义。生产单机/SQLite 形态走的正是 WAL 文件库。
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite",
		DBName: filepath.Join(t.TempDir(), "command-seed.db")}); err != nil {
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
			createds[slot], errs[slot] = svc.SeedBuiltins(context.Background())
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
