// Package alert 实现内核异常告警规则与 L1→L2 自动限时诊断联动（issue #10）：
//
//   - 规则模型：两类触发源——内核事件（bpf_kernel_events，如 memory.oom
//     出现即触发）与 eBPF 直方图分位数（bpf_histogram_buckets 归并，如
//     sched.runqlat P99 > 阈值持续 N 分钟）；
//   - 评估引擎：周期评估（ALERT_EVAL_INTERVAL_SEC），按项目内 agent 圈定，
//     同一规则 + 节点开口告警去重、终态后冷却窗口防风暴；
//   - 联动：命中 → 自动创建限时诊断任务（diagnosis.CreateSystem，白名单
//     模板 + 高危拒绝 + 单节点/全局并发上限），任务完成回写告警状态；
//   - 安全边界：自动联动必须「全局开关（ALERT_AUTODIAG_ENABLED，缺省关）+
//     规则显式 AutoDiagnose」双门控；只允许诊断白名单模板；高危模板
//     （net_path）一律不允许自动下发。
//
// 审计：规则 CRUD、告警命中、联动决策（下发/抑制）与人工处置全留痕。
package alert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	"github.com/tuxbuddy/manage-service/internal/app/bpfevent"
	bpftelemetry "github.com/tuxbuddy/manage-service/internal/app/bpftelemetry"
	diagnosisapp "github.com/tuxbuddy/manage-service/internal/app/diagnosis"
	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

	"github.com/oekit/pkg/stringx"
)

// 缺省值（conf.Alert 未配置时的兜底，与 config.go 缺省一致）。
const (
	defaultDurationSec   = 300
	defaultQuantile      = "p99"
	defaultCooldownSec   = 1800
	defaultNodeConcurr   = 1
	defaultGlobalConcurr = 10
	defaultAutoDiagSec   = 60
	// maxSummaryBytes 摘要列宽（ops/diagnosis 域同源约束）。
	maxSummaryBytes = 500
	// maxDetailBytes 触发证据快照的存储上限。
	maxDetailBytes = 8 << 10
)

// Service 告警规则与实例的领域服务（CRUD + 评估引擎 + 人工处置）。
type Service struct {
	assets     func(context.Context, *model.Agent) agentsvc.AssetContext
	rules      *dao.AlertRepository
	diag       *dao.DiagnosisRepository
	agents     *dao.AgentRepository
	pluginData *dao.PluginDataRepository
	projects   *projectsvc.Service
	audit      *auditsvc.Service
	bpf        *bpfQuerier
	metrics    *metricQuerier
	link       DiagnosisLinker
	notify     Notifier // optional in-process test transport, nil uses project routes
	// now 时钟注入点（测试固定时间；缺省 UTC 真实时钟）。
	now func() time.Time
	// metricSustained 指标规则「持续成立」语义（#94，ALERT_METRIC_RULE_SUSTAINED，
	// 缺省关 = 任一样本命中即触发）。
	metricSustained bool
	// autoResolve 规则型告警自动恢复（#97，ALERT_AUTO_RESOLVE，缺省关）。
	autoResolve bool
	// notifyAsync / notifyAggregate 通知异步化与风暴聚合（#92，缺省关）。
	notifyAsync     bool
	notifyAggregate bool
	// queue 异步通知队列（notifyAsync 时非 nil；见 notify_queue.go）。
	queue  *notifyQueue
	evalMu sync.Mutex
	// Only the immediately preceding round may supply a first healthy sample.
	// Fail closed after a restart, canceled round or incomplete page scan.
	lastVotes map[uint64]int64
}

// NewService 构造真实依赖集合（后台评估与 HTTP 面共用一个实例集合，
// 经 app/services 装载）。
func NewService() *Service {
	return newService(diagnosisLink{svc: diagnosisapp.NewService(), tasks: dao.NewDiagnosisRepository()}, nil)
}

func newService(link DiagnosisLinker, notify Notifier) *Service {
	svc := &Service{
		assets:     agentsvc.AlertAssetContext,
		rules:      dao.NewAlertRepository(),
		diag:       dao.NewDiagnosisRepository(),
		agents:     dao.NewAgentRepository(),
		pluginData: dao.NewPluginDataRepository(),
		projects:   projectsvc.NewService(),
		audit:      auditsvc.NewService(),
		bpf:        &bpfQuerier{svc: bpftelemetry.NewService()},
		metrics:    &metricQuerier{svc: metricsvc.NewService()},
		link:       link,
		notify:     notify,
		now:        func() time.Time { return time.Now().UTC() },
		// 行为开关（#94/#97/#92）：缺省关 = 与旧行为逐字节一致。env 显式
		// 设置优先，否则取配置面（本地 YAML alert.*）。
		metricSustained: alertSwitch("ALERT_METRIC_RULE_SUSTAINED",
			func(a conf.AlertConfig) bool { return a.MetricRuleSustained }),
		autoResolve: alertSwitch("ALERT_AUTO_RESOLVE",
			func(a conf.AlertConfig) bool { return a.AutoResolve }),
		notifyAsync: alertSwitch("ALERT_NOTIFY_ASYNC",
			func(a conf.AlertConfig) bool { return a.NotifyAsync }),
		notifyAggregate: alertSwitch("ALERT_NOTIFY_AGGREGATE",
			func(a conf.AlertConfig) bool { return a.NotifyAggregate }),
	}
	if svc.notifyAsync {
		opts := resolveNotifyQueueOptions()
		svc.queue = newNotifyQueue(svc.notifyWrap, svc.queueRecord, opts.Workers, opts.Attempts)
	}
	return svc
}

// notifyWrap 供异步队列调用的发送入口（复用 Notifier 端口）。
func (s *Service) notifyWrap(payload []byte) error {
	return s.notify.Notify(context.Background(), payload)
}

// ---- 规则 CRUD ----

// RuleInput 规则创建 / 更新入参。
type RuleInput struct {
	GroupBy              string
	Name                 string
	Source               string
	Kind                 string
	Severity             string
	Quantile             string
	Comparator           string
	EvidenceKind         string
	Threshold            float64
	DurationSec          int
	AutoDiagnose         bool
	Template             string
	DiagnosisDurationSec int
	CooldownSec          int
	Enabled              *bool
}

// validateRule 规则字段校验 + 缺省回填（创建与更新共用）。返回规范化副本。
func (s *Service) validateRule(in RuleInput) (RuleInput, error) {
	out := in
	out.Name = strings.TrimSpace(in.Name)
	if out.Name == "" {
		return out, apperrors.BadRequest("rule name is required")
	}
	out.Source = strings.ToLower(strings.TrimSpace(in.Source))
	switch out.Source {
	case model.AlertSourceEvent, model.AlertSourceHistogram, model.AlertSourceMetric:
	default:
		return out, apperrors.BadRequest("source must be event, histogram or metric")
	}
	out.Kind = strings.TrimSpace(in.Kind)
	if out.Kind == "" {
		return out, apperrors.BadRequest("kind is required")
	}
	out.GroupBy = strings.TrimSpace(in.GroupBy)
	if out.GroupBy != "" && (out.Source != model.AlertSourceMetric || !metricsvc.SupportedLabel(out.GroupBy)) {
		return out, apperrors.BadRequest("invalid metric group_by")
	}
	if out.Source == model.AlertSourceMetric {
		if required := metricsvc.DefaultLabel(out.Kind); required != "" {
			if out.GroupBy != "" && out.GroupBy != required {
				return out, apperrors.BadRequest("container metrics must use container_id")
			}
			out.GroupBy = required
		}
	}
	if out.Severity != "" {
		out.Severity = strings.ToLower(strings.TrimSpace(in.Severity))
		if severityRank(out.Severity) < 0 {
			return out, apperrors.BadRequest("severity must be info, warning or critical")
		}
		// 事件源 = 最低级别过滤；指标源 = 规则静态严重级（命中告警的级别）。
		// 直方图源没有严重级概念，保持拒绝。
		if out.Source == model.AlertSourceHistogram {
			return out, apperrors.BadRequest("severity only applies to event or metric rules")
		}
	}
	if out.Quantile != "" {
		out.Quantile = strings.ToLower(strings.TrimSpace(in.Quantile))
		if !isSupportedQuantile(out.Quantile) {
			return out, apperrors.BadRequest("quantile must be p50, p95 or p99")
		}
		if out.Source != model.AlertSourceHistogram {
			return out, apperrors.BadRequest("quantile only applies to histogram rules")
		}
	}
	// 指标规则专属字段（issue #37）：比较符缺省 above；证据 kind 必须在共享
	// bpf-event kind 表内（拼错的证据 kind 会在创建期即被拒绝，而不是评估期
	// 静默挂不上证据）。两者只允许出现在 metric 源上。
	out.Comparator = strings.ToLower(strings.TrimSpace(in.Comparator))
	if out.Comparator != "" {
		if out.Source != model.AlertSourceMetric {
			return out, apperrors.BadRequest("comparator only applies to metric rules")
		}
		switch out.Comparator {
		case model.AlertComparatorAbove, model.AlertComparatorBelow, model.AlertComparatorGrowth:
		default:
			return out, apperrors.BadRequest("comparator must be above, below or growth")
		}
	}
	if out.Source == model.AlertSourceMetric && out.Comparator == "" {
		out.Comparator = model.AlertComparatorAbove
	}
	out.EvidenceKind = strings.ToLower(strings.TrimSpace(in.EvidenceKind))
	if out.EvidenceKind != "" {
		if out.Source != model.AlertSourceMetric {
			return out, apperrors.BadRequest("evidence_kind only applies to metric rules")
		}
		if _, ok := bpfevent.KindOf(out.EvidenceKind); !ok {
			return out, apperrors.BadRequest("evidence_kind must be a known bpf-event kind " +
				"(e.g. disk.smart, blockio.error, memory.edac)")
		}
	}
	if out.Threshold <= 0 {
		if out.Source == model.AlertSourceHistogram {
			return out, apperrors.BadRequest("histogram rule requires a positive threshold")
		}
		if out.Source == model.AlertSourceMetric {
			// 指标规则阈值必须显式为正：above/below/growth 语义都以阈值为
			// 基准，缺省 0 会让「出现正值即触发」类规则静默误配。
			return out, apperrors.BadRequest("metric rule requires a positive threshold")
		}
		out.Threshold = 1 // 事件规则缺省「出现即触发」
	}
	// metric 源缺省严重级（命中告警的静态级别；事件源的 severity 是过滤器）。
	if out.Source == model.AlertSourceMetric && out.Severity == "" {
		out.Severity = "warning"
	}
	if out.DurationSec < 0 {
		return out, apperrors.BadRequest("duration_sec must be non-negative")
	}
	if out.DurationSec == 0 {
		out.DurationSec = defaultDurationSec
	}
	// 联动模板：必须落在诊断白名单内；自动联动 + 高危模板在创建期即拒绝
	//（安全边界：规则里出现高危模板比运行期拒绝更早暴露问题）。
	out.Template = strings.ToLower(strings.TrimSpace(in.Template))
	if out.Template != "" {
		tpl := findTemplate(out.Template)
		if tpl == nil {
			return out, apperrors.BadRequest(fmt.Sprintf(
				"template %q is not in the diagnosis whitelist", out.Template))
		}
		if out.AutoDiagnose && tpl.RiskLevel == model.DiagnosisRiskHigh {
			return out, apperrors.Forbidden(
				"high-risk diagnosis template cannot be auto-dispatched; configure manual diagnosis only")
		}
	}
	if out.DiagnosisDurationSec < 0 {
		return out, apperrors.BadRequest("diagnosis_duration_sec must be non-negative")
	}
	if out.DiagnosisDurationSec == 0 {
		out.DiagnosisDurationSec = defaultAutoDiagSec
	}
	if out.CooldownSec < 0 {
		return out, apperrors.BadRequest("cooldown_sec must be non-negative")
	}
	return out, nil
}

// CreateRule 创建规则（项目管理员）。
func (s *Service) CreateRule(ctx context.Context, operator *model.User, projectID uint64,
	in RuleInput,
) (*model.AlertRule, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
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
	norm, verr := s.validateRule(in)
	if verr != nil {
		return nil, verr
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	now := s.now()
	row := &model.AlertRule{
		ProjectID: projectID, Name: norm.Name, GroupBy: norm.GroupBy, Source: norm.Source, Kind: norm.Kind,
		Severity: norm.Severity, Quantile: norm.Quantile, Threshold: norm.Threshold,
		Comparator: norm.Comparator, EvidenceKind: norm.EvidenceKind,
		DurationSec: norm.DurationSec, AutoDiagnose: norm.AutoDiagnose,
		Template: norm.Template, DiagnosisDurationSec: norm.DiagnosisDurationSec,
		CooldownSec: norm.CooldownSec, Enabled: enabled,
		CreatedByID: operator.ID, CreatedByName: operatorDisplayName(operator),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.rules.CreateRule(ctx, row); err != nil {
		if errors.Is(err, dao.ErrSQLiteWriteNotCommitted) {
			return nil, apperrors.AlertRuleNotWritten(err)
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create alert rule failed", err)
	}
	s.auditRule(ctx, operator, "create", row, 200)
	return row, nil
}

// UpdateRule 更新规则（全量字段语义，便于控制台表单直传）。
func (s *Service) UpdateRule(ctx context.Context, operator *model.User, ruleID uint64,
	in RuleInput,
) (*model.AlertRule, error) {
	row, err := s.loadRule(ctx, ruleID)
	if err != nil {
		return nil, err
	}
	if err := s.requireRuleAdmin(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	norm, verr := s.validateRule(in)
	if verr != nil {
		return nil, verr
	}
	enabled := row.Enabled
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	fields := map[string]any{
		"name": norm.Name, "source": norm.Source, "group_by": norm.GroupBy, "last_evaluated_at": nil, "last_evaluation": "", "kind": norm.Kind,
		"severity": norm.Severity, "quantile": norm.Quantile,
		"threshold": norm.Threshold, "duration_sec": norm.DurationSec,
		"auto_diagnose": norm.AutoDiagnose, "template": norm.Template,
		"diagnosis_duration_sec": norm.DiagnosisDurationSec,
		"cooldown_sec":           norm.CooldownSec, "enabled": enabled,
		"comparator": norm.Comparator, "evidence_kind": norm.EvidenceKind,
		"updated_at": s.now(),
	}
	// Preserve deduplication on a rename, but never allow a different
	// condition to resolve or suppress the original incident.
	if row.Source != norm.Source || row.Kind != norm.Kind || row.GroupBy != norm.GroupBy ||
		row.Comparator != norm.Comparator || row.Threshold != norm.Threshold || row.DurationSec != norm.DurationSec ||
		row.Quantile != norm.Quantile || (row.Source == model.AlertSourceEvent && row.Severity != norm.Severity) {
		fields["condition_version"] = gorm.Expr("condition_version + 1")
	}
	if err := s.rules.UpdateRule(ctx, ruleID, fields); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "update alert rule failed", err)
	}
	fresh, err := s.loadRule(ctx, ruleID)
	if err != nil {
		return nil, err
	}
	s.auditRule(ctx, operator, "update", fresh, 200)
	return fresh, nil
}

// DeleteRule 删除规则（开口告警保留为历史记录，不再联动）。
func (s *Service) DeleteRule(ctx context.Context, operator *model.User, ruleID uint64) error {
	row, err := s.loadRule(ctx, ruleID)
	if err != nil {
		return err
	}
	if err := s.requireRuleAdmin(ctx, operator, row.ProjectID); err != nil {
		return err
	}
	if err := s.rules.DeleteRule(ctx, ruleID); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "delete alert rule failed", err)
	}
	s.auditRule(ctx, operator, "delete", row, 200)
	return nil
}

// ListRules 项目维度规则列表。
func (s *Service) ListRules(ctx context.Context, operator *model.User, projectID uint64,
	page, pageSize int,
) ([]*model.AlertRule, int64, int, int, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, 0, 0, 0, err
	}
	page, pageSize = paging.Normalize(page, pageSize, 20, 100)
	rows, total, err := s.rules.ListRules(ctx, projectID, pageSize, (page-1)*pageSize)
	if err != nil {
		return nil, 0, page, pageSize, apperrors.Wrap(apperrors.CodeDBError,
			"list alert rules failed", err)
	}
	return rows, total, page, pageSize, nil
}

// ---- 告警实例 ----

// ListAlerts 项目维度告警实例列表（状态 / 节点过滤可选）。
func (s *Service) ListAlerts(ctx context.Context, operator *model.User, projectID uint64,
	page, pageSize int, state string, agentID uint64,
) ([]*model.AlertInstance, int64, int, int, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, 0, 0, 0, err
	}
	page, pageSize = paging.Normalize(page, pageSize, 20, 100)
	rows, total, err := s.rules.ListInstances(ctx, projectID,
		strings.ToLower(strings.TrimSpace(state)), agentID, pageSize, (page-1)*pageSize)
	if err != nil {
		return nil, 0, page, pageSize, apperrors.Wrap(apperrors.CodeDBError,
			"list alerts failed", err)
	}
	return rows, total, page, pageSize, nil
}

// GetAlert 告警详情（项目可见性）。
func (s *Service) GetAlert(ctx context.Context, operator *model.User, alertID uint64,
) (*model.AlertInstance, error) {
	row, err := s.loadAlert(ctx, alertID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	row.VerificationTaskID, err = dao.NewVerificationRepository().LatestForAlert(ctx, row)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load alert verification failed", err)
	}
	return row, nil
}

// AckAlert 确认告警（项目成员即可）：记录处置人，不改变状态机。
func (s *Service) AckAlert(ctx context.Context, operator *model.User, alertID uint64,
) (*model.AlertInstance, error) {
	row, err := s.loadAlert(ctx, alertID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	if row.AckedAt != nil {
		return row, nil // 幂等：重复确认直接返回
	}
	now := s.now()
	ok, err := s.rules.Acknowledge(ctx, row, map[string]any{
		"acked_by_id": operator.ID, "acked_by_name": operatorDisplayName(operator),
		"acked_at": now, "updated_at": now,
	})
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "ack alert failed", err)
	}
	if ok {
		s.auditAlert(ctx, operator, "ack", row, 200)
	}
	return s.GetAlert(ctx, operator, alertID)
}

// ResolveAlert 人工关闭告警（项目成员）：开口 → closed；若仍在联动
// 诊断中，同步取消在途任务（探针卸载闭环由诊断域的取消语义保证）。
func (s *Service) ResolveAlert(ctx context.Context, operator *model.User, alertID uint64,
) (*model.AlertInstance, error) {
	return s.CloseAlert(ctx, operator, alertID, "")
}

// CloseAlert accepts an optional operator note. It is never a recovery signal.
func (s *Service) CloseAlert(ctx context.Context, operator *model.User, alertID uint64, reason string) (*model.AlertInstance, error) {
	reason = strings.TrimSpace(reason)
	if len([]rune(reason)) > 256 {
		return nil, apperrors.BadRequest("close reason exceeds 256 characters")
	}
	row, err := s.loadAlert(ctx, alertID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	now := s.now()
	ok, err := s.closeWithDiagnosis(ctx, row, fmt.Sprintf("user:%d", operator.ID),
		fmt.Sprintf("告警 #%d 被人工关闭，联动诊断取消", alertID), map[string]any{
			"state": model.AlertStateClosed, "close_reason": reason, "closed_by_id": operator.ID, "closed_at": now, "closed_by_name": operatorDisplayName(operator),
			"resolution_reason": "manual", "updated_at": now, "miss_rounds": 0,
		})
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "close alert failed", err)
	}
	if !ok {
		return s.GetAlert(ctx, operator, alertID)
	}
	row.State = model.AlertStateClosed
	row.ResolutionReason = "manual"
	row.ClosedAt = &now
	row.ClosedByName = operatorDisplayName(operator)
	row.ClosedByID = operator.ID
	row.CloseReason = reason
	s.notifyAlert(ctx, row)
	s.auditAlert(ctx, operator, "close", row, 200)
	return s.GetAlert(ctx, operator, alertID)
}

// A diagnosis can be linked or finish between reading the alert and closing
// it. Retry only on a changed binding, never overwrite another terminal state.
func (s *Service) closeWithDiagnosis(ctx context.Context, row *model.AlertInstance, actor, message string, fields map[string]any) (bool, error) {
	for row.State == model.AlertStateFiring || row.State == model.AlertStateDiagnosing {
		if row.State == model.AlertStateDiagnosing && row.DiagnosisTaskID > 0 {
			if err := s.link.CancelTask(ctx, row.DiagnosisTaskID, actor, message); err != nil {
				return false, err
			}
			// CancelTask is idempotent on terminal tasks. Read the actual result.
			if snap, err := s.link.TaskSnapshot(ctx, row.DiagnosisTaskID); err == nil {
				row.DiagnosisStatus = snap.Status
			} else {
				row.DiagnosisStatus = "unavailable"
			}
		}
		fields["diagnosis_status"] = row.DiagnosisStatus
		ok, err := s.rules.CloseOpen(ctx, row, fields)
		if err != nil || ok {
			return ok, err
		}
		fresh, err := s.rules.GetInstance(ctx, row.ID)
		if err != nil {
			return false, err
		}
		*row = *fresh
	}
	return false, nil
}

// ---- 内部装载 ----

func (s *Service) loadRule(ctx context.Context, ruleID uint64) (*model.AlertRule, error) {
	row, err := s.rules.GetRule(ctx, ruleID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("alert rule not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return row, nil
}

func (s *Service) loadAlert(ctx context.Context, alertID uint64) (*model.AlertInstance, error) {
	row, err := s.rules.GetInstance(ctx, alertID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("alert not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return row, nil
}

func (s *Service) requireRuleAdmin(ctx context.Context, operator *model.User, projectID uint64) error {
	if operator == nil {
		return apperrors.Unauthorized("login required")
	}
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return err
	}
	role, err := s.projects.AccessRole(ctx, operator, projectID)
	if err != nil {
		return err
	}
	if role != projectsvc.GlobalRole && role != model.ProjectRoleAdmin {
		return apperrors.Forbidden("project admin required")
	}
	return nil
}

// ---- 审计 ----

func (s *Service) auditRule(ctx context.Context, operator *model.User, action string,
	row *model.AlertRule, status int,
) {
	detail, _ := json.Marshal(map[string]any{
		"human":   fmt.Sprintf("alert rule %s: %s (kind=%s)", action, row.Name, row.Kind),
		"rule_id": row.ID, "project_id": row.ProjectID, "name": row.Name,
		"source": row.Source, "kind": row.Kind, "threshold": row.Threshold,
		"duration_sec": row.DurationSec, "auto_diagnose": row.AutoDiagnose,
		"template": row.Template, "result_action": action, "group_by": row.GroupBy,
	})
	ruleSemantic := model.SemanticAlertRuleCreate
	if action == "delete" {
		ruleSemantic = model.SemanticAlertRuleDelete
	}
	s.audit.Record(ctx, auditsvc.Entry{
		UserID: userIDOrZero(operator), Username: operatorDisplayName(operator),
		Action: model.AuditActionWrite, Method: "POST",
		Path: "/api/v1/alert-rules/" + action, ModuleID: "alert",
		ResourceType: "alert_rule", ResourceID: fmt.Sprintf("%d", row.ID),
		Status: status, Detail: string(detail),
		// issue #33：规则变更的业务语义 + 主体身份（超管人工 / 引擎系统）。
		ActorType: actorTypeOf(operator), ActorID: actorIDOf(operator),
		SemanticAction: ruleSemantic,
	})
}

// auditAlert 告警处置与联动决策的审计（联动决策由引擎以系统身份调用）。
func (s *Service) auditAlert(ctx context.Context, operator *model.User, action string,
	row *model.AlertInstance, status int,
) {
	detail, _ := json.Marshal(map[string]any{
		"close_reason": row.CloseReason, "resolution_reason": row.ResolutionReason,
		"target_label": row.TargetLabel, "target_value": row.TargetValue, "diagnosis_status": row.DiagnosisStatus,
		"human": fmt.Sprintf("alert %s: rule=%d agent=%d state=%s",
			action, row.RuleID, row.AgentID, row.State),
		"alert_id": row.ID, "rule_id": row.RuleID, "agent_id": row.AgentID,
		"resource_id": row.ResourceID, "kind": row.Kind, "state": row.State,
		"diagnosis_task_id": row.DiagnosisTaskID, "suppressed_reason": row.SuppressedReason,
		"result_action": action,
	})
	alertSemantic := model.SemanticAlertAck
	switch action {
	case "resolve", "close":
		alertSemantic = model.SemanticAlertResolve
	case "fire", "auto_diagnose_dispatched", "auto_diagnose_suppressed":
		// 引擎侧告警生命周期动作：无独立枚举，归 alert.ack 同族的处置语义，
		// 保持可枚举（不落 unknown）。
		alertSemantic = model.SemanticAlertAck
	}
	s.audit.Record(ctx, auditsvc.Entry{
		UserID: userIDOrZero(operator), Username: operatorDisplayName(operator),
		Action: model.AuditActionWrite, Method: "POST",
		Path: "/api/v1/alerts/" + action, ModuleID: "alert",
		ResourceType: "alert_instance", ResourceID: fmt.Sprintf("%d", row.ID),
		Status: status, Detail: string(detail),
		// issue #33：告警处置语义 + 主体（人工 ack/resolve / 引擎 fire）。
		ActorType: actorTypeOf(operator), ActorID: actorIDOf(operator),
		SemanticAction: alertSemantic,
	})
}

// ---- 配置读取（测试注入 conf.GlobalConfig 前构造也安全） ----

func (s *Service) cfg() conf.AlertConfig {
	if conf.GlobalConfig == nil {
		return conf.AlertConfig{}
	}
	return conf.GlobalConfig.Alert
}

func (s *Service) cooldownFor(rule *model.AlertRule) time.Duration {
	sec := rule.CooldownSec
	if sec <= 0 {
		sec = s.cfg().CooldownSec
	}
	if sec <= 0 {
		sec = defaultCooldownSec
	}
	return time.Duration(sec) * time.Second
}

func (s *Service) nodeConcurrency() int {
	if v := s.cfg().NodeConcurrency; v > 0 {
		return v
	}
	return defaultNodeConcurr
}

func (s *Service) globalConcurrency() int {
	if v := s.cfg().GlobalConcurrency; v > 0 {
		return v
	}
	return defaultGlobalConcurr
}

// ---- 小工具 ----

func operatorDisplayName(user *model.User) string {
	if user == nil {
		return ""
	}
	if user.DisplayName != "" {
		return user.DisplayName
	}
	return user.Username
}

func userIDOrZero(user *model.User) uint64 {
	if user == nil {
		return 0
	}
	return user.ID
}

// actorTypeOf / actorIDOf issue #33 人机身份：有人即 user，nil 操作者
// （引擎自动动作）记 system 主体。
func actorTypeOf(operator *model.User) string {
	if operator == nil || operator.ID == 0 {
		return model.ActorTypeSystem
	}
	return model.ActorTypeUser
}

func actorIDOf(operator *model.User) string {
	if operator == nil || operator.ID == 0 {
		return "alert-evaluator"
	}
	return fmt.Sprintf("%d", operator.ID)
}

func isSupportedQuantile(q string) bool {
	return q == "p50" || q == "p95" || q == "p99"
}

// severityRank 最低严重级过滤的序（unknown/空 = -1，不匹配任何过滤）。
func severityRank(severity string) int {
	switch severity {
	case "info":
		return 0
	case "warning":
		return 1
	case "critical":
		return 2
	default:
		return -1
	}
}

// truncateSummary 摘要列宽。
func truncateSummary(text string) string {
	out, _ := stringx.TruncBytes(strings.TrimSpace(text), maxSummaryBytes)
	return out
}

// truncateDetail 证据快照字节上限（超限截断，保留前缀仍可审计）。
func truncateDetail(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	out, _ := stringx.TruncBytes(string(raw), maxDetailBytes)
	return out
}

// RulePage keeps coverage independent of the visible page of rules.
type RulePage struct {
	List     []*model.AlertRule `json:"list"`
	Total    int64              `json:"total"`
	Page     int                `json:"page"`
	PageSize int                `json:"page_size"`
	Coverage *dao.RuleCoverage  `json:"coverage"`
}

// ListRulePage allows one interval of scheduling jitter. Disabled rules do
// not contribute to the project-wide coverage denominator.
func (s *Service) ListRulePage(ctx context.Context, operator *model.User, projectID uint64, page, pageSize int) (*RulePage, error) {
	rows, total, page, pageSize, err := s.ListRules(ctx, operator, projectID, page, pageSize)
	if err != nil {
		return nil, err
	}
	interval := evalInterval(s.cfg())
	coverage, err := s.rules.Coverage(ctx, projectID, s.now().Add(-2*interval))
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "read alert evaluation coverage", err)
	}
	coverage.IntervalSec = int(interval.Seconds())
	return &RulePage{List: rows, Total: total, Page: page, PageSize: pageSize, Coverage: coverage}, nil
}
