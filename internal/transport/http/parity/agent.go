// agent.go 受管节点运行时状态查询面（manage-agent#42/#43 配套）。
//
// 控制台在节点详情之外还要能直接回答两类问题（验收口径）：
//   - 「丢弃/驱逐/降级…随心跳上报，控制面可查询」→ persistence_stats 块；
//   - 「离线窗口的起止与本地任务数、补发条数在控制面可见」→ edge 块。
//
// 详情接口（GET /api/v1/agents/:agent_id）已附带两块；本文件额外提供
// 专用端点 GET /api/v1/agents/:agent_id/runtime-status：心跳新鲜度
// （last_heartbeat_at / heartbeat_age_sec / online）+ 两块一起返回，
// 便于轮询「最新心跳快照」而不用拉全量资产视图。
// 项目可见性与详情完全一致（共用 Service.visibleAgent → GetFor 同款规则）。
package parity

import (
	"context"
	"strconv"
	"strings"

	agentapp "github.com/tuxbuddy/manage-service/internal/app/agent"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/transport/http/middleware"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterAgentRuntime 注册节点运行时状态查询路由（仅主监听器——控制台
// 查询端点带用户 JWT，与 selfupdate 的控制台查询端点同理不上 agent 监听器）。
func RegisterAgentRuntime(h *server.Hertz) {
	h.GET("/api/v1/agents/:agent_id/runtime-status", agentRuntimeStatus)
	h.GET(middleware.AgentObservationPath, observeAgents)
	h.GET("/api/v1/projects/:project_id/k8s-inventory", arkK8sInventory)
}

// RegisterAgentToken 注册接入令牌生命周期路由（issue #34，仅主监听器）：
// 超管吊销节点接入令牌——清空令牌后下一次心跳等接入请求 401，节点须带
// 一次性注册令牌重新注册轮换新令牌（register 按 uuid 幂等）。
func RegisterAgentToken(h *server.Hertz) {
	h.POST("/api/v1/agents/:agent_id/revoke-token", revokeAgentToken)
}

// revokeAgentToken 处理 POST /api/v1/agents/:agent_id/revoke-token。
func revokeAgentToken(ctx context.Context, c *app.RequestContext) {
	operator, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := S().Agent.RevokeAgentToken(ctx, operator, agentID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

// agentRuntimeStatus 返回节点心跳新鲜度与最近一次心跳上报的两个观测块。
func agentRuntimeStatus(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	status, err := S().Agent.RuntimeStatusFor(ctx, user, agentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, status)
}

// observeAgents 按项目和节点 ID 批量读取主机状态，仅限服务账号。
// project_id 为正整数，agent_ids 为逗号分隔的 1..100 个不重复正整数。
// 缺失或项目外的节点不返回。observed_at 和 last_seen_at 为 Unix 秒。
func observeAgents(ctx context.Context, c *app.RequestContext) {
	c.Header("Cache-Control", "private, no-store")
	var q struct {
		ProjectID int64  `query:"project_id,required"`
		AgentIDs  string `query:"agent_ids,required"`
	}
	args := c.QueryArgs()
	if args.Len() != 2 || len(args.PeekAll("agent_ids")) != 1 || len(args.PeekAll("project_id")) != 1 ||
		c.BindQuery(&q) != nil || len(q.AgentIDs) > agentapp.MaxObservationAgents*20 {
		resp.Fail(ctx, c, apperrors.BadRequest("project_id and comma-separated agent_ids are required"))
		return
	}
	ids := make([]int64, 0, 8)
	for raw := range strings.SplitSeq(q.AgentIDs, ",") {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 || len(ids) >= agentapp.MaxObservationAgents {
			resp.Fail(ctx, c, apperrors.BadRequest("invalid agent_ids"))
			return
		}
		ids = append(ids, id)
	}
	snap, err := S().Agent.ObserveAgents(ctx, q.ProjectID, ids)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, snap)
}
