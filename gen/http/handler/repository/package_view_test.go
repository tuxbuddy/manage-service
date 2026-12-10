package repository

import (
	"testing"
	"time"

	apprepo "github.com/tuxbuddy/manage-service/internal/app/repository"
)

// toPackagePB 返回的是 hz 生成的 RepositoryPackage，origin 是手工加的扩展字段；
// 漏映射或重跑 hz 冲掉都会让「来源」列变空，这里把它钉住。
func TestToPackagePBMapsOrigin(t *testing.T) {
	stamp := time.Date(2026, 12, 10, 16, 32, 42, 0, time.UTC)
	pb := toPackagePB(&apprepo.PackageView{ID: 1, Name: "bash", Version: "5.1", Origin: "sync", CreatedAt: stamp})
	if pb.Origin != "sync" {
		t.Fatalf("origin = %q, want sync", pb.Origin)
	}
	if pb.CreatedAt != stamp.Unix() {
		t.Fatalf("created_at = %d, want %d", pb.CreatedAt, stamp.Unix())
	}
	// 历史数据没有入库时间：输出 0，前端显示 '-'，而不是 1970-01-01。
	if zero := toPackagePB(&apprepo.PackageView{ID: 2}); zero.CreatedAt != 0 {
		t.Fatalf("zero created_at = %d, want 0", zero.CreatedAt)
	}
	if toPackagePB(nil) != nil {
		t.Fatal("nil view should map to nil")
	}
}
