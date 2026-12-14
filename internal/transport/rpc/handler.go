// Package rpc manage-service 的对内 RPC 服务实现（契约 idl/manage_rpc.thrift）。
//
// 服务间调用纪律：服务间一律 Kitex（本包），对外一律 Hertz（internal/transport/http）。
// 消费方：fuxi 平台（CI/CD 与发布治理）。
//
// 鉴权模型：RPC 面为内网信任模型（k8s cluster 网络 + NetworkPolicy 边界），
// 不做 HTTP 头鉴权；调用方即视为服务主体。本包把请求里的 operator 字段
// 映射为一个「服务身份」用户（IsSuperAdmin），审计记录里 operator 落请求携带的值。
//
// 领域逻辑不重写：一律调用 internal/app/services 里的既有领域服务（与 HTTP 面同实例），
// 保证 RPC 面与 HTTP 面行为一致。
package rpc

import (
	"context"
	"strings"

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

// serviceOperator 把 RPC 请求携带的 operator 映射为服务身份用户。
//
// 内网信任模型下调用方即服务主体，故给超管数据范围（否则平台服务账号
// 看不到任何节点 —— 领域服务的 scopeFor 按 operator 的项目成员关系过滤）。
// operator 名为空时用 "rpc-service"，保证审计里非空可追。
func serviceOperator(operator string) *model.User {
	name := strings.TrimSpace(operator)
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
	view, err := h.svc.Agent.GetFor(ctx, serviceOperator(""), uint64(req.AgentId))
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
	views, total, _, _, err := h.svc.Agent.ListFor(ctx, serviceOperator(""),
		int(req.Page), int(req.PageSize), req.Status, req.Keyword)
	if err != nil {
		return nil, err
	}
	items := make([]*manageapi.AgentView, 0, len(views))
	for _, v := range views {
		if req.OnlineOnly && v.Online != agentOnlineYes {
			continue
		}
		items = append(items, agentViewToRPC(v))
	}
	return &manageapi.ListAgentsResp{Page: &manageapi.AgentPage{
		Total: total,
		Items: items,
	}}, nil
}

// RunCommand 下发命令。
//
// operator 必填：审计要能追到发起方（RPC 面无 HTTP 登录态）。
func (h *Handler) RunCommand(ctx context.Context, req *manageapi.RunCommandReq) (*manageapi.RunCommandResp, error) {
	if req == nil {
		return nil, apperrors.BadRequest("request is required")
	}
	if strings.TrimSpace(req.Operator) == "" {
		return nil, apperrors.BadRequest("operator is required")
	}
	if req.ProjectId <= 0 {
		return nil, apperrors.BadRequest("project_id is required")
	}
	if req.CommandId <= 0 {
		return nil, apperrors.BadRequest("command_id is required")
	}
	operator := serviceOperator(req.Operator)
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
	action, err := h.svc.Command.GetAction(ctx, serviceOperator(""), uint64(req.ActionId))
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
	view, err := repoapp.Default().Get(ctx, serviceOperator(""), uint64(req.RepositoryId))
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
	tasks, total, _, _, err := repoapp.Default().ListTasks(ctx, serviceOperator(""),
		uint64(req.RepositoryId), int(req.Page), int(req.PageSize))
	if err != nil {
		return nil, err
	}
	items := make([]*manageapi.RepositoryTaskView, 0, len(tasks))
	for _, t := range tasks {
		if req.TaskType != "" && t.Type != req.TaskType {
			continue
		}
		items = append(items, repositoryTaskToRPC(t))
	}
	return &manageapi.ListRepositoryTaskResp{Total: total, Items: items}, nil
}
