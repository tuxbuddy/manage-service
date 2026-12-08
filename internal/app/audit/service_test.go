package audit

import (
	"context"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestDeleteBeforeBatchedPurgesOnlyExpired 验证分批清理只删过期行且全部清完。
func TestDeleteBeforeBatchedPurgesOnlyExpired(t *testing.T) {
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := dao.NewAuditRepository()
	ctx := context.Background()

	old := time.Now().UTC().AddDate(0, 0, -30)
	fresh := time.Now().UTC()
	// 旧数据超过单批(5000)在语义上应全清;这里构造少量行,验证时间边界。
	for i := 0; i < 3; i++ {
		if err := repo.Create(ctx, &model.AuditLog{
			Username: "alice", Action: model.AuditActionWrite, Path: "/api/v1/x",
			CreatedAt: old,
		}); err != nil {
			t.Fatalf("create old: %v", err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := repo.Create(ctx, &model.AuditLog{
			Username: "alice", Action: model.AuditActionWrite, Path: "/api/v1/x",
			CreatedAt: fresh,
		}); err != nil {
			t.Fatalf("create fresh: %v", err)
		}
	}

	purged, err := repo.DeleteBefore(ctx, time.Now().UTC().AddDate(0, 0, -1))
	if err != nil {
		t.Fatalf("delete before: %v", err)
	}
	if purged != 3 {
		t.Fatalf("purged = %d, want 3", purged)
	}
	var kept int64
	if err := db.GetDB().Model(&model.AuditLog{}).Count(&kept).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if kept != 2 {
		t.Fatalf("kept = %d, want 2 (未过期行不能被清)", kept)
	}

	// 幂等：再清一次为 0。
	purged, err = repo.DeleteBefore(ctx, time.Now().UTC().AddDate(0, 0, -1))
	if err != nil || purged != 0 {
		t.Fatalf("second purge = %d, %v; want 0, nil", purged, err)
	}
}
