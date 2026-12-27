package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/ids"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

	"github.com/oekit/authx/uidgen"
	"github.com/oekit/pkg/slicex"
	"github.com/oekit/pkg/stringx"
)

const (
	defaultPageSize = 20
	maxPageSize     = 100
	maxAgentsPerRun = 200
	maxPullBatch    = 20

	defaultCommandTimeout = 120
	defaultMaxTimeout     = 900
	defaultMaxOutputBytes = 256 << 10
	defaultPendingTTL     = 60 * time.Minute
	reportGrace           = 60 * time.Second
)

// Service 命令助手域服务。
type Service struct {
	commands       *dao.CommandRepository
	actions        *dao.ActionRepository
	agents         *dao.AgentRepository
	projects       *projectsvc.Service
	defaultTimeout int
	maxTimeout     int
	maxOutput      int64
	pendingTTL     time.Duration
}

// NewService 构造服务；配置缺省时使用内置默认值。
func NewService() *Service {
	svc := &Service{
		commands:       dao.NewCommandRepository(),
		actions:        dao.NewActionRepository(),
		agents:         dao.NewAgentRepository(),
		projects:       projectsvc.NewService(),
		defaultTimeout: defaultCommandTimeout,
		maxTimeout:     defaultMaxTimeout,
		maxOutput:      defaultMaxOutputBytes,
		pendingTTL:     defaultPendingTTL,
	}
	if conf.GlobalConfig != nil {
		if conf.GlobalConfig.Command.DefaultTimeoutSec > 0 {
			svc.defaultTimeout = conf.GlobalConfig.Command.DefaultTimeoutSec
		}
		if conf.GlobalConfig.Command.MaxTimeoutSec > 0 {
			svc.maxTimeout = conf.GlobalConfig.Command.MaxTimeoutSec
		}
		if conf.GlobalConfig.Command.MaxOutputBytes > 0 {
			svc.maxOutput = conf.GlobalConfig.Command.MaxOutputBytes
		}
		if conf.GlobalConfig.Command.PendingTTLMinutes > 0 {
			svc.pendingTTL = time.Duration(conf.GlobalConfig.Command.PendingTTLMinutes) * time.Minute
		}
	}
	return svc
}

// View 命令视图。
type View struct {
	ID          uint64    `json:"id"`
	ProjectID   uint64    `json:"project_id"`
	Type        string    `json:"type"`
	Domain      string    `json:"domain"`
	Title       string    `json:"title"`
	Detail      string    `json:"detail"`
	Language    string    `json:"language"`
	Content     string    `json:"content"`
	Params      []Param   `json:"params"`
	TimeoutSec  int       `json:"timeout_sec"`
	Builtin     bool      `json:"builtin"`
	CreatorID   uint64    `json:"creator_id"`
	CreatorName string    `json:"creator_name"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// ActionView 执行记录视图；列表不返回 output，详情才返回。
type ActionView struct {
	ID            uint64
	BatchID       string
	ProjectID     uint64
	CommandID     uint64
	CommandTitle  string
	OperatorID    uint64
	OperatorName  string
	AgentID       uint64
	AgentHostname string
	AgentIP       string
	// AgentResourceID 稳定资源标识（agent uuid 快照，issue #6）。
	AgentResourceID string
	Params          map[string]string
	CommandLine     string
	Status          string
	ExitCode        int
	Output          string
	OutputTruncated bool
	Error           string
	TimeoutSec      int
	LeasedAt        *time.Time
	StartedAt       *time.Time
	FinishedAt      *time.Time
	CreatedAt       time.Time
}

// AgentTask 是下发给 agent 的最小执行载荷。
type AgentTask struct {
	ActionID    uint64
	BatchID     string
	Title       string
	CommandLine string
	TimeoutSec  int
}

// ReportInput 是 agent 回传的执行结果。
type ReportInput struct {
	Status     string
	ExitCode   int
	Output     string
	Error      string
	StartedAt  int64
	FinishedAt int64
}

// CreateInput 新建命令入参。
type CreateInput struct {
	Type       string
	Domain     string
	Title      string
	Detail     string
	Content    string
	Params     []Param
	TimeoutSec int
}

// UpdateInput 修改命令入参；Type/Domain 为空表示沿用原值。
type UpdateInput struct {
	Type       string
	Domain     string
	Title      string
	Detail     string
	Content    string
	Params     []Param
	TimeoutSec int
}

// ActionFilter 执行记录过滤条件。
type ActionFilter struct {
	Status    string
	CommandID uint64
	AgentID   uint64
	BatchID   string
	Keyword   string
	Page      int
	PageSize  int
}

// List 分页查询项目可见命令（项目自定义 + 平台内置）。
func (s *Service) List(ctx context.Context, operator *model.User, projectID uint64, page, pageSize int,
	typeFilter, domain, keyword string,
) ([]*View, int64, int, int, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, 0, 0, 0, err
	}
	page, pageSize = paging.Normalize(page, pageSize, defaultPageSize, maxPageSize)
	commands, total, err := s.commands.List(ctx, projectID, page, pageSize,
		strings.TrimSpace(typeFilter), strings.TrimSpace(domain), strings.TrimSpace(keyword))
	if err != nil {
		return nil, 0, page, pageSize, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	views := make([]*View, 0, len(commands))
	for _, command := range commands {
		views = append(views, toView(command))
	}
	return views, total, page, pageSize, nil
}

// Builtins 返回平台内置命令（旧 ListGlobalCmds）。
func (s *Service) Builtins(ctx context.Context, operator *model.User) ([]*View, error) {
	commands, err := s.commands.ListBuiltin(ctx)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	views := make([]*View, 0, len(commands))
	for _, command := range commands {
		views = append(views, toView(command))
	}
	return views, nil
}

// Types 返回命令类型清单（旧 ListCmdTypes）。
func (s *Service) Types(ctx context.Context, operator *model.User, projectID uint64) ([]string, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	types, err := s.commands.ListTypes(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return types, nil
}

// Get 查询单个命令；内置命令任何登录用户可读。
func (s *Service) Get(ctx context.Context, operator *model.User, commandID uint64) (*View, error) {
	command, err := s.loadCommand(ctx, commandID)
	if err != nil {
		return nil, err
	}
	if command.ProjectID != 0 {
		if _, err := s.projects.Get(ctx, operator, command.ProjectID); err != nil {
			return nil, err
		}
	}
	return toView(command), nil
}

// Create 新建项目自定义命令（项目成员）。
func (s *Service) Create(ctx context.Context, operator *model.User, projectID uint64, in CreateInput) (*View, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	normalized, err := s.normalizeInput(in, s.defaultTimeout, true)
	if err != nil {
		return nil, err
	}
	existing, err := s.commands.FindByProjectTitle(ctx, projectID, normalized.title)
	if err != nil && !isNotFound(err) {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if existing != nil {
		return nil, apperrors.Conflict("a command with the same title already exists in this project")
	}
	command := &model.Command{
		ProjectID:   projectID,
		Type:        normalized.typ,
		Domain:      normalized.domain,
		Title:       normalized.title,
		Detail:      normalized.detail,
		Language:    "shell",
		Content:     normalized.content,
		ParamsJSON:  normalized.paramsJSON,
		TimeoutSec:  normalized.timeout,
		Builtin:     false,
		CreatorID:   operator.ID,
		CreatorName: operatorName(operator),
	}
	if err := s.commands.Create(ctx, command); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create command failed", err)
	}
	return toView(command), nil
}

// Update 修改自定义命令：创建者或项目管理员。
func (s *Service) Update(ctx context.Context, operator *model.User, commandID uint64, in UpdateInput) (*View, error) {
	command, err := s.loadCommand(ctx, commandID)
	if err != nil {
		return nil, err
	}
	if err := s.requireWrite(ctx, operator, command); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Type) == "" {
		in.Type = command.Type
	}
	if strings.TrimSpace(in.Domain) == "" {
		in.Domain = command.Domain
	}
	if in.Params == nil {
		existing, parseErr := ParseParams(command.ParamsJSON)
		if parseErr == nil {
			in.Params = existing
		}
	}
	// PATCH 语义：省略的字段沿用原值。type/domain/params 原本就是这样处理的，
	// title/content 也必须一致，否则「只改描述」「只改超时」这类部分更新会被
	// 当成整包提交校验，直接以 "title is required" / "command content is required" 拒绝。
	//
	// 边界：detail 仍是整体替换（省略即清空）。IDL 里字段都是非 optional 的 string，
	// 请求层无法区分「没传」和「传了空串」，要支持「省略沿用、空串清空」得先把
	// UpdateCommandReq.detail 改成 proto3 optional。控制台编辑弹窗提交的是整包，
	// 清空描述因此仍然可用；只有直接调 API 的部分更新会清掉 detail。
	if strings.TrimSpace(in.Title) == "" {
		in.Title = command.Title
	}
	if strings.TrimSpace(in.Content) == "" {
		in.Content = command.Content
	}
	normalized, err := s.normalizeInput(CreateInput{
		Type: in.Type, Domain: in.Domain, Title: in.Title, Detail: in.Detail,
		Content: in.Content, Params: in.Params, TimeoutSec: in.TimeoutSec,
	}, command.TimeoutSec, false)
	if err != nil {
		return nil, err
	}
	if normalized.title != command.Title {
		existing, err := s.commands.FindByProjectTitle(ctx, command.ProjectID, normalized.title)
		if err != nil && !isNotFound(err) {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
		}
		if existing != nil {
			return nil, apperrors.Conflict("a command with the same title already exists in this project")
		}
	}
	if err := s.commands.Update(ctx, command.ID, map[string]any{
		"type":        normalized.typ,
		"domain":      normalized.domain,
		"title":       normalized.title,
		"detail":      normalized.detail,
		"content":     normalized.content,
		"params":      normalized.paramsJSON,
		"timeout_sec": normalized.timeout,
		"language":    "shell",
	}); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "update command failed", err)
	}
	updated, err := s.commands.GetByID(ctx, command.ID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return toView(updated), nil
}

// Delete 删除自定义命令：创建者或项目管理员。
func (s *Service) Delete(ctx context.Context, operator *model.User, commandID uint64) error {
	command, err := s.loadCommand(ctx, commandID)
	if err != nil {
		return err
	}
	if err := s.requireWrite(ctx, operator, command); err != nil {
		return err
	}
	if err := s.commands.Delete(ctx, command.ID); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "delete command failed", err)
	}
	return nil
}

// Run 渲染命令并下发到一批节点，返回每个节点的动作记录。
func (s *Service) Run(ctx context.Context, operator *model.User, projectID, commandID uint64,
	agentIDs []uint64, values map[string]string,
) ([]*ActionView, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	role, err := s.projects.AccessRole(ctx, operator, projectID)
	if err != nil {
		return nil, err
	}
	command, err := s.loadCommand(ctx, commandID)
	if err != nil {
		return nil, err
	}
	if command.ProjectID != 0 && command.ProjectID != projectID {
		return nil, apperrors.NotFound("command not found")
	}
	params, err := ParseParams(command.ParamsJSON)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "command params are corrupted", err)
	}
	commandLine, err := Render(command.Content, params, values)
	if err != nil {
		return nil, apperrors.BadRequest(err.Error())
	}
	agentIDs = dedupeIDs(agentIDs)
	if len(agentIDs) == 0 {
		return nil, apperrors.BadRequest("agent_ids is required")
	}
	if len(agentIDs) > maxAgentsPerRun {
		return nil, apperrors.BadRequest(fmt.Sprintf("at most %d agents per run", maxAgentsPerRun))
	}
	byID, err := s.agents.GetByIDs(ctx, agentIDs)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	agents := make([]*model.Agent, 0, len(agentIDs))
	for _, agentID := range agentIDs {
		agent, ok := byID[agentID]
		if !ok {
			return nil, apperrors.NotFound(fmt.Sprintf("agent %d not found", agentID))
		}
		if agent.Status != model.AgentStatusAllowed {
			return nil, apperrors.BadRequest(fmt.Sprintf("agent %d is blocked", agentID))
		}
		// 节点能力门禁（issue #62）：老版本 agent 不领取 command-tasks，
		// 下发只会产生「必然超时」的 pending 记录——在创建前显式拒绝，
		// 错误信息带版本要求，控制台直接可读（不再静默等到超时）。
		if !agentSupportsCommandTasks(agent.AgentVersion) {
			return nil, apperrors.BadRequest(fmt.Sprintf(
				"节点 agent 版本 %s 过低（agent %d, %s），命令通道需 ≥ %s：该版本 agent 不领取命令任务，请先升级节点 agent",
				agent.AgentVersion, agent.ID, agent.Hostname, minCommandTaskAgentVersion))
		}
		// 数据范围：普通用户只能操作自己项目内的节点；跨项目仅超级管理员。
		if !operator.IsSuperAdmin && agent.ProjectID != projectID {
			return nil, apperrors.Forbidden(fmt.Sprintf("agent %d does not belong to this project", agentID))
		}
		// 与旧 sysdiagnose 对齐：配置了主备负责人时，仅负责人/项目管理员可操作；
		// 未配置负责人时，项目成员均可操作。
		if role != projectsvc.GlobalRole && role != model.ProjectRoleAdmin &&
			(agent.Maintainer != "" || agent.MaintainerBak != "") &&
			!matchesMaintainer(agent.Maintainer, operator.Username) &&
			!matchesMaintainer(agent.MaintainerBak, operator.Username) {
			return nil, apperrors.Forbidden(fmt.Sprintf("no permission for agent %d", agentID))
		}
		agents = append(agents, agent)
	}
	paramsJSON, err := json.Marshal(values)
	if err != nil {
		return nil, apperrors.BadRequest("invalid params")
	}
	batchID, err := newBatchID()
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "generate batch id failed", err)
	}
	now := time.Now().UTC()
	// 内置命令的多行内容按行拆成多条 action（issue #60）：特权面白名单
	// 一条命令只能是单条 argv 形态，多段输出（如 系统概览 = uptime/free/df）
	// 必须逐行下发；自定义命令保持整串（可能是多行脚本，非特权面 sh -c 执行）。
	segments := []string{commandLine}
	if command.Builtin {
		segments = splitCommandSegments(commandLine)
	}
	actions := make([]*model.CommandAction, 0, len(agents)*len(segments))
	for _, agent := range agents {
		for _, segment := range segments {
			actions = append(actions, &model.CommandAction{
				BatchID:       batchID,
				ProjectID:     projectID,
				CommandID:     command.ID,
				CommandTitle:  command.Title,
				OperatorID:    operator.ID,
				OperatorName:  operatorName(operator),
				AgentID:       agent.ID,
				AgentHostname: agent.Hostname,
				AgentIP:       agent.IP,
				// 稳定资源标识快照（issue #6）：任务/证据随 uuid 引用，不随 IP 漂移。
				AgentResourceID: agent.AgentUUID,
				ParamsJSON:      string(paramsJSON),
				CommandLine:     segment,
				Status:          model.CommandActionPending,
				TimeoutSec:      command.TimeoutSec,
				CreatedAt:       now,
				UpdatedAt:       now,
			})
		}
	}
	if err := s.actions.CreateBatch(ctx, actions); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create command actions failed", err)
	}
	views := make([]*ActionView, 0, len(actions))
	for _, action := range actions {
		views = append(views, toActionView(action, false))
	}
	return views, nil
}

// CleanupInput 历史清理条件；Before 为空表示不限时间。
type CleanupInput struct {
	Before   *time.Time
	Statuses []string
	DryRun   bool
}

// CleanupResult 清理结果：Matched 是命中数，Deleted 是实际删除数（dry-run 恒为 0）。
type CleanupResult struct {
	Matched  int64    `json:"matched"`
	Deleted  int64    `json:"deleted"`
	DryRun   bool     `json:"dry_run"`
	Statuses []string `json:"statuses"`
}

// Cleanup 归档清理执行记录：只删终态（success/failed/timeout），在途记录不受影响。
// 需要项目管理员或超级管理员；DryRun 只统计不删除。
func (s *Service) Cleanup(ctx context.Context, operator *model.User, projectID uint64,
	in CleanupInput,
) (*CleanupResult, error) {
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
	statuses, err := normalizeCleanupStatuses(in.Statuses, dao.TerminalActionStatuses)
	if err != nil {
		return nil, err
	}
	filter := dao.ActionCleanupFilter{ProjectID: projectID, Statuses: statuses, Before: in.Before}
	matched, err := s.actions.CountTerminal(ctx, filter)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "count command actions failed", err)
	}
	result := &CleanupResult{Matched: matched, DryRun: in.DryRun, Statuses: statuses}
	if in.DryRun || matched == 0 {
		return result, nil
	}
	deleted, err := s.actions.DeleteTerminal(ctx, filter)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "delete command actions failed", err)
	}
	result.Deleted = deleted
	return result, nil
}

// normalizeCleanupStatuses 校验清理状态集合：缺省用全部终态；
// 传了非终态（pending/running）直接拒绝，避免误删在途记录。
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
				"status %q cannot be cleaned; only finished records are allowed", raw))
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

// ListActions 分页查询项目的执行历史；列表不返回输出正文。
func (s *Service) ListActions(ctx context.Context, operator *model.User, projectID uint64,
	filter ActionFilter,
) ([]*ActionView, int64, int, int, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, 0, 0, 0, err
	}
	if filter.Status != "" && !validActionStatus(filter.Status) {
		return nil, 0, 0, 0, apperrors.BadRequest("invalid status filter")
	}
	page, pageSize := paging.Normalize(filter.Page, filter.PageSize, defaultPageSize, maxPageSize)
	s.reap(ctx)
	actions, total, err := s.actions.List(ctx, dao.ActionListFilter{
		ProjectID: projectID,
		Status:    filter.Status,
		CommandID: filter.CommandID,
		AgentID:   filter.AgentID,
		BatchID:   strings.TrimSpace(filter.BatchID),
		Keyword:   strings.TrimSpace(filter.Keyword),
		Page:      page,
		PageSize:  pageSize,
	})
	if err != nil {
		return nil, 0, page, pageSize, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	views := make([]*ActionView, 0, len(actions))
	for _, action := range actions {
		views = append(views, toActionView(action, false))
	}
	return views, total, page, pageSize, nil
}

// GetAction 查询单条执行记录（含输出正文）。
func (s *Service) GetAction(ctx context.Context, operator *model.User, actionID uint64) (*ActionView, error) {
	return s.GetActionView(ctx, operator, actionID, false)
}

// GetActionView 复用同一授权路径，metadataOnly 用于不传递命令正文的状态轮询。
func (s *Service) GetActionView(ctx context.Context, operator *model.User, actionID uint64, metadataOnly bool) (*ActionView, error) {
	bound, err := authsvc.ReadProject(ctx, authsvc.ScopeCommandStatus)
	if err != nil {
		return nil, err
	}
	if bound != 0 && !metadataOnly {
		return nil, apperrors.Forbidden("commands:status requires metadata_only=true")
	}
	if bound == 0 {
		s.reap(ctx)
	}
	load := s.actions.GetByID
	if metadataOnly {
		load = s.actions.GetMetadataByID
	}
	action, err := load(ctx, actionID)
	if err != nil {
		if isNotFound(err) {
			return nil, apperrors.NotFound("command action not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if _, err := s.projects.Get(ctx, operator, action.ProjectID); err != nil {
		return nil, err
	}
	return toActionView(action, true), nil
}

// PullAgentTasks 供 agent 原子租用本节点的 pending 命令。
func (s *Service) PullAgentTasks(ctx context.Context, agentID uint64, limit int) ([]*AgentTask, error) {
	if limit <= 0 || limit > maxPullBatch {
		limit = 5
	}
	agent, err := s.agents.GetByID(ctx, agentID)
	if err != nil {
		if isNotFound(err) {
			return nil, apperrors.NotFound("agent not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if agent.Status != model.AgentStatusAllowed {
		return nil, apperrors.Forbidden("agent is blocked")
	}
	s.reap(ctx)
	leased, err := s.actions.Lease(ctx, agentID, limit, time.Now().UTC())
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "lease command actions failed", err)
	}
	tasks := make([]*AgentTask, 0, len(leased))
	for _, action := range leased {
		tasks = append(tasks, &AgentTask{
			ActionID:    action.ID,
			BatchID:     action.BatchID,
			Title:       action.CommandTitle,
			CommandLine: action.CommandLine,
			TimeoutSec:  action.TimeoutSec,
		})
	}
	return tasks, nil
}

// deniedByLocalPolicyMessage 是 agent 回执 denied 但没带原因时的兜底文案，
// 与 manage-agent 的 "DENIED_BY_LOCAL_POLICY: ..." 前缀保持同一口径（前端据此译中文）。
const deniedByLocalPolicyMessage = "DENIED_BY_LOCAL_POLICY: agent rejected the command before execution"

// ReportAgentTask 写入 agent 回传的执行结果；重复回传按幂等成功处理。
func (s *Service) ReportAgentTask(ctx context.Context, agentID, actionID uint64, in ReportInput) error {
	agent, err := s.agents.GetByID(ctx, agentID)
	if err != nil {
		if isNotFound(err) {
			return apperrors.NotFound("agent not found")
		}
		return apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if agent.Status != model.AgentStatusAllowed {
		return apperrors.Forbidden("agent is blocked")
	}
	status := strings.ToLower(strings.TrimSpace(in.Status))
	switch status {
	case model.CommandActionSuccess, model.CommandActionFailed, model.CommandActionTimeout:
	case model.CommandActionDenied:
		// agent 本地策略/特权面白名单拒绝执行（manage-agent#29）。节点没跑命令、
		// 没有副作用，语义上属「执行了但没成」之外的第三类：落 failed 但保留
		// DENIED_BY_* 原因。此前这里直接 400，回执被 agent 无限重发、控制面
		// 租约到期后落 unknown，于是控制台谎报「节点可能已执行成功」。
		status = model.CommandActionFailed
		if strings.TrimSpace(in.Error) == "" {
			in.Error = deniedByLocalPolicyMessage
		}
		if in.ExitCode == 0 {
			// 没执行就没有退出码；-1 与「执行失败但退出码为 0」区分开。
			in.ExitCode = -1
		}
	default:
		return apperrors.BadRequest("status must be success, failed, timeout or denied")
	}
	if status == model.CommandActionSuccess && in.ExitCode != 0 {
		status = model.CommandActionFailed
		if strings.TrimSpace(in.Error) == "" {
			in.Error = fmt.Sprintf("command exited with code %d", in.ExitCode)
		}
	}
	output, truncated := truncateText(in.Output, s.maxOutput)
	if truncated {
		output += "\n...[output truncated]"
	}
	message := truncateString(strings.TrimSpace(in.Error), 4096)
	now := time.Now().UTC()
	startedAt := unixOr(in.StartedAt, now)
	finishedAt := unixOr(in.FinishedAt, now)
	if finishedAt.Before(startedAt) {
		finishedAt = startedAt
	}
	_, err = s.actions.MarkResult(ctx, agentID, actionID, map[string]any{
		"status":           status,
		"exit_code":        in.ExitCode,
		"output":           output,
		"output_truncated": truncated,
		"error":            message,
		"started_at":       startedAt,
		"finished_at":      finishedAt,
		"updated_at":       now,
	})
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "save command result failed", err)
	}
	return nil
}

// requireWrite 校验命令可写：内置命令不可改；创建者或项目管理员可改。
func (s *Service) requireWrite(ctx context.Context, operator *model.User, command *model.Command) error {
	if command.Builtin || command.ProjectID == 0 {
		return apperrors.Forbidden("builtin commands are read-only")
	}
	if operator != nil && command.CreatorID == operator.ID {
		return nil
	}
	role, err := s.projects.AccessRole(ctx, operator, command.ProjectID)
	if err != nil {
		return err
	}
	if role == projectsvc.GlobalRole || role == model.ProjectRoleAdmin {
		return nil
	}
	return apperrors.Forbidden("only the creator or a project admin can modify this command")
}

func (s *Service) loadCommand(ctx context.Context, commandID uint64) (*model.Command, error) {
	command, err := s.commands.GetByID(ctx, commandID)
	if err != nil {
		if isNotFound(err) {
			return nil, apperrors.NotFound("command not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return command, nil
}

type normalizedInput struct {
	typ        string
	domain     string
	title      string
	detail     string
	content    string
	paramsJSON string
	timeout    int
}

func (s *Service) normalizeInput(in CreateInput, fallbackTimeout int, useDefaultTimeout bool) (*normalizedInput, error) {
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return nil, apperrors.BadRequest("title is required")
	}
	if len([]rune(title)) > 128 {
		return nil, apperrors.BadRequest("title is too long")
	}
	typ := strings.TrimSpace(in.Type)
	if typ == "" {
		typ = "custom"
	}
	if len(typ) > 64 {
		return nil, apperrors.BadRequest("type is too long")
	}
	domain := strings.TrimSpace(in.Domain)
	if domain == "" {
		domain = "自定义"
	}
	if len(domain) > 64 {
		return nil, apperrors.BadRequest("domain is too long")
	}
	detail := strings.TrimSpace(in.Detail)
	if len([]rune(detail)) > 512 {
		return nil, apperrors.BadRequest("detail is too long")
	}
	content := strings.TrimSpace(in.Content)
	if err := ValidateContent(content, in.Params); err != nil {
		return nil, apperrors.BadRequest(err.Error())
	}
	if err := ValidateParams(in.Params); err != nil {
		return nil, apperrors.BadRequest(err.Error())
	}
	paramsJSON, err := MarshalParams(in.Params)
	if err != nil {
		return nil, apperrors.BadRequest("invalid params")
	}
	timeout := in.TimeoutSec
	if timeout <= 0 {
		if useDefaultTimeout {
			timeout = s.defaultTimeout
		} else {
			timeout = fallbackTimeout
		}
	}
	if timeout <= 0 {
		timeout = s.defaultTimeout
	}
	if timeout > s.maxTimeout {
		return nil, apperrors.BadRequest(fmt.Sprintf("timeout_sec must be <= %d", s.maxTimeout))
	}
	return &normalizedInput{
		typ: typ, domain: domain, title: title, detail: detail, content: content,
		paramsJSON: paramsJSON, timeout: timeout,
	}, nil
}

// reapMinInterval 节流收割频率：收割此前在每次 agent 拉取和列表渲染时同步执行，
// 扫描次数随节点数放大；配合 (status, created_at)/(status, leased_at) 索引
// 与 bootstrap 的后台 reaper，至多每 30s 收一次即可保证超时语义。
const reapMinInterval = 30 * time.Second

var lastCommandReap atomic.Int64 // unix 秒

// reap 清理等待过久 / 执行超时的记录；失败不影响主流程。
func (s *Service) reap(ctx context.Context) {
	now := time.Now().Unix()
	last := lastCommandReap.Load()
	if now-last < int64(reapMinInterval/time.Second) {
		return
	}
	if !lastCommandReap.CompareAndSwap(last, now) {
		return
	}
	_, _ = s.actions.ReapExpired(ctx, time.Now().UTC(), s.pendingTTL, reportGrace)
}

// RunReaper 周期收割兜底：请求路径的节流收割之外，保证低流量部署下
// 超时记录也会被及时清理。随 ctx 退出。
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

// ReapNow 绕过节流立即收割一次（测试与运维工具使用）。
func (s *Service) ReapNow(ctx context.Context) {
	lastCommandReap.Store(time.Now().Unix())
	_, _ = s.actions.ReapExpired(ctx, time.Now().UTC(), s.pendingTTL, reportGrace)
}

// TerminateAgentActions 在节点被删除时收尾它的在途命令记录，
// 避免这批记录在控制台挂着「等待执行 / 执行中」直到租约到期，
// 原因还被写成「节点可能离线」（实际节点已不存在）。
func (s *Service) TerminateAgentActions(ctx context.Context, agentID uint64) error {
	if _, err := s.actions.FinalizeAgentActions(ctx, agentID, time.Now().UTC()); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "finalize agent actions failed", err)
	}
	return nil
}

func toView(command *model.Command) *View {
	params, _ := ParseParams(command.ParamsJSON)
	return &View{
		ID:          command.ID,
		ProjectID:   command.ProjectID,
		Type:        command.Type,
		Domain:      command.Domain,
		Title:       command.Title,
		Detail:      command.Detail,
		Language:    command.Language,
		Content:     command.Content,
		Params:      params,
		TimeoutSec:  command.TimeoutSec,
		Builtin:     command.Builtin,
		CreatorID:   command.CreatorID,
		CreatorName: command.CreatorName,
		CreatedAt:   command.CreatedAt,
		UpdatedAt:   command.UpdatedAt,
	}
}

func toActionView(action *model.CommandAction, withOutput bool) *ActionView {
	params := make(map[string]string)
	if raw := strings.TrimSpace(action.ParamsJSON); raw != "" {
		_ = json.Unmarshal([]byte(raw), &params)
	}
	view := &ActionView{
		ID:              action.ID,
		BatchID:         action.BatchID,
		ProjectID:       action.ProjectID,
		CommandID:       action.CommandID,
		CommandTitle:    action.CommandTitle,
		OperatorID:      action.OperatorID,
		OperatorName:    action.OperatorName,
		AgentID:         action.AgentID,
		AgentHostname:   action.AgentHostname,
		AgentIP:         action.AgentIP,
		AgentResourceID: action.AgentResourceID,
		Params:          params,
		CommandLine:     action.CommandLine,
		Status:          action.Status,
		ExitCode:        action.ExitCode,
		OutputTruncated: action.OutputTruncated,
		Error:           action.Error,
		TimeoutSec:      action.TimeoutSec,
		LeasedAt:        action.LeasedAt,
		StartedAt:       action.StartedAt,
		FinishedAt:      action.FinishedAt,
		CreatedAt:       action.CreatedAt,
	}
	if withOutput {
		view.Output = action.Output
	}
	return view
}

func validActionStatus(status string) bool {
	switch status {
	case model.CommandActionPending, model.CommandActionRunning, model.CommandActionSuccess,
		model.CommandActionFailed, model.CommandActionTimeout, model.CommandActionUnknown:
		return true
	default:
		return false
	}
}

func operatorName(operator *model.User) string {
	if operator == nil {
		return ""
	}
	if name := strings.TrimSpace(operator.DisplayName); name != "" {
		return name
	}
	return operator.Username
}

func newBatchID() (string, error) {
	return uidgen.RandomHexE(8)
}

func dedupeIDs(values []uint64) []uint64 {
	return slicex.Unique(slicex.Filter(values, func(v uint64) bool { return v != 0 }))
}

// truncateText 收敛 oekit stringx 单源（字节预算：命令输出落库上限）。
func truncateText(text string, limit int64) (string, bool) {
	if limit <= 0 {
		return text, false
	}
	return stringx.TruncBytes(text, int(limit))
}

// truncateString 收敛 oekit stringx 单源（错误消息列宽）。
func truncateString(text string, limit int) string {
	out, _ := stringx.TruncBytes(text, limit)
	return out
}

func unixOr(value int64, fallback time.Time) time.Time {
	if value <= 0 {
		return fallback
	}
	return time.Unix(value, 0).UTC()
}

func isNotFound(err error) bool {
	return errors.Is(err, gorm.ErrRecordNotFound)
}

// matchesMaintainer 判断用户名是否在逗号/分号/空白分隔的负责人列表中。
func matchesMaintainer(list, username string) bool {
	username = strings.TrimSpace(username)
	if username == "" {
		return false
	}
	for _, item := range strings.FieldsFunc(list, func(r rune) bool {
		return r == ',' || r == '，' || r == ';' || r == '；' || r == ' ' || r == '\t' || r == '\n'
	}) {
		if item == username {
			return true
		}
	}
	return false
}

// ParseProjectID 解析路径中的项目 ID（语义单源 ids.ParseProject；gen handler 引用面保留）。
func ParseProjectID(raw string) (uint64, error) {
	return ids.ParseProject(raw)
}

// ParseCommandID 解析路径中的命令 ID。
func ParseCommandID(raw string) (uint64, error) {
	id, err := ids.Parse(raw)
	if err != nil {
		return 0, apperrors.BadRequest("command_id must be a positive integer")
	}
	return id, nil
}

// ParseActionID 解析路径中的执行记录 ID。
func ParseActionID(raw string) (uint64, error) {
	id, err := ids.Parse(raw)
	if err != nil {
		return 0, apperrors.BadRequest("action_id must be a positive integer")
	}
	return id, nil
}

// ParseAgentID 解析路径中的节点 ID。
func ParseAgentID(raw string) (uint64, error) {
	id, err := ids.Parse(raw)
	if err != nil {
		return 0, apperrors.BadRequest("agent_id must be a positive integer")
	}
	return id, nil
}

// PreviewResult 预览结果：渲染后的命令行 + 特权面（host_root）可执行性
// 预检（issue #60 判据 3：下发前告知「该命令在特权面不可执行」）。
type PreviewResult struct {
	CommandLine string
	TimeoutSec  int
	// HostRootCompatible 该命令是否通过特权面硬闸预检（元字符/换行）。
	// 只代表不触碰硬闸；命中节点白名单仍由 agent 执行时裁决。
	HostRootCompatible bool
	// HostRootNote 给控制台的预检说明（通过与不通过都给）。
	HostRootNote string
}

// Preview 渲染命令但不创建执行记录，供控制台在发送前确认最终命令行，
// 并附带特权面可执行性预检。
func (s *Service) Preview(ctx context.Context, operator *model.User, projectID, commandID uint64,
	values map[string]string,
) (PreviewResult, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return PreviewResult{}, err
	}
	command, err := s.loadCommand(ctx, commandID)
	if err != nil {
		return PreviewResult{}, err
	}
	if command.ProjectID != 0 && command.ProjectID != projectID {
		return PreviewResult{}, apperrors.NotFound("command not found")
	}
	params, err := ParseParams(command.ParamsJSON)
	if err != nil {
		return PreviewResult{}, apperrors.Wrap(apperrors.CodeInternalError, "command params are corrupted", err)
	}
	commandLine, err := Render(command.Content, params, values)
	if err != nil {
		return PreviewResult{}, apperrors.BadRequest(err.Error())
	}
	compatible, note := HostRootCheck(commandLine, command.Builtin)
	return PreviewResult{
		CommandLine:        commandLine,
		TimeoutSec:         command.TimeoutSec,
		HostRootCompatible: compatible,
		HostRootNote:       note,
	}, nil
}
