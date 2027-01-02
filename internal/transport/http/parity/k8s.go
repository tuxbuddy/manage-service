// k8s.go 节点侧 K8s 元数据上报入口（manage-service#40）：
//
//   - agent 面 POST（X-Agent-Token 鉴权）：只读采集快照的替换语义落库；
//   - 入参 DTO 只有资源元数据与状态——不接受任何凭据字段（判据 2：
//     控制面不落管理员 kubeconfig 的类型级保证）；
//   - 读出面在 GET /api/v1/resources（k8s Provider，source=k8s，只读）。
package parity

import (
	"context"
	"errors"

	"github.com/cloudwego/hertz/pkg/app"

	"gorm.io/gorm"

	k8ssvc "github.com/tuxbuddy/manage-service/internal/app/k8s"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// ReportAgentK8sResources 接收一次 K8s 元数据快照（替换语义：该 agent 的
// k8s.node / container.instance 资源行整体刷新；空快照 = 清空）。
func ReportAgentK8sResources(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var report k8ssvc.Report
	if err := bindJSON(c, &report); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	count, err := S().K8s.Ingest(ctx, agentID, report)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			resp.Fail(ctx, c, apperrors.NotFound("agent not found"))
			return
		}
		resp.Fail(ctx, c, apperrors.Wrap(apperrors.CodeDBError,
			"ingest k8s resources failed", err))
		return
	}
	resp.Success(c, map[string]any{"ok": true, "resources": count})
}

// Only a project-scoped k8s:read principal may request this narrow snapshot.
func arkK8sInventory(ctx context.Context, c *app.RequestContext) {
	c.Header("Cache-Control", "private, no-store")
	id, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	inventory, err := S().K8s.ArkInventory(ctx, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, inventory)
}
