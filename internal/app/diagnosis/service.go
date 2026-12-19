// Package diagnosis 实现远程内核诊断任务的控制面（issue #9）：
//
//   - 白名单模板下发（禁止任意 BPF/shell）、时长上限、目标校验、审批与审计；
//   - 复用统一 Task Domain 的租约与对账语义：取消/租约超时 ⇒ 节点侧探针
//     必须卸载，重连对账（Pull 派发卸载指令 + probe_unload 回传）确认；
//   - 小型结构化证据内联回传（有字节上限），大型制品（火焰图）走既有
//     artifact 分片上传通道，结果只携带 artifact_ref + sha256 + TTL。
//
// 节点侧执行（探针挂载/卸载）由 manage-agent 实现（manage-agent#1）；
// 本包只做意图编排、状态收敛与证据/制品登记。
package diagnosis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/app/approval"
	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/app/task"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

	"github.com/oekit/pkg/stringx"
)

const (
	maxListLimit   = 100
	maxPullBatch   = 5
	defaultTimeout = 600 * time.Second
	// reapGrace 租约宽限基数；实际宽限 = duration + cfg.LeaseGraceSec。
	reapGrace = 120 * time.Second
	// reapMinInterval 收割节流（每次 agent Pull 触发，配合后台 reaper）。
	reapMinInterval = 30 * time.Second

	// maxSummaryBytes 摘要列宽（ops 域同源约束）。
	maxMessageBytes = 500
)

var lastReap atomic.Int64

// Template 是诊断模板白名单条目：节点侧按模板名挂载预置探针，控制面
// 只透传参数，不透传任何可执行内容。
type Template struct {
	Name string
	// Description 控制台/AI 工具目录展示用一句话说明。
	Description string
	// RiskLevel 风险级别（low/medium/high）；high 需要超级管理员审批。
	RiskLevel string
	// RequiredCapability 节点侧执行所需能力（关联 manage-agent#6 能力上报）；
	// Pull 响应透传给节点，节点按自身能力本地把关。
	RequiredCapability string
	// DefaultDurationSec / MaxDurationSec 覆盖全局缺省（0 = 用全局配置）。
	DefaultDurationSec int
	MaxDurationSec     int
	// ProducesArtifact 该模板典型产出大型制品（火焰图/profile）。
	ProducesArtifact bool
}

// templates 白名单注册表：新增模板必须同时给出风险级别与能力要求。
var templates = map[string]Template{
	model.DiagnosisTemplateCPUProfile: {
		Name: model.DiagnosisTemplateCPUProfile,
		Description: "On-CPU 采样并产出火焰图制品：定位用户态/内核态 CPU 热点，" +
			"典型用途为 60s 定向 profiling",
		RiskLevel:          model.DiagnosisRiskMedium,
		RequiredCapability: "ebpf.oncpu",
		ProducesArtifact:   true,
	},
	model.DiagnosisTemplateSchedOffCPU: {
		Name: model.DiagnosisTemplateSchedOffCPU,
		Description: "Off-CPU（调度延迟）阻塞栈分析：定位锁等待/IO 等待/" +
			"调度延迟等阻塞来源",
		RiskLevel:          model.DiagnosisRiskMedium,
		RequiredCapability: "ebpf.offcpu",
	},
	model.DiagnosisTemplateBlockIOSlow: {
		Name: model.DiagnosisTemplateBlockIOSlow,
		Description: "慢 IO / 块设备延迟专项追踪：定位慢盘、脏页回压与" +
			"异常 IO 模式",
		RiskLevel:          model.DiagnosisRiskMedium,
		RequiredCapability: "ebpf.blockio",
	},
	model.DiagnosisTemplateNetPath: {
		Name: model.DiagnosisTemplateNetPath,
		Description: "网络路径丢包/重传专项追踪：定位网卡、队列、conntrack " +
			"与套接字层的丢包点（touch 网络栈，风险较高）",
		RiskLevel:          model.DiagnosisRiskHigh,
		RequiredCapability: "ebpf.net",
	},
}

// Templates 返回白名单快照（控制台与 AI 业务工具目录共用）。
func Templates() []Template {
	out := make([]Template, 0, len(templates))
	for _, name := range []string{
		model.DiagnosisTemplateCPUProfile, model.DiagnosisTemplateSchedOffCPU,
		model.DiagnosisTemplateBlockIOSlow, model.DiagnosisTemplateNetPath,
	} {
		out = append(out, templates[name])
	}
	return out
}

// Service 远程诊断任务控制面。
type Service struct {
	tasks     *dao.DiagnosisRepository
	agents    *dao.AgentRepository
	inventory *dao.InventoryRepository
	projects  *projectsvc.Service
	audit     *auditsvc.Service

	// NodeStateQuerier 节点侧状态查询钩子（统一对账框架 diagnosis 域实现）。
	// nil = 只读控制面库（迟到回执/卸载确认检查）；manage-agent#3 Outbox
	// 落地后接入真实节点查询。
	NodeStateQuerier NodeStateQuerier
}

// NodeStateQuerier 查询节点侧某诊断任务的真实状态（探针仍在采样/已停止）。
type NodeStateQuerier func(ctx context.Context, agentID, taskID uint64) (task.NodeState, error)

func NewService() *Service {
	return &Service{
		tasks:     dao.NewDiagnosisRepository(),
		agents:    dao.NewAgentRepository(),
		inventory: dao.NewInventoryRepository(),
		projects:  projectsvc.NewService(),
		audit:     auditsvc.NewService(),
	}
}

// View 诊断任务视图（控制台/AI 工具消费）。
type View struct {
	ID        uint64 `json:"id"`
	ProjectID uint64 `json:"project_id"`
	AgentID   uint64 `json:"agent_id"`
	// ResourceID 稳定资源标识（agent uuid，issue #6 桥接点）。
	ResourceID string `json:"resource_id,omitempty"`
	Template   string `json:"template"`
	Status     string `json:"status"`
	// AttemptID 重试代次（节点按 task_id+attempt_id 幂等去重）。
	AttemptID int `json:"attempt_id,omitempty"`
	// RiskLevel / RequiredCapability 风险级别与所需节点能力。
	RiskLevel          string          `json:"risk_level,omitempty"`
	RequiredCapability string          `json:"required_capability,omitempty"`
	DurationSec        int             `json:"duration_sec"`
	Params             json.RawMessage `json:"params,omitempty"`
	Summary            string          `json:"summary"`
	Message            string          `json:"message,omitempty"`
	// Evidence 内联结构化证据（延迟分布摘要/Top 阻塞栈/异常事件列表）。
	Evidence json.RawMessage `json:"evidence,omitempty"`
	// Artifact 制品引用（火焰图/profile）：下载走既有 artifact 通道，
	// TTL 内保证可下载；不占命令 stdout 任何预算。
	Artifact        *ArtifactRef `json:"artifact,omitempty"`
	ActualRuntimeMs int64        `json:"actual_runtime_ms"`
	UnloadConfirmed bool         `json:"unload_confirmed"`
	UnloadedAt      *time.Time   `json:"unloaded_at,omitempty"`
	OperatorName    string       `json:"operator_name,omitempty"`
	ApprovedByName  string       `json:"approved_by_name,omitempty"`
	// CapabilityState 创建时能力门禁结论（issue #74 期望 2，model 的
	// DiagnosisCapability* 常量）：reported = 节点插件清单含 ebpf_sensor
	// （插件级聚合能力已上报；逐探针能力控制面不可见，由节点本地前置校验
	// 兜底）；unknown = 节点未上报插件清单（老版本 agent），能力未知、
	// 放行创建。空 = 模板无能力要求或历史行。
	CapabilityState string     `json:"capability_state,omitempty"`
	LeasedAt        *time.Time `json:"leased_at,omitempty"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

// ArtifactRef 诊断制品引用。
type ArtifactRef struct {
	ArtifactID uint64 `json:"artifact_id"`
	SHA256     string `json:"sha256"`
	Bytes      int64  `json:"bytes"`
	// TTLHours 距 finished_at 的下载保障窗口小时数。
	TTLHours int `json:"ttl_hours"`
	// DownloadPath 控制台下载路径（既有 artifact 权限校验生效）。
	DownloadPath string `json:"download_path"`
}

// CreateInput 创建入参。
type CreateInput struct {
	AgentID     uint64
	Template    string
	DurationSec int
	// Params 目标过滤与采样参数（pid/cgroup/container/iface/频率）；
	// 仅接受 JSON 对象，内容按模板白名单校验。
	Params json.RawMessage
	// Approved 布尔审批位（medium/low 模板的既有路径）：缺失时创建被拒绝
	// 并记审计（验收第 3 条）。高危模板不再接受布尔位——审批载体升级为
	// 一次性凭证（manage-service#48）。
	Approved bool
	// ApprovalToken 一次性审批凭证原文（GrantApproval 签发）：绑定
	// (action, 目标, 执行参数哈希, 过期) 且至多消费一次；携带时取代
	// Approved 布尔位（凭证即审批）。
	ApprovalToken string
}

// AgentTask 下发给节点的诊断任务。
type AgentTask struct {
	TaskID      uint64          `json:"task_id"`
	AttemptID   int             `json:"attempt_id"`
	Template    string          `json:"template"`
	Params      json.RawMessage `json:"params"`
	DurationSec int             `json:"duration_sec"`
	// RiskLevel / RequiredCapability 透传给节点本地策略与能力把关。
	RiskLevel          string `json:"risk_level"`
	RequiredCapability string `json:"required_capability"`
}

// UnloadDirective 卸载指令：取消/租约超时后，节点下次拉取时必须停止
// 采样并卸载对应探针，随后以 probe_unload 回传确认。
type UnloadDirective struct {
	TaskID   uint64 `json:"task_id"`
	Template string `json:"template"`
	Reason   string `json:"reason"` // canceled / lease_expired
}

// PullResult 节点拉取结果：新任务 + 待确认卸载的旧任务。
type PullResult struct {
	List    []*AgentTask       `json:"list"`
	Unloads []*UnloadDirective `json:"unload_directives"`
}

// Create 创建一次诊断任务。
//
// 校验顺序：登录 → 项目 → 角色权限 → 白名单模板 → 时长 → 目标节点 →
// 审批。任何一步失败都写审计（验收第 3 条：拒绝也要留痕）。
func (s *Service) Create(ctx context.Context, operator *model.User, projectID uint64,
	in CreateInput,
) (*View, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}

	// 审计详情：操作者/目标/模板/参数/时长/结果 全程留痕。
	auditDetail := func(result string) auditsvc.Entry {
		return s.auditEntry(operator, projectID, in, result, 0)
	}
	reject := func(err error) (*View, error) {
		entry := auditDetail("rejected: " + err.Error())
		entry.Status = 403
		s.audit.Record(ctx, entry)
		return nil, err
	}

	role, roleErr := s.requireProjectRole(ctx, operator, projectID)
	if roleErr != nil {
		return reject(roleErr)
	}
	tpl, agent, duration, capabilityState, verr := s.validateTarget(ctx, projectID, in)
	if verr != nil {
		return reject(verr)
	}
	// 高危超管校验先于凭证消费：拒绝不烧凭证（审批人与执行人都必须是超管）。
	if tpl.RiskLevel == model.DiagnosisRiskHigh && !operator.IsSuperAdmin {
		return reject(apperrors.Forbidden(
			"high-risk diagnosis template requires super admin approval"))
	}
	// 审批载体（manage-service#48）：高危模板必须一次性凭证（绑定执行参数
	// 哈希、至多消费一次——重放/换参数在消费处被拒）；布尔位只对
	// medium/low 生效，语义与旧行为一致。
	var cred *model.ApprovalCredential
	if token := strings.TrimSpace(in.ApprovalToken); token != "" {
		consumed, cerr := approval.Consume(ctx, approval.ConsumeInput{
			Token: token, Action: approval.ActionDiagnosisCreate,
			ProjectID: projectID, AgentID: in.AgentID, Template: tpl.Name,
			DurationSec: duration, Params: in.Params,
		})
		if cerr != nil {
			if approval.IsRejected(cerr) {
				return reject(apperrors.Forbidden(cerr.Error()))
			}
			return nil, apperrors.Wrap(apperrors.CodeDBError,
				"consume approval credential failed", cerr)
		}
		cred = consumed
	} else if tpl.RiskLevel == model.DiagnosisRiskHigh {
		approval.RejectedCounter(approval.ActionDiagnosisCreate,
			approval.ReasonMissing)
		return reject(apperrors.Forbidden(
			"high-risk diagnosis requires a one-time approval credential bound " +
				"to params hash; grant one via POST /api/v1/projects/{project_id}" +
				"/diagnosis-tasks/approvals"))
	} else if !in.Approved {
		return reject(apperrors.BadRequest(
			"diagnosis task requires explicit approval (approved=true or approval_token)"))
	}
	if role != projectsvc.GlobalRole && role != model.ProjectRoleAdmin {
		s.refundApproval(ctx, cred)
		return reject(apperrors.Forbidden("project admin required"))
	}
	if !operator.IsSuperAdmin && agent.ProjectID != projectID {
		s.refundApproval(ctx, cred)
		return reject(apperrors.Forbidden(
			fmt.Sprintf("agent %d does not belong to this project", in.AgentID)))
	}

	now := time.Now().UTC()
	// 凭证路径的审批人 = 签发凭证的人（与执行人解耦，审计如实回链）。
	approvedByID, approvedByName := operator.ID, operatorName(operator)
	if cred != nil {
		approvedByID, approvedByName = cred.GrantedByID, cred.GrantedByName
	}
	row := &model.DiagnosisTask{
		ProjectID: projectID, AgentID: in.AgentID,
		ResourceID: agent.AgentUUID, Template: in.Template,
		Status:      model.DiagnosisTaskPending,
		ParamsJSON:  normalizeParamsJSON(in.Params),
		DurationSec: duration, AttemptID: 1,
		RiskLevel:          tpl.RiskLevel,
		RequiredCapability: tpl.RequiredCapability,
		CapabilityState:    capabilityState,
		ApprovedByID:       approvedByID, ApprovedByName: approvedByName,
		OperatorID: operator.ID, OperatorName: operatorName(operator),
		Summary:   fmt.Sprintf("%s on agent %d for %ds", in.Template, in.AgentID, duration),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.tasks.Create(ctx, row); err != nil {
		// 任务未建成：补偿撤销消费（尽力而为；失败则凭证保持已消费，
		// fail closed——宁可重签也不放任重复执行）。
		s.refundApproval(ctx, cred)
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create diagnosis task failed", err)
	}
	if cred != nil {
		// 回链审批 → 执行（失败只丢回链，凭证消费与任务创建均已落库，
		// 语义已闭合；审计 detail 仍带 params_hash 可追）。
		_ = approval.BindTask(ctx, cred, row.ID)
	}
	if tpl.RiskLevel == model.DiagnosisRiskHigh {
		// 覆盖率度量（判据 3）：高危执行必经凭证，covered 恒 true；
		// 若未来有人放回布尔路径，该仪表会跌破 1 暴露回归。
		approval.RecordCoverage(approval.ActionDiagnosisCreate, cred != nil)
	}
	entry := auditDetail("accepted")
	entry.ResourceID = fmt.Sprintf("%d", row.ID)
	entry.Status = 200
	s.audit.Record(ctx, entry)
	return s.toView(ctx, row)
}

// refundApproval 凭证消费后、任务未创建成功的补偿（见 approval.Refund）。
func (s *Service) refundApproval(ctx context.Context, cred *model.ApprovalCredential) {
	if cred == nil {
		return
	}
	_ = approval.Refund(ctx, cred)
}

// GrantInput 审批凭证签发入参（与 Create 的目标/参数字段同构——签发与
// 执行校验同一套白名单，凭证绑定的参数即执行时会用的参数）。
type GrantInput struct {
	AgentID     uint64
	Template    string
	DurationSec int
	Params      json.RawMessage
}

// ApprovalGrant 是签发结果视图（token 原文只在签发响应出现一次）。
type ApprovalGrant struct {
	Token      string    `json:"token"`
	Action     string    `json:"action"`
	ParamsHash string    `json:"params_hash"`
	ExpiresAt  time.Time `json:"expires_at"`
	// 目标与风险回显（调用方核对「批的是什么」）。
	AgentID     uint64 `json:"agent_id"`
	Template    string `json:"template"`
	DurationSec int    `json:"duration_sec"`
	RiskLevel   string `json:"risk_level"`
}

// GrantApproval 签发一次性审批凭证（高危诊断的审批载体，manage-service#48）。
//
// 校验链与 Create 完全一致（登录 → 项目 → 角色 → 白名单模板 → 时长 →
// 目标节点 → 高危超管），通过后签发绑定 (action, 目标, 执行参数哈希,
// 过期) 的凭证；拒绝同样留痕（验收第 3 条）。
func (s *Service) GrantApproval(ctx context.Context, operator *model.User,
	projectID uint64, in GrantInput,
) (*ApprovalGrant, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	auditDetail := func(result string) auditsvc.Entry {
		entry := s.auditEntry(operator, projectID, CreateInput{
			AgentID: in.AgentID, Template: in.Template,
			DurationSec: in.DurationSec, Params: in.Params, Approved: true,
		}, result, 0)
		entry.Path = fmt.Sprintf("/api/v1/projects/%d/diagnosis-tasks/approvals",
			projectID)
		entry.SemanticAction = model.SemanticDiagnosisApprove
		return entry
	}
	reject := func(err error) (*ApprovalGrant, error) {
		entry := auditDetail("rejected: " + err.Error())
		entry.Status = 403
		s.audit.Record(ctx, entry)
		return nil, err
	}

	role, roleErr := s.requireProjectRole(ctx, operator, projectID)
	if roleErr != nil {
		return reject(roleErr)
	}
	create := CreateInput{
		AgentID: in.AgentID, Template: in.Template,
		DurationSec: in.DurationSec, Params: in.Params, Approved: true,
	}
	tpl, agent, duration, _, verr := s.validateTarget(ctx, projectID, create)
	if verr != nil {
		return reject(verr)
	}
	if tpl.RiskLevel == model.DiagnosisRiskHigh && !operator.IsSuperAdmin {
		return reject(apperrors.Forbidden(
			"high-risk diagnosis template requires super admin approval"))
	}
	if role != projectsvc.GlobalRole && role != model.ProjectRoleAdmin {
		return reject(apperrors.Forbidden("project admin required"))
	}
	if !operator.IsSuperAdmin && agent.ProjectID != projectID {
		return reject(apperrors.Forbidden(
			fmt.Sprintf("agent %d does not belong to this project", in.AgentID)))
	}
	cred, err := approval.Grant(ctx, approval.GrantInput{
		Action: approval.ActionDiagnosisCreate, ProjectID: projectID,
		AgentID: in.AgentID, Template: tpl.Name, DurationSec: duration,
		Params: in.Params, RiskLevel: tpl.RiskLevel,
		GrantedByID: operator.ID, GrantedByName: operatorName(operator),
	})
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError,
			"grant approval credential failed", err)
	}
	entry := auditDetail(fmt.Sprintf(
		"approved: one-time approval credential granted (params_hash=%s, expires_at=%s)",
		cred.ParamsHash, cred.ExpiresAt.Format(time.RFC3339)))
	entry.Status = 200
	s.audit.Record(ctx, entry)
	return &ApprovalGrant{
		Token: cred.Token, Action: cred.Action, ParamsHash: cred.ParamsHash,
		ExpiresAt: cred.ExpiresAt, AgentID: in.AgentID,
		Template: tpl.Name, DurationSec: duration, RiskLevel: tpl.RiskLevel,
	}, nil
}

// validateTarget 白名单模板、时长上限、参数形态、目标节点与能力门禁的
// 基础校验（人工入口 Create 与自动化入口 CreateSystem 共用；返回解析后的
// 模板、节点行、封顶后的时长与能力门禁结论，结论随任务行落库）。
// 目标节点归属校验在调用方完成（人工路径允许超管跨项目，自动化路径已在
// 共用校验内强校验同项目）。
func (s *Service) validateTarget(ctx context.Context, projectID uint64, in CreateInput,
) (*Template, *model.Agent, int, string, error) {
	in.Template = strings.ToLower(strings.TrimSpace(in.Template))
	in.Params = bytes.TrimSpace(in.Params)
	tplValue, valid := templates[in.Template]
	tpl := &tplValue
	if !valid {
		return nil, nil, 0, "", apperrors.BadRequest(fmt.Sprintf(
			"template %q is not in the diagnosis whitelist", in.Template))
	}
	duration := in.DurationSec
	if duration <= 0 {
		duration = tpl.DefaultDurationSec
	}
	if duration <= 0 {
		duration = s.cfg().DefaultDurationSec
	}
	maxDuration := tpl.MaxDurationSec
	if maxDuration <= 0 {
		maxDuration = s.cfg().MaxDurationSec
	}
	if maxDuration <= 0 {
		maxDuration = 600
	}
	if duration > maxDuration {
		return nil, nil, 0, "", apperrors.BadRequest(fmt.Sprintf(
			"duration_sec %d exceeds template max %d", duration, maxDuration))
	}
	if len(in.Params) == 0 {
		in.Params = json.RawMessage(`{}`)
	}
	if !isJSONObject(in.Params) {
		return nil, nil, 0, "", apperrors.BadRequest("params must be a JSON object")
	}
	if !json.Valid(in.Params) {
		return nil, nil, 0, "", apperrors.BadRequest("params must be valid JSON")
	}
	agent, err := s.agents.GetByID(ctx, in.AgentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, 0, "", apperrors.NotFound(fmt.Sprintf("agent %d not found", in.AgentID))
		}
		return nil, nil, 0, "", apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if agent.Status != model.AgentStatusAllowed {
		return nil, nil, 0, "", apperrors.BadRequest(fmt.Sprintf("agent %d is blocked", in.AgentID))
	}
	if !agent.AgentInstalled {
		return nil, nil, 0, "", apperrors.BadRequest(
			fmt.Sprintf("agent %d has no agent installed", in.AgentID))
	}
	if agent.ProjectID != projectID {
		return nil, nil, 0, "", apperrors.Forbidden(
			fmt.Sprintf("agent %d does not belong to this project", in.AgentID))
	}
	capabilityState, cerr := s.capabilityGate(ctx, agent.ID, tpl)
	if cerr != nil {
		return nil, nil, 0, "", cerr
	}
	return tpl, agent, duration, capabilityState, nil
}

// diagnosisCapabilityPlugins 节点侧 eBPF 诊断能力的承载插件名（manage-agent
// plugins/ebpf-sensor 清单 name: ebpf_sensor；历史上也出现过连字符形态）。
var diagnosisCapabilityPlugins = map[string]bool{
	"ebpf_sensor": true,
	"ebpf-sensor": true,
}

// capabilityGate 创建时能力门禁（issue #74 期望 2，服务端可得的近似语义）。
//
// 真相源边界（manage-agent 侧只读探查结论，本仓无法改 agent 上报形态）：
// 逐探针能力名（ebpf.oncpu / ebpf.offcpu / ebpf.blockio / ebpf.net）只在
// 节点本地 sensor 清单（plugins/ebpf-sensor/ebpf_sensor.yml
// capabilities.probes[].capability）与 localCapabilitySet 的内置退化表里，
// inventory 载荷只带插件级聚合声明（sdk.Capabilities，如 linux.ebpf.sensor），
// 不含逐探针名。因此控制面无法做逐能力精确判定，门禁按插件清单三态收敛：
//   - 清单含 ebpf_sensor → 放行，结论 reported（插件在 = 能力声明在；
//     精确把关由节点 required_capability 本地前置校验兜底，unsupported
//     时按 failed 回传，控制面可查）；
//   - 清单有插件但无 ebpf_sensor → 409 拒绝（节点确定不支持 eBPF 诊断，
//     不再制造永远 pending 的任务）；
//   - 无任何清单（老版本 agent 未上报）→ 放行，结论 unknown（能力未知，
//     视图/响应标注，由 pending 超时兜底收场）。
func (s *Service) capabilityGate(ctx context.Context, agentID uint64,
	tpl *Template,
) (string, error) {
	if strings.TrimSpace(tpl.RequiredCapability) == "" {
		return "", nil
	}
	plugins, err := s.inventory.ListPlugins(ctx, agentID)
	if err != nil {
		return "", apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if len(plugins) == 0 {
		return model.DiagnosisCapabilityUnknown, nil
	}
	for _, plugin := range plugins {
		if diagnosisCapabilityPlugins[strings.ToLower(strings.TrimSpace(plugin.Name))] {
			return model.DiagnosisCapabilityReported, nil
		}
	}
	return "", apperrors.Conflict(fmt.Sprintf(
		"节点不支持模板 %s（需要能力 %s，节点上报的插件清单不含 ebpf_sensor，无法执行 eBPF 诊断）",
		tpl.Name, tpl.RequiredCapability))
}

// CreateSystem 控制面自动化入口（告警 L1→L2 联动，issue #10）：
//
//   - 白名单模板、时长封顶、参数形态与目标节点校验与 Create 完全一致；
//   - 审批语义不同：调用方（告警引擎）必须已完成自身门控（规则显式
//     AutoDiagnose + 全局 ALERT_AUTODIAG_ENABLED），此处不再要求人工审批；
//   - 高危模板一律拒绝自动下发（net_path 等 touch 网络栈的探针必须
//     人工确认），拒绝留痕；
//   - 以系统身份（actor，如 "alert:rule-3"）写审计，projectID 强校验
//     （自动化不存在超管跨项目豁免）。
func (s *Service) CreateSystem(ctx context.Context, projectID uint64, in CreateInput,
	actor string,
) (*View, error) {
	auditDetail := func(result string) auditsvc.Entry {
		entry := s.auditEntry(&model.User{ID: 0, Username: actor}, projectID, in, result, 0)
		entry.Path = "/api/v1/alerts/auto-diagnosis"
		return entry
	}
	reject := func(err error) (*View, error) {
		entry := auditDetail("rejected: " + err.Error())
		entry.Status = 403
		s.audit.Record(ctx, entry)
		return nil, err
	}
	tpl, agent, duration, capabilityState, verr := s.validateTarget(ctx, projectID, in)
	if verr != nil {
		return reject(verr)
	}
	if tpl.RiskLevel == model.DiagnosisRiskHigh {
		return reject(apperrors.Forbidden(
			"high-risk diagnosis template cannot be dispatched automatically; manual approval required"))
	}
	if actor == "" {
		actor = "system"
	}
	now := time.Now().UTC()
	row := &model.DiagnosisTask{
		ProjectID: projectID, AgentID: in.AgentID,
		ResourceID: agent.AgentUUID, Template: in.Template,
		Status:      model.DiagnosisTaskPending,
		ParamsJSON:  normalizeParamsJSON(in.Params),
		DurationSec: duration, AttemptID: 1,
		RiskLevel:          tpl.RiskLevel,
		RequiredCapability: tpl.RequiredCapability,
		CapabilityState:    capabilityState,
		ApprovedByID:       0, ApprovedByName: actor,
		OperatorID: 0, OperatorName: actor,
		Summary:   fmt.Sprintf("%s on agent %d for %ds (auto)", in.Template, in.AgentID, duration),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.tasks.Create(ctx, row); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create diagnosis task failed", err)
	}
	entry := auditDetail("accepted")
	entry.ResourceID = fmt.Sprintf("%d", row.ID)
	entry.Status = 200
	s.audit.Record(ctx, entry)
	return s.toView(ctx, row)
}

// CancelSystem 控制面自动化入口的取消（告警人工 resolve 时联动取消在途
// 诊断任务，issue #10）：语义与 Cancel 一致——先停后结案，探针卸载由
// 节点下次拉取的卸载指令 + probe_unload 回传确认；以系统身份写审计。
func (s *Service) CancelSystem(ctx context.Context, taskID uint64, actor, reason string) error {
	row, err := s.loadTask(ctx, taskID)
	if err != nil {
		return err
	}
	if task.IsTerminal(NormalizeState(row.Status)) {
		return nil // 已终态：幂等吸收
	}
	if actor == "" {
		actor = "system"
	}
	now := time.Now().UTC()
	message := truncateMessage(reason)
	if message == "" {
		message = "关联告警被人工关闭：等待节点下次拉取确认探针卸载"
	}
	if err := s.tasks.CancelTask(ctx, taskID, message, now); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "cancel diagnosis task failed", err)
	}
	detail, _ := json.Marshal(map[string]any{
		"human":   fmt.Sprintf("auto-cancel diagnosis task %d by %s", taskID, actor),
		"task_id": taskID, "actor": actor, "reason": reason, "result": "canceled_by_alert_resolve",
	})
	s.audit.Record(ctx, auditsvc.Entry{
		UserID: 0, Username: actor, Action: model.AuditActionWrite,
		Method: "POST", Path: "/api/v1/alerts/auto-diagnosis/cancel",
		ModuleID: "diagnosis", ResourceType: "diagnosis_task",
		ResourceID: fmt.Sprintf("%d", taskID), Status: 200, Detail: string(detail),
		// issue #33：联动取消是告警引擎的系统动作，主体记服务标识。
		ActorType: model.ActorTypeSystem, ActorID: actor,
		SemanticAction: model.SemanticDiagnosisCancel,
	})
	return nil
}

// requireProjectRole 项目可见性与操作角色校验（诊断任务下发是写操作）。
func (s *Service) requireProjectRole(ctx context.Context, operator *model.User,
	projectID uint64,
) (string, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return "", err
	}
	return s.projects.AccessRole(ctx, operator, projectID)
}

// approvalCarrier 审批载体现状（审计 detail 与覆盖率度量同口径）。
func approvalCarrier(in CreateInput) string {
	if strings.TrimSpace(in.ApprovalToken) != "" {
		return "credential"
	}
	if in.Approved {
		return "boolean"
	}
	return "none"
}

// auditEntry 构造诊断任务审计条目（操作者/目标/模板/参数/时长/结果）。
// approval 记录审批载体（credential=一次性凭证 / boolean=布尔位 /
// none），与 manage-service#48 的覆盖率度量同口径。
func (s *Service) auditEntry(operator *model.User, projectID uint64, in CreateInput,
	result string, taskID uint64,
) auditsvc.Entry {
	detail, _ := json.Marshal(map[string]any{
		"human": fmt.Sprintf("diagnosis %s: template=%s agent=%d result=%s",
			operatorName(operator), in.Template, in.AgentID, result),
		"project_id": projectID, "agent_id": in.AgentID, "template": in.Template,
		"duration_sec": in.DurationSec, "params": in.Params,
		"approved": in.Approved, "approval": approvalCarrier(in),
		"result": result,
	})
	entry := auditsvc.Entry{
		UserID: operator.ID, Username: operatorName(operator), Action: model.AuditActionWrite,
		Method: "POST", Path: "/api/v1/projects/" + fmt.Sprint(projectID) + "/diagnosis-tasks",
		ModuleID: "diagnosis", ResourceType: "diagnosis_task",
		ResourceID: fmt.Sprintf("%d", taskID),
		Detail:     string(detail),
		// issue #33：业务语义动作 + 人机身份。人工入口 = user；自动化
		// 入口（CreateSystem）传入 system 用户，Record 按 UserID=0 归 system。
		SemanticAction: model.SemanticDiagnosisCreate,
	}
	if operator.ID > 0 {
		entry.ActorType = model.ActorTypeUser
		entry.ActorID = fmt.Sprintf("%d", operator.ID)
	} else {
		entry.ActorType = model.ActorTypeSystem
		entry.ActorID = operator.Username
	}
	return entry
}

// Get 单条详情（项目可见性）。
func (s *Service) Get(ctx context.Context, operator *model.User, taskID uint64) (*View, error) {
	row, err := s.loadTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	return s.toView(ctx, row)
}

// List 项目维度列表。
func (s *Service) List(ctx context.Context, operator *model.User, projectID uint64,
	page, pageSize int, status, template string, agentID uint64,
) ([]*View, int64, int, int, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, 0, 0, 0, err
	}
	page, pageSize = paging.Normalize(page, pageSize, 20, maxListLimit)
	rows, total, err := s.tasks.ListTasks(ctx, projectID, status, template, agentID,
		pageSize, (page-1)*pageSize)
	if err != nil {
		return nil, 0, page, pageSize, apperrors.Wrap(apperrors.CodeDBError,
			"list diagnosis tasks failed", err)
	}
	views := make([]*View, 0, len(rows))
	for _, row := range rows {
		view, err := s.toView(ctx, row)
		if err != nil {
			return nil, 0, page, pageSize, err
		}
		views = append(views, view)
	}
	return views, total, page, pageSize, nil
}

// Cancel 显式取消。canceled 只是「不再等待证据」；探针卸载由节点下次
// 拉取时的卸载指令驱动，probe_unload 回传后 UnloadConfirmed 落定——
// 这是「不会留下无限运行的探针」的闭环（unknown 任务同样适用）。
func (s *Service) Cancel(ctx context.Context, operator *model.User, taskID uint64) (*View, error) {
	row, err := s.loadTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	role, err := s.projects.AccessRole(ctx, operator, row.ProjectID)
	if err != nil {
		return nil, err
	}
	if role != projectsvc.GlobalRole && role != model.ProjectRoleAdmin {
		return nil, apperrors.Forbidden("project admin required")
	}
	if task.IsTerminal(NormalizeState(row.Status)) {
		return s.toView(ctx, row)
	}
	now := time.Now().UTC()
	message := "任务被取消：等待节点下次拉取确认探针卸载"
	if row.Status == model.DiagnosisTaskUnknown {
		message = "结果未知任务被人工取消：等待节点下次拉取确认探针卸载"
	}
	if err := s.tasks.CancelTask(ctx, taskID, message, now); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "cancel diagnosis task failed", err)
	}
	s.audit.Record(ctx, auditsvc.Entry{
		UserID: operator.ID, Username: operatorName(operator), Action: model.AuditActionWrite,
		Method: "POST", Path: fmt.Sprintf("/api/v1/diagnosis-tasks/%d/cancel", taskID),
		ModuleID: "diagnosis", ResourceType: "diagnosis_task",
		ResourceID: fmt.Sprintf("%d", taskID), Status: 200,
		Detail: fmt.Sprintf(`{"human":"cancel diagnosis task %d","template":%q,"agent_id":%d,"prev_status":%q}`,
			taskID, row.Template, row.AgentID, row.Status),
		ActorType: model.ActorTypeUser, ActorID: fmt.Sprintf("%d", operator.ID),
		SemanticAction: model.SemanticDiagnosisCancel,
	})
	return s.Get(ctx, operator, taskID)
}

// PullResultFor 节点拉取：领取 pending 任务 + 派发待卸载指令。
//
// 卸载指令覆盖 canceled / unknown 两类：取消的任务要停；租约超时落
// unknown 的任务探针可能还在采样，更要停。节点回传 probe_unload 后
// 控制面落 UnloadConfirmed（重连对账闭环）。
func (s *Service) Pull(ctx context.Context, agentID uint64, limit int) (*PullResult, error) {
	state, err := s.agents.AccessStateByID(ctx, agentID)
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
		limit = maxPullBatch
	}
	s.reap(ctx)
	now := time.Now().UTC()
	out := &PullResult{List: []*AgentTask{}, Unloads: []*UnloadDirective{}}
	// 卸载指令优先：先让节点清理历史探针，再领新任务。
	stale, err := s.tasks.ListByAgent(ctx, agentID, []string{
		model.DiagnosisTaskCanceled, model.DiagnosisTaskUnknown,
	}, 20)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list unload directives failed", err)
	}
	for _, row := range stale {
		reason := "canceled"
		if row.Status == model.DiagnosisTaskUnknown {
			reason = "lease_expired"
		}
		if row.UnloadConfirmed {
			// 已确认卸载的任务不再重复派发（幂等）。
			continue
		}
		out.Unloads = append(out.Unloads, &UnloadDirective{
			TaskID: row.ID, Template: row.Template, Reason: reason,
		})
	}
	pending, err := s.tasks.ListByAgent(ctx, agentID,
		[]string{model.DiagnosisTaskPending}, limit)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "lease diagnosis tasks failed", err)
	}
	for _, row := range pending {
		leased, err := s.tasks.Lease(ctx, row.ID, now)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "lease diagnosis task failed", err)
		}
		if !leased {
			continue // 并发领取/取消，跳过
		}
		out.List = append(out.List, &AgentTask{
			TaskID: row.ID, AttemptID: row.AttemptID, Template: row.Template,
			Params: rawJSONOrNil(row.ParamsJSON), DurationSec: row.DurationSec,
			RiskLevel: row.RiskLevel, RequiredCapability: row.RequiredCapability,
		})
	}
	return out, nil
}

// normalizeParamsJSON 规范化创建入参：空/非法 JSON 落库为 "{}"。
// 历史行可能存了空串（创建时未带 params），Pull/toView 时由 rawJSONOrNil 兜底。
func normalizeParamsJSON(raw json.RawMessage) string {
	if b := bytes.TrimSpace(raw); len(b) > 0 && json.Valid(b) {
		return string(b)
	}
	return "{}"
}

// rawJSONOrNil 把库里的 TEXT 列还原为 json.RawMessage：空串或非法 JSON 返回
// nil（序列化为 null）而不是让 json.Marshal 报 unexpected end of JSON input
// （2026-12-15 43 环境：创建时不带 params 的任务在 agent Pull 时 panic 500）。
func rawJSONOrNil(s string) json.RawMessage {
	t := bytes.TrimSpace([]byte(s))
	if len(t) == 0 || !json.Valid(t) {
		return nil
	}
	return json.RawMessage(t)
}

// ReportInput 节点回传入参。
type ReportInput struct {
	// Status ∈ succeeded/failed/canceled/probe_unload。
	Status  string
	Message string
	// ActualRuntimeMs 节点侧实际采样时长。
	ActualRuntimeMs int64
	// UnloadConfirmed 本节点已卸载探针。
	UnloadConfirmed bool
	// Evidence 内联结构化证据（字节上限 conf.Diagnosis.MaxEvidenceBytes）。
	Evidence json.RawMessage
	// Artifact 制品登记：节点先用既有 agent artifact 通道上传，再在结果
	// 里登记引用（artifact_id + sha256），控制面校验存在性与哈希一致性。
	Artifact ArtifactRef
}

// Report 节点回传结果/卸载确认。
//
// 状态收敛规则：
//   - succeeded/failed/canceled：leased/running/unknown → 对应终态（迟到
//     回传把 unknown 收敛为真实终态，回执不丢）；
//   - probe_unload：canceled/unknown 的卸载确认。unknown + probe_unload
//     收敛为 failed（探针已停、证据丢失——不臆造成功）。
func (s *Service) Report(ctx context.Context, agentID, taskID uint64, in ReportInput) error {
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
	row, err := s.loadTask(ctx, taskID)
	if err != nil {
		return err
	}
	if row.AgentID != agentID {
		return apperrors.NotFound("task not found")
	}
	now := time.Now().UTC()
	fields := map[string]any{"updated_at": now}
	switch strings.ToLower(strings.TrimSpace(in.Status)) {
	case model.DiagnosisReportSucceeded, "success":
		if !isInFlightOrUnknown(row.Status) {
			return s.settleUnconfirmed(ctx, row, in, now)
		}
		if err := s.validateEvidenceAndArtifact(ctx, row, in, fields); err != nil {
			return err
		}
		fields["status"] = model.DiagnosisTaskSucceeded
	case model.DiagnosisReportFailed:
		if !isInFlightOrUnknown(row.Status) {
			return s.settleUnconfirmed(ctx, row, in, now)
		}
		fields["status"] = model.DiagnosisTaskFailed
	case model.DiagnosisReportCanceled:
		if !isInFlightOrUnknown(row.Status) {
			return s.settleUnconfirmed(ctx, row, in, now)
		}
		fields["status"] = model.DiagnosisTaskCanceled
	case model.DiagnosisReportProbeUnload:
		if row.UnloadConfirmed {
			return nil // 幂等：重复确认直接成功
		}
		fields["unload_confirmed"] = true
		fields["unloaded_at"] = now
		if row.Status == model.DiagnosisTaskUnknown {
			// 探针确认已停、证据没拿到：诚实收敛 failed，不臆造成功。
			fields["status"] = model.DiagnosisTaskFailed
			fields["message"] = truncateMessage("租约超时后重连对账：探针已确认卸载，未收到证据回传")
			fields["finished_at"] = now
		}
	default:
		return apperrors.BadRequest(
			"status must be succeeded, failed, canceled or probe_unload")
	}
	if _, hasStatus := fields["status"]; hasStatus {
		fields["actual_runtime_ms"] = in.ActualRuntimeMs
		if v, ok := fields["message"]; !ok || v == "" {
			fields["message"] = truncateMessage(in.Message)
		}
		if in.UnloadConfirmed {
			fields["unload_confirmed"] = true
			fields["unloaded_at"] = now
		}
		fields["finished_at"] = now
	}
	if err := s.tasks.Update(ctx, taskID, fields); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "save diagnosis result failed", err)
	}
	return nil
}

// settleUnconfirmed 对已终态任务的重复回传做幂等吸收：卸载确认仍可补记
// （取消结案后节点才完成卸载是正常时序），其余重复回传忽略。
func (s *Service) settleUnconfirmed(ctx context.Context, row *model.DiagnosisTask,
	in ReportInput, now time.Time,
) error {
	if !in.UnloadConfirmed || row.UnloadConfirmed {
		return nil
	}
	return s.tasks.Update(ctx, row.ID, map[string]any{
		"unload_confirmed": true, "unloaded_at": now, "updated_at": now,
	})
}

// validateEvidenceAndArtifact 内联证据字节上限 + 制品存在性/哈希校验。
// 证据超限直接拒绝回传，节点必须改走 artifact 分片上传——这正是
// 「结果不受命令 stdout 截断上限约束」的实现方式。
func (s *Service) validateEvidenceAndArtifact(ctx context.Context, row *model.DiagnosisTask,
	in ReportInput, fields map[string]any,
) error {
	if len(in.Evidence) > 0 {
		limit := s.cfg().MaxEvidenceBytes
		if limit <= 0 {
			limit = 256 << 10
		}
		if int64(len(in.Evidence)) > limit {
			return apperrors.BadRequest(fmt.Sprintf(
				"inline evidence exceeds %d bytes; upload via agent artifact API and reference it",
				limit))
		}
		if !json.Valid(in.Evidence) {
			return apperrors.BadRequest("evidence must be valid JSON")
		}
		fields["result"] = string(in.Evidence)
	}
	ttl := s.cfg().ResultTTLHours
	if ttl <= 0 {
		ttl = 72
	}
	if in.Artifact.ArtifactID > 0 {
		artifact, err := dao.NewArtifactRepository().GetByID(ctx, in.Artifact.ArtifactID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperrors.NotFound(fmt.Sprintf(
					"artifact %d not found; upload it via the agent artifact API first",
					in.Artifact.ArtifactID))
			}
			return apperrors.Wrap(apperrors.CodeDBError, "database error", err)
		}
		if in.Artifact.SHA256 != "" && in.Artifact.SHA256 != artifact.SHA256 {
			return apperrors.BadRequest("artifact sha256 mismatch")
		}
		fields["artifact_id"] = artifact.ID
		fields["artifact_sha256"] = artifact.SHA256
		fields["artifact_bytes"] = artifact.Size
		fields["artifact_ttl_hours"] = ttl
	} else if templates[row.Template].ProducesArtifact {
		return apperrors.BadRequest(fmt.Sprintf(
			"template %q produces an artifact (flamegraph); report must reference it",
			row.Template))
	}
	return nil
}

// isInFlightOrUnknown 判断是否允许结果收敛（含迟到回传收敛 unknown）。
func isInFlightOrUnknown(status string) bool {
	return status == model.DiagnosisTaskLeased || status == model.DiagnosisTaskRunning ||
		status == model.DiagnosisTaskUnknown
}

// Reconcile 显式对账（统一任务面入口）：unknown/failed 任务重查节点侧
// 真实状态并收敛；「探针已卸载但证据丢失」收敛 failed，禁止盲目重放。
func (s *Service) Reconcile(ctx context.Context, operator *model.User, taskID uint64) (*View, error) {
	row, err := s.loadTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if _, err := s.Get(ctx, operator, taskID); err != nil {
		return nil, err
	}
	if row.Status == model.DiagnosisTaskUnknown || row.Status == model.DiagnosisTaskFailed {
		node := task.NodeState{State: task.StateUnknown, Detail: "节点侧状态查询未接入；控制面无迟到回执"}
		if s.NodeStateQuerier != nil {
			if state, qerr := s.NodeStateQuerier(ctx, row.AgentID, row.ID); qerr == nil {
				node = state
			}
		}
		converged := task.ConvergeState(node)
		if converged != task.StateUnknown && converged != NormalizeState(row.Status) {
			now := time.Now().UTC()
			fields := map[string]any{
				"status": converged,
				"message": truncateMessage(task.ReconcileSummary(
					task.TaskItem{Domain: task.DomainDiagnosis, TaskID: row.ID}, node)),
				"updated_at": now,
			}
			if task.IsTerminal(converged) {
				fields["finished_at"] = now
			}
			if err := s.tasks.Update(ctx, row.ID, fields); err != nil {
				return nil, apperrors.Wrap(apperrors.CodeDBError, "reconcile diagnosis task failed", err)
			}
		}
	}
	return s.Get(ctx, operator, taskID)
}

// QueryNodeState 实现 task.Reconciler（统一对账入口的 diagnosis 域实现）。
func (s *Service) QueryNodeState(ctx context.Context, ref task.TaskItem) (task.NodeState, error) {
	row, err := s.tasks.GetByID(ctx, ref.TaskID)
	if err != nil {
		return task.NodeState{}, err
	}
	if s.NodeStateQuerier != nil {
		if state, err := s.NodeStateQuerier(ctx, row.AgentID, row.ID); err == nil {
			return state, nil
		}
	}
	switch NormalizeState(row.Status) {
	case task.StateSucceeded:
		return task.NodeState{State: task.StateSucceeded, Detail: "控制面行已收敛为成功（迟到回传）"}, nil
	case task.StateFailed:
		detail := "控制面行已收敛为失败"
		if row.UnloadConfirmed {
			detail += "；探针已确认卸载"
		}
		return task.NodeState{State: task.StateFailed, Detail: detail}, nil
	case task.StateCanceled:
		return task.NodeState{State: task.StateCanceled, Detail: "任务已取消"}, nil
	case task.StateRunning, task.StateLeased:
		return task.NodeState{State: task.StateRunning, Detail: "仍在执行"}, nil
	default:
		detail := "控制面行仍无终态回执"
		if row.UnloadConfirmed {
			// 卸载已确认 ⇒ 探针必然已停止：给出可收敛的确定事实。
			return task.NodeState{State: task.StateFailed,
				Detail: "探针已确认卸载，证据回传丢失"}, nil
		}
		return task.NodeState{State: task.StateUnknown, Detail: detail}, nil
	}
}

// reap 收割（Pull 时节流触发 + 后台 reaper）：
//   - 领取后 duration+grace 无回传 → unknown（探针可能仍在采样，卸载指令
//     由下次 Pull 派发）；
//   - 创建后 PendingTTL 无人领取 → failed（探针从未挂载，无副作用）。
func (s *Service) reap(ctx context.Context) {
	now := time.Now().Unix()
	last := lastReap.Load()
	if now-last < int64(reapMinInterval/time.Second) {
		return
	}
	if !lastReap.CompareAndSwap(last, now) {
		return
	}
	s.ReapNow(ctx)
}

// ReapNow 绕过节流立即收割一次（后台 reaper 与测试使用）。
func (s *Service) ReapNow(ctx context.Context) {
	cfg := s.cfg()
	grace := time.Duration(cfg.LeaseGraceSec) * time.Second
	if grace <= 0 {
		grace = reapGrace
	}
	// leased_at + duration + grace < now ⇒ 超时。duration 因任务而异，
	// 用 now-grace 圈出候选行（更晚领取的任务无论 duration 多短都不可能
	// 已过期），再逐行按各自 duration 精判后单行收割。
	graceCutoff := time.Now().UTC().Add(-grace)
	rows, err := s.tasks.ListLeasedBefore(ctx, graceCutoff, 200)
	if err != nil {
		return
	}
	now := time.Now().UTC()
	for _, row := range rows {
		expire := row.LeasedAt.Add(time.Duration(row.DurationSec) * time.Second).Add(grace)
		if expire.After(now) {
			continue
		}
		_, _ = s.tasks.ReapLeasedByID(ctx, row.ID, expire, now,
			"租约超时：节点已领取但未回传，探针可能仍在采样（等待卸载指令确认）")
	}
	pendingTTL := time.Duration(cfg.PendingTTLMinutes) * time.Minute
	if pendingTTL <= 0 {
		pendingTTL = time.Hour
	}
	_, _ = s.tasks.ReapUnclaimed(ctx, now.Add(-pendingTTL), now,
		"节点未在超时内领取诊断任务（可能离线）")
}

// RunReaper 周期收割兜底，随 ctx 退出。
func (s *Service) RunReaper(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.ReapNow(ctx)
		}
	}
}

// cfg 读取诊断执行约束（测试注入 conf.GlobalConfig 前构造也安全）。
func (s *Service) cfg() conf.DiagnosisConfig {
	if conf.GlobalConfig == nil {
		return conf.DiagnosisConfig{}
	}
	return conf.GlobalConfig.Diagnosis
}

func (s *Service) loadTask(ctx context.Context, taskID uint64) (*model.DiagnosisTask, error) {
	row, err := s.tasks.GetByID(ctx, taskID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("diagnosis task not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return row, nil
}

// toView 视图转换（制品引用带 TTL 与下载路径）。
func (s *Service) toView(ctx context.Context, row *model.DiagnosisTask) (*View, error) {
	view := &View{
		ID: row.ID, ProjectID: row.ProjectID, AgentID: row.AgentID,
		ResourceID: row.ResourceID, Template: row.Template, Status: row.Status,
		AttemptID: row.AttemptID, RiskLevel: row.RiskLevel,
		RequiredCapability: row.RequiredCapability,
		CapabilityState:    row.CapabilityState,
		DurationSec:        row.DurationSec,
		Params:             rawJSONOrNil(row.ParamsJSON),
		Summary:            row.Summary, Message: row.Message,
		Evidence:        rawJSONOrNil(row.ResultJSON),
		ActualRuntimeMs: row.ActualRuntimeMs,
		UnloadConfirmed: row.UnloadConfirmed, UnloadedAt: row.UnloadedAt,
		OperatorName: row.OperatorName, ApprovedByName: row.ApprovedByName,
		LeasedAt: row.LeasedAt, StartedAt: row.StartedAt, FinishedAt: row.FinishedAt,
		CreatedAt: row.CreatedAt,
	}
	if row.ArtifactID > 0 {
		artifact, err := dao.NewArtifactRepository().GetByID(ctx, row.ArtifactID)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "load artifact failed", err)
		}
		sha, size := row.ArtifactSHA256, row.ArtifactBytes
		if artifact != nil {
			sha, size = artifact.SHA256, artifact.Size
		}
		view.Artifact = &ArtifactRef{
			ArtifactID: row.ArtifactID, SHA256: sha, Bytes: size,
			TTLHours:     row.ArtifactTTLHours,
			DownloadPath: fmt.Sprintf("/api/v1/artifacts/%d/download", row.ArtifactID),
		}
	}
	return view, nil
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

// truncateMessage 消息列宽（对齐 ops 域 500 字节预算）。
func truncateMessage(text string) string {
	out, _ := stringx.TruncBytes(strings.TrimSpace(text), maxMessageBytes)
	return out
}

// isJSONObject 判断是否 JSON 对象（与 ops 域同规则：透传给节点前拒掉
// 标量/数组形态，避免节点侧解析失败）。
func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}'
}

// NormalizeState 统一状态投影（诊断域原始值即统一值，原样透传）。
func NormalizeState(raw string) string { return task.NormalizeState(task.DomainDiagnosis, raw) }
