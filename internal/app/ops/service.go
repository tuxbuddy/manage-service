// Package ops 实现运维任务编排：升级、配置下发/回取、重启、物料执行、包安装。
//
// 服务端只负责意图编排与状态收敛；agent 通过 HTTP 拉取目标并回传结果。
package ops

import (
	"github.com/oekit/pkg/slicex"

	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/app/task"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/ingestguard"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

	"github.com/oekit/pkg/stringx"
)

const (
	maxAgentsPerTask = 500
	maxPullBatch     = 20
	defaultTimeout   = 600 * time.Second
	reapGrace        = 60 * time.Second

	// reapMinInterval 节流收割频率：收割此前随每次 agent 拉取执行，
	// ops_task_targets 无可用索引时是全表扫描；现配合
	// (status, leased_at) 索引与后台 reaper 至多每 30s 一次。
	reapMinInterval = 30 * time.Second
)

var lastOpsReap atomic.Int64 // unix 秒

var validActions = map[string]bool{
	model.OpsActionUpgrade:        true,
	model.OpsActionConfigPush:     true,
	model.OpsActionConfigFetch:    true,
	model.OpsActionRestart:        true,
	model.OpsActionRunArtifact:    true,
	model.OpsActionPackageInstall: true,
	model.OpsActionPatchApply:     true,
	model.OpsActionReboot:         true,
	model.OpsActionFileDistribute: true,
	model.OpsActionFilePull:       true,
	model.OpsActionPlugin:         true,
}

type Service struct {
	tasks     *dao.OpsTaskRepository
	agents    *dao.AgentRepository
	inventory *dao.InventoryRepository
	projects  *projectsvc.Service

	// NodeStateQuerier 是节点侧状态查询钩子（issue #3 对账框架 ops 域实现）。
	// nil = 只读控制面库（迟到回执检查）；manage-agent#3 的节点结果 Outbox
	// 落地后，services.Init 在此接入真实查询。测试注入 fake 实现对账收敛。
	NodeStateQuerier NodeStateQuerier
}

// NodeStateQuerier 查询节点侧某运维目标的真实状态（已执行成功/失败/仍在执行）。
type NodeStateQuerier func(ctx context.Context, agentID, taskID, targetID uint64) (task.NodeState, error)

func NewService() *Service {
	return &Service{
		tasks:     dao.NewOpsTaskRepository(),
		agents:    dao.NewAgentRepository(),
		inventory: dao.NewInventoryRepository(),
		projects:  projectsvc.NewService(),
	}
}

// View 任务视图。
type View struct {
	ID        uint64 `json:"id"`
	ProjectID uint64 `json:"project_id"`
	Action    string `json:"action"`
	Status    string `json:"status"`
	// AttemptID 重试代次（issue #3：task_id+attempt_id 供节点幂等去重）。
	AttemptID   int             `json:"attempt_id,omitempty"`
	Summary     string          `json:"summary"`
	Payload     json.RawMessage `json:"payload"`
	CreatorID   uint64          `json:"creator_id"`
	CreatorName string          `json:"creator_name"`
	CreatedAt   time.Time       `json:"created_at"`
	FinishedAt  *time.Time      `json:"finished_at,omitempty"`
	Targets     []*TargetView   `json:"targets,omitempty"`
	// Reason 是任务级失败原因（第一个非成功目标的 message），成功任务为空。
	// 列表页据此直接展示原因，不必逐个进详情。
	Reason string `json:"reason,omitempty"`
}

type TargetView struct {
	ID      uint64 `json:"id"`
	TaskID  uint64 `json:"task_id"`
	AgentID uint64 `json:"agent_id"`
	// ResourceID 稳定资源标识（agent uuid，issue #6 桥接点）。
	ResourceID string `json:"resource_id,omitempty"`
	Hostname   string `json:"hostname"`
	IP         string `json:"ip"`
	Status     string `json:"status"`
	Message    string `json:"message"`
	// AgentMissing 表示该目标对应的节点记录已被删除：主机名/IP 取不到，
	// 这类目标的重试只会得到 404（agent not found）。控制台据此显示
	// 「节点已删除」而不是一片空白，别让人以为是加载失败。
	AgentMissing bool            `json:"agent_missing,omitempty"`
	Result       json.RawMessage `json:"result,omitempty"`
	LeasedAt     *time.Time      `json:"leased_at,omitempty"`
	FinishedAt   *time.Time      `json:"finished_at,omitempty"`
}

// Create 创建任务并扇出到目标节点（首次下发，attempt=1）。
func (s *Service) Create(ctx context.Context, operator *model.User, projectID uint64,
	action string, agentIDs []uint64, payload json.RawMessage,
) (*View, error) {
	return s.CreateWithAttempt(ctx, operator, projectID, action, agentIDs, payload, 1)
}

// CreateWithAttempt 带重试代次的任务创建；attempt 供节点侧按
// (task_id, attempt_id) 幂等去重（issue #3 / manage-agent#3）。
func (s *Service) CreateWithAttempt(ctx context.Context, operator *model.User, projectID uint64,
	action string, agentIDs []uint64, payload json.RawMessage, attempt int,
) (*View, error) {
	return s.create(ctx, operator, projectID, action, agentIDs, payload, attempt, nil)
}

// WorkflowDispatch is an in-process capability. No HTTP or RPC request can
// construct its transaction callback or supply an authoritative target map.
type WorkflowDispatch struct {
	Kind      string
	ID        uint64
	Resources map[uint64]string
	Before    *time.Time
	Attempt   int
	Bind      func(*gorm.DB, *model.OpsTask, []*model.OpsTaskTarget) error
}

func (s *Service) CreateWorkflow(ctx context.Context, operator *model.User, projectID uint64, action string, agentIDs []uint64, payload json.RawMessage, w WorkflowDispatch) (*View, error) {
	validAction := w.Kind == "job" && (action == model.OpsActionRunArtifact || action == model.OpsActionFileDistribute) || w.Kind == "patch" && (action == model.OpsActionPatchApply || action == model.OpsActionReboot)
	if w.ID == 0 || w.Bind == nil || !validAction {
		return nil, apperrors.Forbidden("invalid workflow binding")
	}
	if w.Before != nil && !time.Now().UTC().Before(*w.Before) {
		return nil, apperrors.Forbidden("dispatch window closed")
	}
	return s.create(ctx, operator, projectID, action, agentIDs, payload, w.Attempt, &w)
}

func (s *Service) create(ctx context.Context, operator *model.User, projectID uint64, action string, agentIDs []uint64, payload json.RawMessage, attempt int, w *WorkflowDispatch) (*View, error) {
	if attempt < 1 {
		attempt = 1
	}
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	action = strings.TrimSpace(action)
	if w == nil {
		switch action {
		case model.OpsActionPatchApply, model.OpsActionReboot, model.OpsActionFileDistribute:
			return nil, apperrors.Forbidden("use the approved job or patch workflow")
		case model.OpsActionRunArtifact:
			var ref struct {
				ID uint64 `json:"artifact_id"`
			}
			if json.Unmarshal(payload, &ref) == nil && ref.ID != 0 {
				art, err := dao.NewArtifactRepository().GetByID(ctx, ref.ID)
				if err != nil || art.Source == "system" || art.ProjectID != 0 && art.ProjectID != projectID || art.ProjectID == 0 && !operator.IsSuperAdmin && art.CreatedBy != operator.ID {
					return nil, apperrors.Forbidden("artifact unavailable for direct execution")
				}
			}
		}
	}
	if !validActions[action] {
		return nil, apperrors.BadRequest("unsupported action")
	}
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	role, err := s.projects.AccessRole(ctx, operator, projectID)
	if err != nil {
		return nil, err
	}
	if role != projectsvc.GlobalRole && role != model.ProjectRoleAdmin {
		return nil, apperrors.Forbidden("project admin required")
	}
	agentIDs = dedupe(agentIDs)
	if len(agentIDs) == 0 {
		return nil, apperrors.BadRequest("agent_ids is required")
	}
	if len(agentIDs) > maxAgentsPerTask {
		return nil, apperrors.BadRequest(fmt.Sprintf("at most %d agents per task", maxAgentsPerTask))
	}
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	if !json.Valid(payload) {
		return nil, apperrors.BadRequest("payload must be valid JSON")
	}
	// payload 必须是 JSON 对象：所有动作（restart/config_push/plugin_action/...）都按对象取字段，
	// 传 "string" / 123 / [] 虽然语法合法，但下发后 agent 侧必然解析失败，等于制造一个
	// 注定失败的任务，还会把错误信息推到节点上。这里提前拒掉。
	if !isJSONObject(payload) {
		return nil, apperrors.BadRequest("payload must be a JSON object")
	}
	now := time.Now().UTC()
	task := &model.OpsTask{
		ProjectID:   projectID,
		Action:      action,
		Status:      model.OpsTaskPending,
		PayloadJSON: string(payload),
		CreatorID:   operator.ID,
		CreatorName: operatorName(operator),
		AttemptID:   attempt,
		CreatedAt:   now,
	}
	// 一次 IN 查询取回全部节点做校验，替代逐个 GetByID（上限 500 次 PK 查询）。
	byID, err := s.agents.GetByIDs(ctx, agentIDs)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	targets := make([]*model.OpsTaskTarget, 0, len(agentIDs))
	for _, agentID := range agentIDs {
		agent, ok := byID[agentID]
		if !ok {
			return nil, apperrors.NotFound(fmt.Sprintf("agent %d not found", agentID))
		}
		if agent.Status != model.AgentStatusAllowed {
			return nil, apperrors.BadRequest(fmt.Sprintf("agent %d is blocked", agentID))
		}
		if w != nil && (agent.AgentUUID == "" || agent.AgentUUID != w.Resources[agentID] || agent.ProjectID != projectID) {
			return nil, apperrors.Forbidden("workflow target identity changed")
		}
		if w != nil && !supportsWorkflow(agent, action, nil) {
			return nil, apperrors.Forbidden(fmt.Sprintf("agent %d lacks %s capability", agentID, action))
		}
		if !operator.IsSuperAdmin && agent.ProjectID != projectID {
			return nil, apperrors.Forbidden(fmt.Sprintf("agent %d does not belong to this project", agentID))
		}
		targets = append(targets, &model.OpsTaskTarget{
			AgentID: agentID, Status: model.OpsTargetPending, AttemptID: attempt,
			CreatedAt: now, UpdatedAt: now,
		})
	}
	task.Summary = fmt.Sprintf("%s to %d agents", action, len(targets))
	if w != nil {
		task.Workflow, task.WorkflowID, task.DispatchBefore = w.Kind, w.ID, w.Before
		for _, target := range targets {
			target.BoundResource = w.Resources[target.AgentID]
		}
		if err := s.tasks.CreateAndBind(ctx, task, targets, w.Bind); err != nil {
			return nil, err
		}
		return toView(task, targets), nil
	}
	if err := s.tasks.CreateWithTargets(ctx, task, targets); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create ops task failed", err)
	}
	return s.Get(ctx, operator, task.ID)
}

func (s *Service) List(ctx context.Context, operator *model.User, projectID uint64,
	page, pageSize int, status, action string, agentID uint64,
) ([]*View, int64, int, int, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, 0, 0, 0, err
	}
	page, pageSize = paging.Normalize(page, pageSize, 20, 100)
	tasks, total, err := s.tasks.ListTasks(ctx, projectID, page, pageSize, status, action, agentID)
	if err != nil {
		return nil, 0, page, pageSize, apperrors.Wrap(apperrors.CodeDBError, "list ops tasks failed", err)
	}
	taskIDs := make([]uint64, 0, len(tasks))
	for _, task := range tasks {
		taskIDs = append(taskIDs, task.ID)
	}
	failures, err := s.tasks.FailureTargets(ctx, taskIDs)
	if err != nil {
		// 原因只是辅助信息，查失败不阻断列表。
		failures = map[uint64]*model.OpsTaskTarget{}
	}
	views := make([]*View, 0, len(tasks))
	for _, task := range tasks {
		view := toView(task, nil)
		if target, ok := failures[task.ID]; ok {
			// 带上 target 的 status：节点回空消息时按状态兜底，避免「失败但原因列空白」。
			view.Reason = firstFailureReason(target.Message, target.Status)
		}
		views = append(views, view)
	}
	return views, total, page, pageSize, nil
}

// firstFailureReason 归一失败原因：优先用节点给的消息，缺失时按状态兜底一句，
// 避免详情里出现「失败了但什么都没写」。
func firstFailureReason(message, status string) string {
	message = strings.TrimSpace(message)
	if message != "" {
		return message
	}
	switch status {
	case model.OpsTargetTimeout:
		return "节点未在超时内领取任务（可能离线或未开启相关开关）"
	case model.OpsTargetUnknown:
		return "执行结果未知：节点已领取但未收到回传（重试前必须先对账）"
	case model.OpsTargetCanceled:
		return "任务被取消，该节点未执行"
	case model.OpsTargetFailed:
		return "节点未返回失败原因"
	}
	return ""
}

func (s *Service) Get(ctx context.Context, operator *model.User, taskID uint64) (*View, error) {
	task, err := s.loadTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, task.ProjectID); err != nil {
		return nil, err
	}
	targets, err := s.tasks.ListTargets(ctx, taskID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list targets failed", err)
	}
	view := toView(task, targets)
	// 主机名/IP 一次 IN 查询补齐，替代逐 target GetByID（上限 500 次）。
	agentIDs := make([]uint64, 0, len(view.Targets))
	for _, target := range view.Targets {
		agentIDs = append(agentIDs, target.AgentID)
	}
	byID, err := s.agents.GetByIDs(ctx, agentIDs)
	if err == nil {
		for _, target := range view.Targets {
			agent, ok := byID[target.AgentID]
			if !ok {
				target.AgentMissing = true
				continue
			}
			target.Hostname = agent.Hostname
			target.IP = agent.IP
			// 稳定资源标识（issue #6）：视图随 uuid 引用，不随 IP 漂移。
			target.ResourceID = agent.AgentUUID
		}
	}
	return view, nil
}

func (s *Service) Cancel(ctx context.Context, operator *model.User, taskID uint64) (*View, error) {
	task, err := s.loadTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, task.ProjectID); err != nil {
		return nil, err
	}
	role, err := s.projects.AccessRole(ctx, operator, task.ProjectID)
	if err != nil {
		return nil, err
	}
	if role != projectsvc.GlobalRole && role != model.ProjectRoleAdmin {
		return nil, apperrors.Forbidden("project admin required")
	}
	if task.Status == model.OpsTaskSuccess || task.Status == model.OpsTaskFailed ||
		task.Status == model.OpsTaskCanceled || task.Status == model.OpsTaskUnknown {
		return s.Get(ctx, operator, taskID)
	}
	if task.Workflow != "" {
		if err := s.tasks.CancelWorkflow(ctx, taskID, time.Now().UTC()); err != nil {
			return nil, apperrors.WrapDB(err)
		}
		s.refreshTask(ctx, taskID)
		return s.Get(ctx, operator, taskID)
	}
	if err := s.tasks.CancelTask(ctx, taskID, time.Now().UTC()); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "cancel task failed", err)
	}
	return s.Get(ctx, operator, taskID)
}

// Retry 只重试已确认失败、超时或取消的目标。对账期间的迟到回执优先，
// 仍在执行或结果未知的目标必须留在原任务中等待回传。
func (s *Service) Retry(ctx context.Context, operator *model.User, taskID uint64) (*View, error) {
	original, err := s.loadTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if err := s.projects.RequireAdmin(ctx, operator, original.ProjectID); err != nil {
		return nil, err
	}
	if original.Workflow != "" {
		return nil, apperrors.Forbidden("retry from the originating workflow with fresh approval")
	}
	targets, changed, err := s.reconciledTargets(ctx, taskID)
	if err != nil {
		return nil, err
	}
	var agentIDs []uint64
	var awaiting bool
	for _, target := range targets {
		switch target.Status {
		case model.OpsTargetFailed, model.OpsTargetTimeout, model.OpsTargetCanceled:
			agentIDs = append(agentIDs, target.AgentID)
		case model.OpsTargetSuccess:
			// 已完成，不重放。
		default:
			awaiting = true
		}
	}
	if len(agentIDs) == 0 {
		if awaiting {
			return nil, apperrors.Conflict("任务仍在执行或结果未知，请先核实执行结果")
		}
		if changed {
			return s.Get(ctx, operator, taskID)
		}
		return nil, apperrors.BadRequest("no failed targets to retry")
	}
	return s.CreateWithAttempt(ctx, operator, original.ProjectID, original.Action, agentIDs,
		json.RawMessage(original.PayloadJSON), original.AttemptID+1)
}

// reconciledTargets 让重试、显式对账和统一查询按同一状态判断。仅在目标变化时
// 刷新任务，避免一次只读查询重写已完成任务的结束时间。
func (s *Service) reconciledTargets(ctx context.Context, taskID uint64) ([]*model.OpsTaskTarget, bool, error) {
	targets, err := s.tasks.ListTargets(ctx, taskID)
	if err != nil {
		return nil, false, apperrors.Wrap(apperrors.CodeDBError, "list targets failed", err)
	}
	if s.NodeStateQuerier == nil {
		// 没有节点查询能力时，以控制面保存的真实回执为准。
		return targets, false, nil
	}
	before := make(map[uint64]string)
	var queryErr error
	for _, target := range targets {
		if target.Status != model.OpsTargetUnknown && target.Status != model.OpsTargetFailed {
			continue
		}
		before[target.ID] = target.Status
		if queryErr = s.reconcileTarget(ctx, target); queryErr != nil {
			break
		}
	}
	if len(before) == 0 {
		return targets, false, nil
	}
	// 查询后续节点时，前面节点的真实回执也可能到达。统一重读后再决定重试范围。
	latest, err := s.tasks.ListTargets(ctx, taskID)
	if err != nil {
		return nil, false, apperrors.Wrap(apperrors.CodeDBError, "reload targets failed", err)
	}
	for _, target := range latest {
		if old, ok := before[target.ID]; ok && old != target.Status {
			s.refreshTask(ctx, taskID)
			return latest, true, queryErr
		}
	}
	return latest, false, queryErr
}

// reconcileTarget 按查询前的状态条件更新，避免覆盖查询节点期间到达的真实回执。
func (s *Service) reconcileTarget(ctx context.Context, target *model.OpsTaskTarget) error {
	node, err := s.NodeStateQuerier(ctx, target.AgentID, target.TaskID, target.ID)
	if err != nil {
		return apperrors.Conflict("无法核实节点执行结果，请稍后重试")
	}
	var state string
	switch task.ConvergeState(node) {
	case task.StateSucceeded:
		state = model.OpsTargetSuccess
	case task.StateFailed:
		state = model.OpsTargetFailed
	case task.StateRunning:
		state = model.OpsTargetRunning
	default:
		state = model.OpsTargetUnknown
	}
	if state != target.Status {
		now := time.Now().UTC()
		fields := map[string]any{
			"status": state, "message": truncate(task.ReconcileSummary(
				task.TaskItem{Domain: task.DomainOps, TaskID: target.TaskID}, node), 500),
			"updated_at": now, "finished_at": now,
		}
		if state == model.OpsTargetRunning {
			fields["finished_at"] = nil
			fields["leased_at"] = now
		}
		if err := s.tasks.ReconcileTarget(ctx, target.ID, target.Status, fields); err != nil {
			return apperrors.Wrap(apperrors.CodeDBError, "reconcile target failed", err)
		}
	}
	return nil
}

// Reconcile 显式对账动作（issue #3）：对任务内全部 unknown/failed 目标
// 查询节点侧真实状态并收敛——「已完成」收敛 Succeeded，禁止盲目重放。
// 需要项目管理员或超级管理员。
func (s *Service) Reconcile(ctx context.Context, operator *model.User, taskID uint64) (*View, error) {
	original, err := s.loadTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if err := s.projects.RequireAdmin(ctx, operator, original.ProjectID); err != nil {
		return nil, err
	}
	if _, _, err := s.reconciledTargets(ctx, taskID); err != nil {
		return nil, err
	}
	return s.Get(ctx, operator, taskID)
}

// QueryNodeState 实现 task.Reconciler（统一对账入口的 ops 域实现）：
// 任务级对账 = 逐 target 对账后取聚合结论。
func (s *Service) QueryNodeState(ctx context.Context, ref task.TaskItem) (task.NodeState, error) {
	targets, _, err := s.reconciledTargets(ctx, ref.TaskID)
	if err != nil {
		return task.NodeState{}, err
	}
	successCount := 0
	for _, target := range targets {
		switch target.Status {
		case model.OpsTargetSuccess:
			successCount++
		case model.OpsTargetRunning, model.OpsTargetSent:
			return task.NodeState{State: task.StateRunning, Detail: "节点仍在执行，等待回执"}, nil
		}
	}
	switch {
	case len(targets) > 0 && successCount == len(targets):
		return task.NodeState{State: task.StateSucceeded, Detail: "对账后全部目标已完成"}, nil
	case successCount > 0:
		return task.NodeState{State: task.StateUnknown, Detail: "对账后部分目标仍未确认"}, nil
	default:
		return task.NodeState{State: task.StateUnknown, Detail: "对账后无已完成目标"}, nil
	}
}

// AgentTask 是下发给 agent 的单个目标。
type AgentTask struct {
	TargetID   uint64          `json:"target_id"`
	TaskID     uint64          `json:"task_id"`
	Action     string          `json:"action"`
	Payload    json.RawMessage `json:"payload"`
	TimeoutSec int             `json:"timeout_sec"`
	// AttemptID 重试代次：节点侧幂等去重键 (task_id, attempt_id)（issue #3）。
	AttemptID int `json:"attempt_id,omitempty"`
}

// Pull 由 agent 领取待执行目标。
func (s *Service) Pull(ctx context.Context, agentID uint64, limit int) ([]*AgentTask, error) {
	return s.PullWithManifest(ctx, agentID, limit, "")
}

func supportsWorkflow(agent *model.Agent, action string, live *string) bool {
	c := agent.Workflows()
	var need string
	var enabled bool
	switch action {
	case model.OpsActionFileDistribute:
		need, enabled = "file.distribute", c.Distribute
	case model.OpsActionPatchApply:
		need, enabled = "patch.apply", c.Apply
	case model.OpsActionReboot:
		need, enabled = "reboot", c.Reboot
	case model.OpsActionRunArtifact:
		return true
	default:
		return false
	}
	if !enabled || live == nil {
		return enabled
	}
	if len(*live) > 256 {
		return false
	}
	for _, name := range strings.Split(*live, ",") {
		if name == need {
			return true
		}
	}
	return false
}

// PullWithManifest also checks the opt-ins on the current poll. A disabled or
// downgraded agent must never receive a new action on an older inventory alone.
func (s *Service) PullWithManifest(ctx context.Context, agentID uint64, limit int, live string) ([]*AgentTask, error) {
	state, err := s.agents.OpsPullState(ctx, agentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("agent not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if state.Status != model.AgentStatusAllowed || !state.AgentInstalled {
		return nil, apperrors.Forbidden("agent is blocked or not installed")
	}
	if limit <= 0 || limit > maxPullBatch {
		limit = 5
	}
	s.reap(ctx)
	if !state.HasPending {
		ingestguard.ObserveOpsPull(false, 0)
		return []*AgentTask{}, nil
	}
	now := time.Now().UTC()
	leased, err := s.tasks.LeaseTargets(ctx, agentID, limit, now)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "lease targets failed", err)
	}
	out := make([]*AgentTask, 0, len(leased))
	// 租约对应的任务一次 IN 查询取回，替代逐 target GetTask。
	taskIDs := make([]uint64, 0, len(leased))
	seen := make(map[uint64]struct{}, len(leased))
	for _, target := range leased {
		if _, ok := seen[target.TaskID]; !ok {
			seen[target.TaskID] = struct{}{}
			taskIDs = append(taskIDs, target.TaskID)
		}
	}
	tasksByID, err := s.tasks.GetTasks(ctx, taskIDs)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load tasks failed", err)
	}
	for _, target := range leased {
		task, ok := tasksByID[target.TaskID]
		if !ok {
			continue
		}
		if task.Workflow != "" {
			reason := ""
			a, aerr := s.agents.GetByID(ctx, agentID)
			creator, uerr := dao.NewUserRepository().GetByID(ctx, task.CreatorID)
			switch {
			case aerr != nil || a.ProjectID != task.ProjectID || a.AgentUUID != target.BoundResource || a.Status != model.AgentStatusAllowed:
				reason = "target identity changed"
			case !supportsWorkflow(a, task.Action, &live):
				reason = "workflow capability disabled or unavailable"
			case task.DispatchBefore != nil && !now.Before(*task.DispatchBefore):
				reason = "dispatch window closed"
			case uerr != nil || creator.Status != model.UserStatusActive || s.projects.RequireAdmin(ctx, creator, task.ProjectID) != nil:
				reason = "creator is no longer authorized"
			case task.Status == model.OpsTaskCanceled:
				reason = "workflow canceled"
			}
			if reason != "" {
				if err := s.tasks.MarkTarget(ctx, target.ID, map[string]any{"status": model.OpsTargetFailed, "message": "DENIED_BY_CONTROL_PLANE: " + reason, "finished_at": now, "updated_at": now}); err != nil {
					return nil, err
				}
				s.refreshTask(ctx, task.ID)
				continue
			}
		}
		timeout := defaultTimeout
		var payload struct {
			TimeoutSec int `json:"timeout_sec"`
		}
		_ = json.Unmarshal([]byte(task.PayloadJSON), &payload)
		if payload.TimeoutSec > 0 {
			timeout = time.Duration(payload.TimeoutSec) * time.Second
		}
		out = append(out, &AgentTask{
			TargetID: target.ID, TaskID: task.ID, Action: task.Action,
			Payload: json.RawMessage(task.PayloadJSON), TimeoutSec: int(timeout.Seconds()),
			AttemptID: target.AttemptID,
		})
	}
	ingestguard.ObserveOpsPull(true, len(out))
	return out, nil
}

// deniedByLocalPolicyMessage 与命令域同口径（manage-agent#29）：agent 回执
// denied 却没带原因时用它兜底，前端按 DENIED_BY_* 前缀译成中文。
const deniedByLocalPolicyMessage = "DENIED_BY_LOCAL_POLICY: agent rejected the action before execution"

// normalizeTargetReportStatus 归一 agent 回执的 target 状态。
//
// denied（manage-agent#29）：节点本地策略或特权面白名单拒绝执行，节点没跑
// 动作、没有副作用。落 failed 并保留 DENIED_BY_* 原因——落 unknown 会让
// 控制台误报「可能已执行成功」，400 拒收则让 agent 无限重发、最终仍是 unknown。
func normalizeTargetReportStatus(status, message string) (string, string, error) {
	status = strings.ToLower(strings.TrimSpace(status))
	message = strings.TrimSpace(message)
	switch status {
	case model.OpsTargetSuccess, model.OpsTargetFailed, model.OpsTargetTimeout:
	case model.OpsTargetDenied:
		status = model.OpsTargetFailed
		if message == "" {
			message = deniedByLocalPolicyMessage
		}
	default:
		return "", message, apperrors.BadRequest("status must be success, failed, timeout or denied")
	}
	return status, message, nil
}

// Report 由 agent 回传目标执行结果。
func (s *Service) Report(ctx context.Context, agentID, targetID uint64, status, message string,
	result json.RawMessage,
) error {
	state, err := s.agents.AccessStateByID(ctx, agentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperrors.NotFound("agent not found")
		}
		return apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if state.Status != model.AgentStatusAllowed {
		return apperrors.Forbidden("agent is blocked")
	}
	reported := strings.ToLower(strings.TrimSpace(status))
	normalized, normalizedMessage, err := normalizeTargetReportStatus(status, message)
	if err != nil {
		return err
	}
	status, message = normalized, normalizedMessage
	target, err := s.loadTarget(ctx, targetID)
	if err != nil {
		return err
	}
	if target.AgentID != agentID {
		return apperrors.NotFound("target not found")
	}
	now := time.Now().UTC()
	if len(result) == 0 {
		result = json.RawMessage(`{}`)
	}
	fields := map[string]any{
		"status": status, "message": truncate(message, 500), "result": string(result),
		"finished_at": now, "updated_at": now,
	}
	if target.BoundResource != "" {
		fields["reported_status"] = reported
		if reported == model.OpsTargetDenied && !strings.Contains(message, "DENIED_BY_") {
			fields["message"] = truncate("DENIED_BY_LOCAL_POLICY: "+message, 500)
		}
		// Preserve a final receipt under concurrent retries of the agent outbox.
		if err := s.tasks.RecordWorkflowResult(ctx, targetID, agentID, fields); err != nil {
			return apperrors.WrapDB(err)
		}
	} else if err := s.tasks.MarkTarget(ctx, targetID, fields); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "save target result failed", err)
	}
	// plugin_action 的 result 带回了 agent 的最新插件快照；顺手刷新清单，
	// 否则控制台要等下一次 inventory 周期（默认 6 小时）才能看到启停结果。
	if status == model.OpsTargetSuccess {
		if task, err := s.tasks.GetTask(ctx, target.TaskID); err == nil &&
			task.Action == model.OpsActionPlugin {
			s.persistPluginSnapshot(ctx, agentID, result)
		}
	}
	s.refreshTask(ctx, target.TaskID)
	return nil
}

// 插件快照入库前按 instance_plugins 的列宽裁剪。MySQL 下超长值会让整条事务失败，
// 快照被静默丢弃、控制台一直显示旧清单；SQLite 不校验长度，问题会藏到换库那天。
const (
	snapshotPluginNameMax    = 128
	snapshotPluginVersionMax = 64
	snapshotPluginStatusMax  = 32
	snapshotPluginDescMax    = 255
	snapshotPluginCronMax    = 64
	snapshotPluginMsgMax     = 512
)

// truncateRunes 收敛 oekit stringx 单源（按字符截断：插件名/版本列宽按字符计）。
func truncateRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	out, _ := stringx.TruncRunes(value, limit)
	return out
}

// normalizePluginSnapshot 清洗 agent 回传的快照：
//   - 丢掉没有名字的条目：列表里就是一行空白，既不能看也不能操作，还会让前端 row-key 重复；
//   - 同名条目只保留最后一条（快照里后出现的通常是最新状态）；
//   - 所有字段按列宽裁剪，pid 负值归零。
func normalizePluginSnapshot(agentID uint64, items []model.InstancePlugin, now time.Time) []model.InstancePlugin {
	out := make([]model.InstancePlugin, 0, len(items))
	indexByName := make(map[string]int, len(items))
	for _, item := range items {
		plugin := item
		plugin.ID = 0
		plugin.AgentID = agentID
		plugin.CollectedAt = now
		plugin.Name = truncateRunes(strings.TrimSpace(plugin.Name), snapshotPluginNameMax)
		if plugin.Name == "" {
			continue
		}
		plugin.Version = truncateRunes(strings.TrimSpace(plugin.Version), snapshotPluginVersionMax)
		plugin.Status = truncateRunes(strings.TrimSpace(plugin.Status), snapshotPluginStatusMax)
		plugin.Description = truncateRunes(plugin.Description, snapshotPluginDescMax)
		plugin.Cron = truncateRunes(plugin.Cron, snapshotPluginCronMax)
		plugin.LastMessage = truncateRunes(plugin.LastMessage, snapshotPluginMsgMax)
		if plugin.PID < 0 {
			plugin.PID = 0
		}
		if index, ok := indexByName[plugin.Name]; ok {
			out[index] = plugin
			continue
		}
		indexByName[plugin.Name] = len(out)
		out = append(out, plugin)
	}
	return out
}

// persistPluginSnapshot 把 plugin_action 回传的快照写入 instance_plugins。
// 快照是权威数据（包含禁用插件），因此整体替换；失败不影响任务结果。
func (s *Service) persistPluginSnapshot(ctx context.Context, agentID uint64, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var payload struct {
		Plugins []model.InstancePlugin `json:"plugins"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Plugins == nil {
		return
	}
	plugins := normalizePluginSnapshot(agentID, payload.Plugins, time.Now().UTC())
	// 有内容但全部被清洗掉，说明快照本身有问题；此时保留原清单，避免误清空。
	if len(payload.Plugins) > 0 && len(plugins) == 0 {
		return
	}
	_ = s.inventory.ReplacePlugins(ctx, agentID, plugins)
}

// isJSONObject 判断 payload 是否为一个 JSON 对象（允许带前后空白）。
func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}'
}

// TerminateAgentTargets 在节点被删除时收尾它在途的运维目标，并刷新任务聚合状态。
//
// 少了这一步，删节点等于给控制台留一条幽灵任务：目标永远领不到、重试必然
// 404（agent not found），任务就永久钉在「等待执行 / 执行中」（43 环境 #605）。
func (s *Service) TerminateAgentTargets(ctx context.Context, agentID uint64) error {
	taskIDs, err := s.tasks.FinalizeAgentTargets(ctx, agentID, time.Now().UTC())
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "finalize agent targets failed", err)
	}
	for _, taskID := range taskIDs {
		s.refreshTask(ctx, taskID)
	}
	return nil
}

func (s *Service) refreshTask(ctx context.Context, taskID uint64) {
	counts, err := s.tasks.TargetCounts(ctx, taskID)
	if err != nil {
		return
	}
	total, terminal := int64(0), int64(0)
	unknownCount := int64(0)
	for status, count := range counts {
		total += count
		switch status {
		case model.OpsTargetSuccess, model.OpsTargetFailed, model.OpsTargetTimeout,
			model.OpsTargetCanceled, model.OpsTargetUnknown:
			terminal += count
		}
		if status == model.OpsTargetUnknown {
			unknownCount = count
		}
	}
	if total == 0 || terminal < total {
		status := model.OpsTaskRunning
		if counts[model.OpsTargetPending] == total {
			status = model.OpsTaskPending
		}
		_ = s.tasks.UpdateTask(ctx, taskID, map[string]any{"status": status, "finished_at": nil})
		return
	}
	status := model.OpsTaskPartialSuccess
	success := counts[model.OpsTargetSuccess]
	switch {
	case success == total:
		status = model.OpsTaskSuccess
	case unknownCount > 0:
		// 有目标结果未知：任务聚合状态同样落 unknown（控制面超时 ≠ 失败），
		// 看板/审计据此呈现「待对账」而不是「失败」。
		status = model.OpsTaskUnknown
	case success == 0:
		status = model.OpsTaskFailed
	}
	now := time.Now().UTC()
	_ = s.tasks.UpdateTask(ctx, taskID, map[string]any{"status": status, "finished_at": now})
}

// Cleanup 归档清理运维任务：只删终态（success/partial_success/failed/canceled），
// 在途任务（pending/running）不受影响；连带的 target 一并删除。
// 需要项目管理员或超级管理员；DryRun 只统计不删除。
func (s *Service) Cleanup(ctx context.Context, operator *model.User, projectID uint64,
	before *time.Time, statuses []string, dryRun bool,
) (matched int64, deleted int64, effective []string, err error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return 0, 0, nil, err
	}
	role, accessErr := s.projects.AccessRole(ctx, operator, projectID)
	if accessErr != nil {
		return 0, 0, nil, accessErr
	}
	if role != projectsvc.GlobalRole && role != model.ProjectRoleAdmin {
		return 0, 0, nil, apperrors.Forbidden("project admin required")
	}
	effective, err = normalizeCleanupStatuses(statuses, dao.TerminalTaskStatuses)
	if err != nil {
		return 0, 0, nil, err
	}
	filter := dao.TaskCleanupFilter{ProjectID: projectID, Statuses: effective, Before: before}
	matched, err = s.tasks.CountTerminalTasks(ctx, filter)
	if err != nil {
		return 0, 0, effective, apperrors.Wrap(apperrors.CodeDBError, "count ops tasks failed", err)
	}
	if dryRun || matched == 0 {
		return matched, 0, effective, nil
	}
	deleted, err = s.tasks.DeleteTerminalTasks(ctx, filter)
	if err != nil {
		return matched, 0, effective, apperrors.Wrap(apperrors.CodeDBError, "delete ops tasks failed", err)
	}
	return matched, deleted, effective, nil
}

// normalizeCleanupStatuses 校验清理状态集合：缺省用全部终态；
// 传了非终态（pending/running）直接拒绝，避免误删在途任务。
func normalizeCleanupStatuses(input []string, terminal []string) ([]string, error) {
	allowed := make(map[string]bool, len(terminal))
	for _, status := range terminal {
		allowed[status] = true
	}
	if len(input) == 0 {
		return terminal, nil
	}
	seen := make(map[string]bool, len(input))
	out := make([]string, 0, len(input))
	for _, raw := range input {
		status := strings.ToLower(strings.TrimSpace(raw))
		if status == "" {
			continue
		}
		if !allowed[status] {
			return nil, apperrors.BadRequest(fmt.Sprintf(
				"status %q cannot be cleaned; only finished tasks are allowed", raw))
		}
		if seen[status] {
			continue
		}
		seen[status] = true
		out = append(out, status)
	}
	if len(out) == 0 {
		return terminal, nil
	}
	return out, nil
}

func (s *Service) reap(ctx context.Context) {
	now := time.Now().Unix()
	last := lastOpsReap.Load()
	if now-last < int64(reapMinInterval/time.Second) {
		return
	}
	if !lastOpsReap.CompareAndSwap(last, now) {
		return
	}
	s.reapTargets(ctx)
}

// ReapNow 绕过节流立即收割一次（测试与运维工具使用）。
func (s *Service) ReapNow(ctx context.Context) {
	lastOpsReap.Store(time.Now().Unix())
	s.reapTargets(ctx)
}

func (s *Service) reapTargets(ctx context.Context) {
	cutoff := time.Now().UTC().Add(-defaultTimeout - reapGrace)
	stamp := time.Now().UTC()
	_, _ = s.tasks.ReapLeased(ctx, cutoff, stamp)
	taskIDs, _ := s.tasks.ReapUnclaimed(ctx, cutoff, stamp)
	staleIDs, _ := s.tasks.ListUnconvergedTasks(ctx, 200)
	for _, taskID := range append(taskIDs, staleIDs...) {
		s.refreshTask(ctx, taskID)
	}
}

// RunReaper 周期收割兜底，随 ctx 退出；低流量部署下保证超时 target 及时收敛。
func (s *Service) RunReaper(ctx context.Context) {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.reap(ctx)
		}
	}
}

func (s *Service) loadTask(ctx context.Context, taskID uint64) (*model.OpsTask, error) {
	task, err := s.tasks.GetTask(ctx, taskID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("ops task not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return task, nil
}

func (s *Service) loadTarget(ctx context.Context, targetID uint64) (*model.OpsTaskTarget, error) {
	target, err := s.tasks.GetTarget(ctx, targetID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("target not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return target, nil
}

func toView(task *model.OpsTask, targets []*model.OpsTaskTarget) *View {
	view := &View{
		ID: task.ID, ProjectID: task.ProjectID, Action: task.Action, Status: task.Status,
		AttemptID: task.AttemptID,
		Summary:   task.Summary, Payload: json.RawMessage(task.PayloadJSON),
		CreatorID: task.CreatorID, CreatorName: task.CreatorName,
		CreatedAt: task.CreatedAt, FinishedAt: task.FinishedAt,
	}
	for _, target := range targets {
		message := firstFailureReason(target.Message, target.Status)
		if view.Reason == "" && message != "" {
			view.Reason = message
		}
		view.Targets = append(view.Targets, &TargetView{
			ID: target.ID, TaskID: target.TaskID, AgentID: target.AgentID, Status: target.Status,
			Message: message, Result: json.RawMessage(target.ResultJSON),
			LeasedAt: target.LeasedAt, FinishedAt: target.FinishedAt,
		})
	}
	return view
}

func dedupe(ids []uint64) []uint64 {
	return slicex.Unique(slicex.Filter(ids, func(id uint64) bool { return id != 0 }))
}

func operatorName(user *model.User) string {
	if user == nil {
		return ""
	}
	if user.DisplayName != "" {
		return user.DisplayName
	}
	return user.Username
}

// truncate 收敛 oekit stringx 单源（字节预算：任务消息列宽）。
func truncate(text string, limit int) string {
	out, _ := stringx.TruncBytes(strings.TrimSpace(text), limit)
	return out
}
