package repository

import (
	"testing"
	"time"

	apprepo "github.com/tuxbuddy/manage-service/internal/app/repository"
)

// toTaskPB 返回的是 hz 生成的 RepositoryTask，字段清单以 gen/http/model 为准。
// 任务总览的「开始时间 / 触发方式 / 执行节点 / 失败摘要」都靠这里的显式映射下发：
// 一旦有人漏映射，或重新跑 hz 生成把手工补的扩展字段冲掉，接口就会静默少字段、
// 页面整列变空（真实出现过一次）。所以这里用测试把这层映射钉住。
func TestToTaskPBMapsConsoleFields(t *testing.T) {
	started := time.Unix(1796874047, 0).UTC()
	finished := time.Unix(1796874050, 0).UTC()

	pb := toTaskPB(&apprepo.TaskView{
		ID: 7, Type: "repository_sync", Status: "success",
		CreatedAt: started, FinishedAt: finished, StartedAt: &started,
		Trigger: "manual", StorageNodeID: 3, StorageNodeName: "node-a",
		FailureSummary: "boom",
	})
	if pb.StartedAt != started.Unix() {
		t.Fatalf("started_at = %d, want %d", pb.StartedAt, started.Unix())
	}
	if pb.Trigger != "manual" {
		t.Fatalf("trigger = %q, want manual", pb.Trigger)
	}
	if pb.StorageNodeName != "node-a" || pb.FailureSummary != "boom" {
		t.Fatalf("console fields dropped: %+v", pb)
	}

	// pending 任务尚未开始：视图里是 nil，接口按 0 输出，前端显示 '-'，不做假值填充。
	pb = toTaskPB(&apprepo.TaskView{ID: 8, Type: "repository_sync", Status: "pending"})
	if pb.StartedAt != 0 {
		t.Fatalf("pending started_at = %d, want 0", pb.StartedAt)
	}
	if pb.Trigger != "" {
		t.Fatalf("pending trigger = %q, want empty", pb.Trigger)
	}
	if toTaskPB(nil) != nil {
		t.Fatal("nil view should map to nil")
	}
}
