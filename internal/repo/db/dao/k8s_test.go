package dao

import (
	"context"
	"fmt"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestReplaceByAgentTakesOverStaleResourceID 覆盖旧注册删除后遗留的
// k8s_resources 孤儿行：新 agent 上报相同 resource_id 时应清理并接管，
// 而不是撞唯一键偶发写入失败。
func TestReplaceByAgentTakesOverStaleResourceID(t *testing.T) {
	gormDB, err := openTestSQLite(t, fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name()))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := gormDB.AutoMigrate(&model.Agent{}, &model.K8sResource{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	stale := &model.K8sResource{AgentID: 2, Kind: "k8s.node", ResourceID: "k8snode-dup", Name: "old-node"}
	if err := gormDB.Create(stale).Error; err != nil {
		t.Fatalf("seed stale: %v", err)
	}
	repo := &K8sResourceRepository{db: gormDB}
	rows := []*model.K8sResource{{AgentID: 33, Kind: "k8s.node", ResourceID: "k8snode-dup", Name: "rpi3-031"}}
	if err := repo.ReplaceByAgent(context.Background(), 33, rows); err != nil {
		t.Fatalf("replace: %v", err)
	}
	var got []model.K8sResource
	if err := gormDB.Where("resource_id = ?", "k8snode-dup").Find(&got).Error; err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 1 || got[0].AgentID != 33 || got[0].Name != "rpi3-031" {
		t.Fatalf("stale row not taken over: %+v", got)
	}
}
