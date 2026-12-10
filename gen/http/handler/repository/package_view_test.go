package repository

import (
	"testing"

	apprepo "github.com/tuxbuddy/manage-service/internal/app/repository"
)

// toPackagePB 返回的是 hz 生成的 RepositoryPackage，origin 是手工加的扩展字段；
// 漏映射或重跑 hz 冲掉都会让「来源」列变空，这里把它钉住。
func TestToPackagePBMapsOrigin(t *testing.T) {
	pb := toPackagePB(&apprepo.PackageView{ID: 1, Name: "bash", Version: "5.1", Origin: "sync"})
	if pb.Origin != "sync" {
		t.Fatalf("origin = %q, want sync", pb.Origin)
	}
	if toPackagePB(nil) != nil {
		t.Fatal("nil view should map to nil")
	}
}
