package integration

import (
	"context"
	"encoding/json"
	"testing"

	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
)

// TestOpsTaskRejectsNonObjectPayload 覆盖 payload 形状校验。
//
// 修复前 Create 只校验 json.Valid：payload 传 "string" / 123 / [] 语法都合法，
// 于是会创建一个 payload 为标量/数组的任务；agent 侧按对象取字段必然解析失败，
// 等于把一个注定失败的任务推到节点上。
func TestOpsTaskRejectsNonObjectPayload(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := opssvc.NewService()

	for _, payload := range []string{`"just-a-string"`, "123", "true", "[]", "null"} {
		if _, err := svc.Create(ctx, e.admin, e.project.ID, "restart",
			[]uint64{e.agent.ID}, json.RawMessage(payload)); err == nil {
			t.Fatalf("payload %s was accepted, want rejection", payload)
		}
	}

	// 对象（含嵌套与空白）仍然接受。
	for _, payload := range []string{`{"reason":"manual"}`, "  {\"files\":[]}  ", "{}"} {
		if _, err := svc.Create(ctx, e.admin, e.project.ID, "restart",
			[]uint64{e.agent.ID}, json.RawMessage(payload)); err != nil {
			t.Fatalf("payload %s rejected: %v", payload, err)
		}
	}
}
