// Package rpc manage-service 的对内 RPC 服务实现（契约 idl/manage_rpc.thrift）。
//
// 服务间调用纪律：服务间一律 Kitex（本包），对外一律 Hertz（internal/transport/http）。
// 消费方：fuxi 平台（CI/CD 与发布治理）。
//
// 鉴权模型（issue #19 判据 4）：服务身份由 rpcserver 的服务中间件校验并
// 装载（x-api-key metadata → #17 服务账号库，不复用人类 JWT）；本包从 ctx
// 取合成主体（svc:<name>）作为审计 operator，与 HTTP 面 UserFrom 同口径。
// ctx 无主体（直接构造 handler 的单测 / 中间件豁免路径）时回落请求的
// operator 字段，为空则记 rpc-service——保证审计非空可追。
//
// 领域逻辑不重写：一律调用 internal/app/services 里的既有领域服务（与 HTTP 面同实例），
// 保证 RPC 面与 HTTP 面行为一致。
package rpc

import (
	"context"
	"strings"

	"github.com/tuxbuddy/manage-service/internal/app/agent"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	repoapp "github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/app/services"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"github.com/tuxbuddy/manage-service/kitex_gen/manageapi"
)

// Handler 实现 kitex 生成的 manageapi.ManageService 接口。
type Handler struct {
	svc *services.Services
}

// NewHandler 构造 RPC handler。svc 为空时返回错误（构造期 fail-fast，
// 与 oekit 同款口径：配置错误启动即暴露，不拖到首个请求）。
func NewHandler(svc *services.Services) (*Handler, error) {
	if svc == nil {
		return nil, apperrors.InternalError("rpc: services not initialized")
	}
	return &Handler{svc: svc}, nil
}

// serviceOperator 解析本次调用的审计主体：
//   - ctx 里有服务身份（rpcserver 中间件装载的 svc:<name> 合成主体）→ 用它——
//     审计与 HTTP 面同口径（operator = 已认证身份，不是调用方自报的名字）；
//   - 否则回落 fallback（请求 operator 字段）；再为空用 "rpc-service"，
//     保证审计里非空可追。
//
// 回落路径给超管数据范围（否则平台服务账号看不到任何节点 —— 领域服务的
// scopeFor 按 operator 的项目成员关系过滤）。仅观察凭据不具备超管身份，
// ObserveAgents 直接校验服务账号和项目，不经过此回落。
func serviceOperator(ctx context.Context, fallback string) *model.User {
	if u, ok := authsvc.UserFrom(ctx); ok && u != nil {
		return u
	}
	name := strings.TrimSpace(fallback)
	if name == "" {
		name = "rpc-service"
	}
	return &model.User{
		ID:           0,
		Username:     name,
		DisplayName:  name,
		IsSuperAdmin: true,
		Status:       1,
	}
}

// Ping 探活。
func (h *Handler) Ping(ctx context.Context) (*manageapi.PingResult_, error) {
	return &manageapi.PingResult_{
		Message:     "pong",
		Version:     Version(),
		ServiceName: ServiceName(),
	}, nil
}

// GetAgent 查询单个节点。
func (h *Handler) GetAgent(ctx context.Context, req *manageapi.GetAgentReq) (*manageapi.GetAgentResp, error) {
	if req == nil || req.AgentId <= 0 {
		return nil, apperrors.BadRequest("agent_id is required")
	}
	view, err := h.svc.Agent.GetFor(ctx, serviceOperator(ctx, ""), uint64(req.AgentId))
	if err != nil {
		return nil, err
	}
	return &manageapi.GetAgentResp{Agent: agentViewToRPC(view)}, nil
}

// ListAgents 查询节点列表。
func (h *Handler) ListAgents(ctx context.Context, req *manageapi.ListAgentsReq) (*manageapi.ListAgentsResp, error) {
	if req == nil {
		return nil, apperrors.BadRequest("request is required")
	}
	if req.ProjectId < 0 {
		return nil, apperrors.BadRequest("project_id must not be negative")
	}
	if req.ClusterId < 0 {
		return nil, apperrors.BadRequest("cluster_id must not be negative")
	}
	filter := agent.ListFilter{Status: req.Status, Keyword: req.Keyword, ClusterID: uint64(req.ClusterId)}
	if req.OnlineOnly {
		filter.OnlineState = model.AgentOnline
	}
	views, total, _, _, err := h.svc.Agent.ListFilteredFor(ctx, serviceOperator(ctx, ""),
		uint64(req.ProjectId), int(req.Page), int(req.PageSize), filter)
	if err != nil {
		return nil, err
	}
	items := make([]*manageapi.AgentView, 0, len(views))
	for _, v := range views {
		items = append(items, agentViewToRPC(v))
	}
	return &manageapi.ListAgentsResp{ClusterId: req.ClusterId, Page: &manageapi.AgentPage{
		Total: total,
		Items: items,
	}}, nil
}

// RunCommand 下发命令。
//
// 审计 operator：有服务身份（中间件装载的 svc:<name>）时以它为准——与
// HTTP 面同口径（operator = 已认证身份）；无身份的直接调用路径回落请求的
// operator 字段，此时必填（审计要能追到发起方）。
func (h *Handler) RunCommand(ctx context.Context, req *manageapi.RunCommandReq) (*manageapi.RunCommandResp, error) {
	if req == nil {
		return nil, apperrors.BadRequest("request is required")
	}
	_, hasPrincipal := authsvc.UserFrom(ctx)
	if !hasPrincipal && strings.TrimSpace(req.Operator) == "" {
		return nil, apperrors.BadRequest("operator is required")
	}
	if req.ProjectId <= 0 {
		return nil, apperrors.BadRequest("project_id is required")
	}
	if req.CommandId <= 0 {
		return nil, apperrors.BadRequest("command_id is required")
	}
	operator := serviceOperator(ctx, req.Operator)
	actions, err := h.svc.Command.Run(ctx, operator, uint64(req.ProjectId), uint64(req.CommandId),
		toUint64Slice(req.AgentIds), req.Values)
	if err != nil {
		return nil, err
	}
	items := make([]*manageapi.CommandActionView, 0, len(actions))
	for _, a := range actions {
		items = append(items, actionViewToRPC(a))
	}
	return &manageapi.RunCommandResp{Actions: items}, nil
}

// GetCommandAction 查询单条命令执行记录。
func (h *Handler) GetCommandAction(ctx context.Context, req *manageapi.GetCommandActionReq) (*manageapi.GetCommandActionResp, error) {
	if req == nil || req.ActionId <= 0 {
		return nil, apperrors.BadRequest("action_id is required")
	}
	action, err := h.svc.Command.GetActionView(ctx, serviceOperator(ctx, ""), uint64(req.ActionId), req.GetMetadataOnly())
	if err != nil {
		return nil, err
	}
	return &manageapi.GetCommandActionResp{Action: actionViewToRPC(action)}, nil
}

// GetRepository 查询仓库详情。
func (h *Handler) GetRepository(ctx context.Context, req *manageapi.GetRepositoryReq) (*manageapi.GetRepositoryResp, error) {
	if req == nil || req.RepositoryId <= 0 {
		return nil, apperrors.BadRequest("repository_id is required")
	}
	view, err := repoapp.Default().Get(ctx, serviceOperator(ctx, ""), uint64(req.RepositoryId))
	if err != nil {
		return nil, err
	}
	return &manageapi.GetRepositoryResp{Repository: repositoryViewToRPC(view)}, nil
}

// ListRepositoryTask 查询仓库任务记录。
func (h *Handler) ListRepositoryTask(ctx context.Context, req *manageapi.ListRepositoryTaskReq) (*manageapi.ListRepositoryTaskResp, error) {
	if req == nil || req.RepositoryId <= 0 {
		return nil, apperrors.BadRequest("repository_id is required")
	}
	if req.ProjectId != nil && *req.ProjectId <= 0 {
		return nil, apperrors.BadRequest("project_id must be positive")
	}
	filter := repoapp.TaskFilter{ProjectID: uint64(req.GetProjectId()), Type: req.TaskType}
	tasks, total, _, _, err := repoapp.Default().ListFilteredTasks(ctx, serviceOperator(ctx, ""),
		uint64(req.RepositoryId), filter, int(req.Page), int(req.PageSize))
	if err != nil {
		return nil, err
	}
	items := make([]*manageapi.RepositoryTaskView, 0, len(tasks))
	for _, t := range tasks {
		items = append(items, repositoryTaskToRPC(t))
	}
	return &manageapi.ListRepositoryTaskResp{Total: total, Items: items, ProjectId: req.ProjectId}, nil
}

// ObserveAgents 按明确项目和节点清单批量取样，不对缺失 ID 另做跨项目查询。
func (h *Handler) ObserveAgents(ctx context.Context, req *manageapi.ObserveAgentsReq) (*manageapi.ObserveAgentsResp, error) {
	if req == nil {
		return nil, apperrors.BadRequest("request is required")
	}
	snap, err := h.svc.Agent.ObserveAgents(ctx, req.ProjectId, req.AgentIds)
	if err != nil {
		return nil, err
	}
	out := &manageapi.ObserveAgentsResp{
		SchemaVersion: snap.SchemaVersion, ProjectId: snap.ProjectID, ObservedAt: snap.ObservedAt,
		Items: make([]*manageapi.AgentObservation, 0, len(snap.Items)),
	}
	for _, a := range snap.Items {
		out.Items = append(out.Items, &manageapi.AgentObservation{
			Id: a.ID, ProjectId: a.ProjectID, ClusterId: a.ClusterID, AgentUuid: a.AgentUUID,
			Arch: a.Arch, AgentVersion: a.AgentVersion, Status: a.Status, AgentInstalled: a.AgentInstalled,
			Online: a.Online, LastSeenAt: a.LastSeenAt,
		})
	}
	return out, nil
}
