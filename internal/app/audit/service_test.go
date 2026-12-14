package audit

import (
	"context"
	stderrors "errors"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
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

// TestListValidatesTimeWindow issue #67：from > to 必须 400（而不是静默返回
// 空集被误读成「那段时间没有审计」）；单端缺省 = 不限、超大跨度按默认窗口
// 语义放行（保留窗口外的数据已由清理任务删除，结果自然为空）。
func TestListValidatesTimeWindow(t *testing.T) {
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ctx := context.Background()
	// 超管直接落库（audit 包不引 auth，避免 import cycle）。
	admin := &model.User{
		Username: "root", PasswordHash: "x",
		IsSuperAdmin: true, Status: model.UserStatusActive,
	}
	if err := db.GetDB().Create(admin).Error; err != nil {
		t.Fatalf("create admin: %v", err)
	}
	svc := NewService()

	now := time.Now().UTC()
	from, to := now, now.Add(-time.Hour) // 倒置窗口
	_, _, err := svc.List(ctx, admin, Filter{From: &from, To: &to, Page: 1, PageSize: 20})
	var biz *apperrors.AppError
	if !stderrors.As(err, &biz) || biz == nil {
		t.Fatalf("inverted window err = %v, want BizError", err)
	}
	if biz.BizCode != apperrors.CodeBadRequest || biz.HTTPCode != 400 {
		t.Fatalf("inverted window code = %d http %d, want 1001/400", biz.BizCode, biz.HTTPCode)
	}
	if biz.Message != "to must be >= from" {
		t.Fatalf("message = %q, want to must be >= from", biz.Message)
	}

	// 合法窗口 / 单端缺省 / 超大跨度：放行（空集不报错——默认窗口语义）。
	earlier := now.Add(-24 * time.Hour)
	epoch := time.Unix(0, 0).UTC()
	for name, filter := range map[string]Filter{
		"合法窗口":   {From: &earlier, To: &now, Page: 1, PageSize: 20},
		"只 from": {From: &earlier, Page: 1, PageSize: 20},
		"只 to":   {To: &now, Page: 1, PageSize: 20},
		"超大跨度":   {From: &epoch, To: &now, Page: 1, PageSize: 20},
	} {
		if _, _, err := svc.List(ctx, admin, filter); err != nil {
			t.Fatalf("%s: err = %v, want 放行", name, err)
		}
	}
}
