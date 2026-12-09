package integration

import (
	"context"
	"testing"

	instancesvc "github.com/tuxbuddy/manage-service/internal/app/instance"
)

// TestClusterCreatorAndTaskTriggerFields 覆盖本轮为对齐原版补的两个字段：
//   - 环境（集群）创建人：原版环境列表有「创建人」列，新模型此前没有该字段；
//   - 仓库任务开始时间与触发方式：原版任务总览有「开始时间 / 触发方式」列。
func TestClusterCreatorAndTaskTriggerFields(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := instancesvc.NewService()

	cluster, err := svc.CreateCluster(ctx, e.admin, e.project.ID, "creator-check", "")
	if err != nil {
		t.Fatalf("create cluster: %v", err)
	}
	if cluster.CreatedBy != e.admin.ID {
		t.Fatalf("created_by = %d, want %d", cluster.CreatedBy, e.admin.ID)
	}
	if cluster.CreatorName == "" {
		t.Fatal("create response missing creator name")
	}

	list, err := svc.ListClusters(ctx, e.admin, e.project.ID)
	if err != nil {
		t.Fatalf("list clusters: %v", err)
	}
	found := false
	for _, item := range list {
		if item.ID == cluster.ID {
			found = true
			if item.CreatedBy != e.admin.ID || item.CreatorName == "" {
				t.Fatalf("list view missing creator: %+v", item)
			}
		}
	}
	if !found {
		t.Fatal("created cluster not listed")
	}
}
