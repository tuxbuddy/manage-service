package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/oekit/pkg/stringx"
	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	maxListLimit = 100
	// workerBatch 单次读取上限，单轮按主键遍历所有可处理任务。
	workerBatch = 50
)

// Service 修复效果验证任务控制面（issue #31）。
type Service struct {
	tasks    *dao.VerificationRepository
	agents   *dao.AgentRepository
	projects *projectsvc.Service
	audit    *auditsvc.Service
	plane    Plane
	// now 时钟注入点（测试固定时间；缺省 UTC 真实时钟）。
	now func() time.Time
}

// NewService 构造真实依赖（HTTP 面与 worker 共用）。
func NewService() *Service {
	return newService(NewDefaultPlane())
}

// newService 注入查询面（测试用假面）。
func newService(plane Plane) *Service {
	return &Service{
		tasks:    dao.NewVerificationRepository(),
		agents:   dao.NewAgentRepository(),
		projects: projectsvc.NewService(),
		audit:    auditsvc.NewService(),
		plane:    plane,
		now:      func() time.Time { return time.Now().UTC() },
	}
}

// CreateInput 创建验证任务入参。
type CreateInput struct {
	Action            string
	AgentID           uint64
	CaseRef           string
	DiagnosisTaskID   uint64
	BaselineWindowSec int
	VerifyWindowSec   int
	VerifyAfterSec    int
	Selectors         []Selector
	Thresholds        []Threshold
}

// View 验证任务视图（解析 JSON 列）。
type View struct {
	// ReportedQuantiles 标出采集端已计算过分位数的指标，键为完整 Selector.Key()。
	ReportedQuantiles map[string]string `json:"reported_quantiles,omitempty"`
	// ReviewReason 非空时保留原始状态和证据用于审计，交班前须重新核对。
	ReviewReason      string             `json:"review_reason,omitempty"`
	Archived          bool               `json:"archived,omitempty"`
	Action            string             `json:"action,omitempty"`
	AttemptStartedAt  *time.Time         `json:"attempt_started_at,omitempty"`
	CanceledByID      uint64             `json:"canceled_by_id,omitempty"`
	CanceledByName    string             `json:"canceled_by_name,omitempty"`
	Baseline          map[string]Summary `json:"baseline,omitempty"`
	ID                uint64             `json:"id"`
	ProjectID         uint64             `json:"project_id"`
	AgentID           uint64             `json:"agent_id"`
	ResourceID        string             `json:"resource_id"`
	CaseRef           string             `json:"case_ref,omitempty"`
	DiagnosisTaskID   uint64             `json:"diagnosis_task_id,omitempty"`
	Status            string             `json:"status"`
	BaselineWindowSec int                `json:"baseline_window_sec"`
	VerifyWindowSec   int                `json:"verify_window_sec"`
	VerifyAfterSec    int                `json:"verify_after_sec"`
	Selectors         []Selector         `json:"selectors"`
	Thresholds        []Threshold        `json:"thresholds"`
	BaselineAt        *time.Time         `json:"baseline_at,omitempty"`
	// VerifyAt 验证窗「起点锚」= 基线采样时刻 + verify_after（issue #117）。
	// 判定完成时刻 = VerifyAt + VerifyWindowSec（界面提示「预计完成时间」按
	// 此计算）；采样范围固定为 [VerifyAt, VerifyAt+VerifyWindowSec)，worker
	// 迟到不改变窗口。
	VerifyAt     *time.Time `json:"verify_at,omitempty"`
	EvidenceID   string     `json:"evidence_id,omitempty"`
	Evidence     *Evidence  `json:"evidence,omitempty"`
	Message      string     `json:"message,omitempty"`
	AttemptID    int        `json:"attempt_id"`
	OperatorID   uint64     `json:"operator_id"`
	OperatorName string     `json:"operator_name"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
}

// Create 创建验证任务：校验目标节点归属、选择器与阈值形态。
func (s *Service) Create(ctx context.Context, operator *model.User,
	projectID uint64, in CreateInput,
) (*View, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	agent, err := s.agents.GetByID(ctx, in.AgentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("agent not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if agent.ProjectID != projectID {
		return nil, apperrors.BadRequest("agent does not belong to the project")
	}
	if len(in.Selectors) == 0 {
		return nil, apperrors.BadRequest("at least one metric selector is required")
	}
	for _, sel := range in.Selectors {
		if err := sel.Validate(); err != nil {
			return nil, apperrors.BadRequest(err.Error())
		}
	}
	if len(in.Thresholds) == 0 {
		return nil, apperrors.BadRequest("at least one threshold is required")
	}
	known := map[string]bool{}
	for _, sel := range in.Selectors {
		if known[sel.Key()] {
			return nil, apperrors.BadRequest("duplicate metric selector")
		}
		known[sel.Key()] = true
	}
	for _, th := range in.Thresholds {
		if err := th.Validate(); err != nil {
			return nil, apperrors.BadRequest(err.Error())
		}
		if !known[th.Selector] {
			return nil, apperrors.BadRequest(
				fmt.Sprintf("threshold selector %q has no matching metric selector", th.Selector))
		}
	}

	if !coversAlert(in.CaseRef, in.Selectors, in.Thresholds) {
		return nil, apperrors.BadRequest("alert verification requires exactly one threshold per selected aggregate")
	}
	if err := validateAlertBinding(ctx, agent, strings.TrimSpace(in.CaseRef), in.DiagnosisTaskID, in.Selectors); err != nil {
		return nil, err
	}
	in.Action = strings.TrimSpace(in.Action)
	if len([]rune(in.Action)) > 512 || len([]rune(strings.TrimSpace(in.CaseRef))) > 128 {
		return nil, apperrors.BadRequest("verification action or reference too long")
	}
	now := s.now()
	row := &model.VerificationTask{
		Action: in.Action, AttemptStartedAt: &now,
		ProjectID: projectID, AgentID: in.AgentID, ResourceID: agent.AgentUUID,
		CaseRef: strings.TrimSpace(in.CaseRef), DiagnosisTaskID: in.DiagnosisTaskID,
		Status:            model.VerifyStatusPending,
		BaselineWindowSec: positiveOr(in.BaselineWindowSec, defaultBaselineWindowSec()),
		VerifyWindowSec:   positiveOr(in.VerifyWindowSec, defaultVerifyWindowSec()),
		VerifyAfterSec:    positiveOr(in.VerifyAfterSec, defaultVerifyAfterSec()),
		SelectorsJSON:     marshalJSON(in.Selectors),
		ThresholdsJSON:    marshalJSON(in.Thresholds),
		AttemptID:         1,
		OperatorID:        operator.ID,
		OperatorName:      operatorName(operator),
		CreatedAt:         now, UpdatedAt: now,
	}
	if err := s.tasks.Create(ctx, row); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create verification task failed", err)
	}
	s.recordAudit(ctx, operator, row, row.AttemptID, model.SemanticVerificationCreate)
	return s.toView(row), nil
}

// List 列出验证任务：超管全量，普通用户限自己参与的项目。
func (s *Service) List(ctx context.Context, operator *model.User,
	projectID uint64, status string, page, pageSize int,
) ([]*View, int64, error) {
	if operator == nil {
		return nil, 0, apperrors.Unauthorized("login required")
	}
	var projectIDs []uint64 // nil = 不过滤（超管）
	if projectID > 0 {
		if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
			return nil, 0, err
		}
		projectIDs = []uint64{projectID}
	} else if !operator.IsSuperAdmin {
		ids, err := s.projects.ProjectIDsForUser(ctx, operator)
		if err != nil {
			return nil, 0, err
		}
		if len(ids) == 0 {
			return []*View{}, 0, nil
		}
		projectIDs = ids
	}
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > maxListLimit {
		pageSize = maxListLimit
	}
	rows, total, err := s.tasks.List(ctx, projectIDs, status, page, pageSize)
	if err != nil {
		return nil, 0, apperrors.Wrap(apperrors.CodeDBError, "list verification tasks failed", err)
	}
	views := make([]*View, 0, len(rows))
	for _, row := range rows {
		views = append(views, s.toView(row))
	}
	return views, total, nil
}

// Get 单条详情（项目可见性与原生接口同规则）。
func (s *Service) Get(ctx context.Context, operator *model.User, taskID uint64) (*View, error) {
	row, err := s.load(ctx, operator, taskID)
	if err != nil {
		return nil, err
	}
	return s.toView(row), nil
}

// Cancel 取消（仅 pending/running；终态幂等吸收返回原视图）。
func (s *Service) Cancel(ctx context.Context, operator *model.User,
	taskID uint64, message string,
) (*View, error) {
	return s.CancelAttempt(ctx, operator, taskID, 0, message)
}

func (s *Service) CancelAttempt(ctx context.Context, operator *model.User, taskID uint64, expected int, message string) (*View, error) {
	row, err := s.load(ctx, operator, taskID)
	if err != nil {
		return nil, err
	}
	if expected != 0 && expected != row.AttemptID {
		return nil, apperrors.Conflict("验证轮次已更新，请刷新")
	}
	if isVerifyTerminal(row.Status) {
		return s.toView(row), nil
	}
	now := s.now()
	ok, err := s.tasks.Cancel(ctx, taskID, row.AttemptID, operator.ID, operatorName(operator), truncate(message, 500), now)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "cancel verification task failed", err)
	}
	if !ok {
		// 并发下已被别的路径终结：重读返回。
		if row, err = s.load(ctx, operator, taskID); err != nil {
			return nil, err
		}
		if expected != 0 && row.AttemptID != expected {
			return nil, apperrors.Conflict("验证轮次已更新，请刷新")
		}
		return s.toView(row), nil
	}
	s.recordAudit(ctx, operator, row, row.AttemptID, model.SemanticVerificationCancel)
	return s.Get(ctx, operator, taskID)
}

// Retry 失败/不确定后再次触发取证（闭环第 3 阶段，判据 3）：
// 回到 pending、清空证据、attempt_id+1。
func (s *Service) Retry(ctx context.Context, operator *model.User, taskID uint64) (*View, error) {
	return s.RetryAttempt(ctx, operator, taskID, 0, "")
}

func (s *Service) RetryAttempt(ctx context.Context, operator *model.User, taskID uint64, expected int, action string) (*View, error) {
	row, err := s.load(ctx, operator, taskID)
	if err != nil {
		return nil, err
	}
	if expected != 0 && expected != row.AttemptID {
		return nil, apperrors.Conflict("验证轮次已更新，请刷新")
	}
	action = strings.TrimSpace(action)
	if len([]rune(action)) > 512 {
		return nil, apperrors.BadRequest("处置说明最多 512 字")
	}
	if action == "" {
		action = "再次取证"
	}
	switch row.Status {
	case model.VerifyStatusFailed, model.VerifyStatusInconclusive, model.VerifyStatusCanceled:
	default:
		return nil, apperrors.Conflict(
			"only failed/inconclusive/canceled verification tasks can be retried")
	}
	selectors, err := parseSelectors(row.SelectorsJSON)
	if err != nil {
		return nil, err
	}
	for _, sel := range selectors {
		if err := sel.Validate(); err != nil {
			return nil, apperrors.BadRequest("create a new verification with an explicit target")
		}
	}
	agent, err := s.agents.GetByID(ctx, row.AgentID)
	if err != nil || agent.ProjectID != row.ProjectID || agent.AgentUUID != row.ResourceID {
		return nil, apperrors.Conflict("verification target is no longer in this project")
	}
	thresholds, err := parseThresholds(row.ThresholdsJSON)
	if err != nil {
		return nil, err
	}
	if !coversAlert(row.CaseRef, selectors, thresholds) {
		return nil, apperrors.BadRequest("create a new alert verification with one threshold per selected aggregate")
	}
	if err = validateAlertBinding(ctx, agent, row.CaseRef, row.DiagnosisTaskID, selectors); err != nil {
		return nil, err
	}
	snapshot, err := json.Marshal(s.toView(row))
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "archive verification attempt failed", err)
	}
	ok, err := s.tasks.Retry(ctx, row, string(snapshot), action, operator.ID, operatorName(operator), s.now())
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "retry verification task failed", err)
	}
	if !ok {
		return nil, apperrors.Conflict("verification task state changed, reload and retry")
	}
	s.recordAudit(ctx, operator, row, row.AttemptID+1, model.SemanticVerificationRetry)
	return s.Get(ctx, operator, taskID)
}

// load 读取并校验项目可见性。
func (s *Service) load(ctx context.Context, operator *model.User, taskID uint64,
) (*model.VerificationTask, error) {
	row, err := s.tasks.GetByID(ctx, taskID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("verification task not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if _, err := s.projects.Get(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	return row, nil
}

// ---- worker（后台采样与判定）----

// RunWorker 周期驱动验证任务：采基线 → 到点采验证窗 → 判定落证据。
// 随 ctx 退出；状态推进全部 CAS（并发 worker 只有一个推进成功）。
func (s *Service) RunWorker(ctx context.Context, logger interface {
	Info(msg string, keysAndValues ...any)
	Warn(msg string, keysAndValues ...any)
}) {
	interval := workerInterval()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.StepOnce(ctx); err != nil {
				logger.Warn("verification worker step failed", "error", err.Error())
			}
		}
	}
}

// StepOnce 单轮驱动（测试直接调用）：
//  1. pending → 采基线窗 → running（锚定验证窗起点）；
//  2. running 且验证窗完整走完 → 采验证窗 → 判定 → 终态 + 结构化证据。
//
// 窗口语义（issue #117）：基线窗 = [baseline_at-window, baseline_at)
// （半开），验证窗 = [verify_at, verify_at+window)（verify_at = 基线采样
// 时刻 + verify_after，为验证窗起点锚）。后窗不复用基线样本，边界点只
// 归属一个窗口；判定只看窗口终点，worker 迟到/重试复现同一采样范围。
func (s *Service) StepOnce(ctx context.Context) error {
	now := s.now()
	through, err := s.tasks.WorkerMaxID(ctx)
	if err != nil {
		return err
	}
	var firstErr error
	for after := uint64(0); after < through; {
		rows, err := s.tasks.WorkAfter(ctx, now, after, through, workerBatch)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			after = row.ID
			if row.Status == model.VerifyStatusPending {
				err = s.sampleBaseline(ctx, row, now)
			} else {
				err = s.sampleVerifyAndFinish(ctx, row, now)
			}
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// sampleBaseline 采修复前基线窗并推进到 running（CAS）。
func (s *Service) sampleBaseline(ctx context.Context, row *model.VerificationTask,
	now time.Time,
) error {
	selectors, err := parseSelectors(row.SelectorsJSON)
	if err != nil {
		return err
	}
	scoped := false
	for _, sel := range selectors {
		if err := sel.Validate(); err != nil {
			return s.endPending(ctx, row, selectors, nil, now, "legacy task has no valid target")
		}
		scoped = scoped || sel.TargetLabel != ""
	}
	from := now.Add(-time.Duration(row.BaselineWindowSec) * time.Second)
	summaries, err := s.sampleWindow(ctx, row, from, now)
	if err != nil {
		// 查询面错误：保留 pending 下轮重试（与「窗口无数据」区分，issue #117）。
		return err
	}
	// 基线窗完全无样本：节点可能尚未上报。保持 pending 等数据（下轮重采），
	// 不用空基线锚定整个任务——否则判定时必然 inconclusive 且浪费一轮窗口。
	if scoped && !targetsReady(selectors, summaries) {
		if now.Before(row.UpdatedAt.Add(time.Duration(row.BaselineWindowSec) * time.Second)) {
			return nil
		}
		return s.endPending(ctx, row, selectors, summaries, now, "insufficient baseline samples for target")
	}
	if !anySamples(summaries) {
		return nil
	}
	// verify_at = 验证窗起点锚（基线采样时刻 + verify_after）；窗口终点 =
	// verify_at + verify_window_sec。存量在途行存的正是该值，无需迁移
	//（issue #117 兼容策略：worker 按「起点锚 + 窗长」解释即可）。
	verifyAt := now.Add(time.Duration(row.VerifyAfterSec) * time.Second)
	baseline, err := json.Marshal(summaries)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeInternalError, "encode verification baseline", err)
	}
	ok, err := s.tasks.MarkRunning(ctx, row.ID, row.AttemptID, string(baseline), now, verifyAt)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "mark verification running failed", err)
	}
	_ = ok // CAS 失败 = 并发 worker 已推进，跳过即可
	return nil
}

// sampleVerifyAndFinish 采修复后验证窗并判定落证据（CAS 终态）。
func (s *Service) sampleVerifyAndFinish(ctx context.Context, row *model.VerificationTask,
	now time.Time,
) error {
	// 锚定完整后窗：采样范围 [verify_at, verify_at+window)，与 worker 执行
	// 时刻无关（issue #117 首选语义）。窗口未走完时跳过——「采样期未满」
	// 不产生判定，到点后的「窗口缺数据」才落 inconclusive（两者区分）。
	end := row.VerifyAt.Add(time.Duration(row.VerifyWindowSec) * time.Second)
	if now.Before(end) {
		return nil
	}
	summaries, err := s.sampleWindow(ctx, row, *row.VerifyAt, end)
	if err != nil {
		// 查询面错误：保持 running 下轮重试，绝不以不完整数据判定。
		return err
	}
	var before map[string]Summary
	if err := json.Unmarshal([]byte(row.BaselineJSON), &before); err != nil {
		before = map[string]Summary{}
	}
	thresholds, err := parseThresholds(row.ThresholdsJSON)
	if err != nil {
		return err
	}
	evidenceID := NewEvidenceID(row.ID, now)
	evidence := Evaluate(evidenceID, now, thresholds, before, summaries)
	selectors, err := parseSelectors(row.SelectorsJSON)
	if err != nil {
		return err
	}
	if !coversAlert(row.CaseRef, selectors, thresholds) {
		// A legacy task may already be in progress with a partially covered
		// selector list. Its individual observations are still useful.
		evidence.Verdict = VerdictInconclusive
	}
	bindEvidence(&evidence, selectors)
	// 证据记录实际采样范围（issue #117 验收）：两个窗口均为半开 [From, To)。
	if row.BaselineAt != nil {
		evidence.BaselineWindow = Window{
			From: row.BaselineAt.Add(-time.Duration(row.BaselineWindowSec) * time.Second),
			To:   *row.BaselineAt,
		}
	}
	evidence.VerifyWindow = Window{From: *row.VerifyAt, To: end}

	status := model.VerifyStatusSucceeded
	switch evidence.Verdict {
	case VerdictFailed:
		status = model.VerifyStatusFailed
	case VerdictInconclusive:
		status = model.VerifyStatusInconclusive
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeInternalError, "encode verification evidence", err)
	}
	ok, err := s.tasks.Finish(ctx, row.ID, row.AttemptID, status, evidenceID,
		string(raw), verdictMessage(evidence), now)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "finish verification failed", err)
	}
	_ = ok // CAS 失败 = 并发 worker 已终结，跳过
	return nil
}

// sampleWindow 采半开窗口 [from, to) 内全部选择器的聚合。
//
// 底层为闭区间查询。把 [from, to) 换算到两种存储共同支持的毫秒精度。
// worker 经常在非整秒执行，直接减一秒会丢失窗口内最后一个采样点。
func (s *Service) sampleWindow(ctx context.Context, row *model.VerificationTask,
	from, to time.Time,
) (map[string]Summary, error) {
	selectors, err := parseSelectors(row.SelectorsJSON)
	if err != nil {
		return nil, err
	}
	// A re-registered or moved node must not provide evidence for the
	// original project/resource, even if the local numeric ID still exists.
	node, err := s.agents.GetByID(ctx, row.AgentID)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if node == nil || node.ProjectID != row.ProjectID || node.AgentUUID != row.ResourceID {
		return map[string]Summary{}, nil
	}
	queryFrom := from.Truncate(time.Millisecond)
	if queryFrom.Before(from) {
		queryFrom = queryFrom.Add(time.Millisecond)
	}
	queryTo := to.Add(-time.Nanosecond).Truncate(time.Millisecond)
	out := make(map[string]Summary, len(selectors))
	for _, sel := range selectors {
		summary, _, err := s.plane.Aggregate(ctx, row.ProjectID, row.AgentID, sel, queryFrom, queryTo)
		if err != nil {
			return nil, err
		}
		out[sel.Key()] = summary
	}
	return out, nil
}

// anySamples 任一选择器窗口内有样本时为 true。
func anySamples(summaries map[string]Summary) bool {
	for _, s := range summaries {
		if s.Count > 0 {
			return true
		}
	}
	return false
}

// ---- 视图与解析 ----

func (s *Service) toView(row *model.VerificationTask) *View {
	view := &View{
		Action: row.Action, AttemptStartedAt: row.AttemptStartedAt,
		CanceledByID: row.CanceledByID, CanceledByName: row.CanceledByName,
		ID: row.ID, ProjectID: row.ProjectID, AgentID: row.AgentID,
		ResourceID: row.ResourceID, CaseRef: row.CaseRef,
		DiagnosisTaskID: row.DiagnosisTaskID, Status: row.Status,
		BaselineWindowSec: row.BaselineWindowSec, VerifyWindowSec: row.VerifyWindowSec,
		VerifyAfterSec: row.VerifyAfterSec,
		BaselineAt:     row.BaselineAt, VerifyAt: row.VerifyAt,
		EvidenceID: row.EvidenceID, Message: row.Message, AttemptID: row.AttemptID,
		OperatorID: row.OperatorID, OperatorName: row.OperatorName,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, FinishedAt: row.FinishedAt,
	}
	if row.BaselineJSON != "" {
		_ = json.Unmarshal([]byte(row.BaselineJSON), &view.Baseline)
	}
	view.Selectors, _ = parseSelectors(row.SelectorsJSON)
	view.Thresholds, _ = parseThresholds(row.ThresholdsJSON)
	if row.EvidenceJSON != "" {
		var ev Evidence
		if err := json.Unmarshal([]byte(row.EvidenceJSON), &ev); err == nil {
			view.Evidence = &ev
		}
	}
	annotateView(view)
	return view
}

// parseSelectors 解析选择器列（坏数据返回空切片不炸视图）。
func parseSelectors(raw string) ([]Selector, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []Selector
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "selectors column corrupted", err)
	}
	return out, nil
}

// parseThresholds 解析阈值列。
func parseThresholds(raw string) ([]Threshold, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []Threshold
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "thresholds column corrupted", err)
	}
	return out, nil
}

// isVerifyTerminal 终态判定。
func isVerifyTerminal(status string) bool {
	switch status {
	case model.VerifyStatusSucceeded, model.VerifyStatusFailed,
		model.VerifyStatusInconclusive, model.VerifyStatusCanceled:
		return true
	}
	return false
}

// verdictMessage 证据 → 任务 message 摘要（控制台列表可读）。
func verdictMessage(ev Evidence) string {
	pass, fail, inconclusive := 0, 0, 0
	for _, m := range ev.Metrics {
		switch m.Verdict {
		case VerdictPass:
			pass++
		case VerdictFail:
			fail++
		default:
			inconclusive++
		}
	}
	return fmt.Sprintf("verdict=%s pass=%d fail=%d inconclusive=%d evidence=%s",
		ev.Verdict, pass, fail, inconclusive, ev.EvidenceID)
}

// Attribute the mutation to the caller, including a cancellation by a
// different responder. The committed attempt is known from the CAS. Loading
// the task again can already see a later attempt and a different operator.
func (s *Service) recordAudit(ctx context.Context, operator *model.User,
	row *model.VerificationTask, attempt int, semantic string,
) {
	if s.audit == nil || row == nil || operator == nil {
		return
	}
	detail, _ := json.Marshal(map[string]any{
		"human":      fmt.Sprintf("%s verification task %d", semantic, row.ID),
		"project_id": row.ProjectID, "agent_id": row.AgentID,
		"case_ref": row.CaseRef, "attempt_id": attempt,
	})
	entry := auditsvc.Entry{
		UserID: operator.ID, Username: operatorName(operator),
		Action: model.AuditActionWrite, Method: "POST",
		Path:     fmt.Sprintf("/api/v1/verification-tasks/%d", row.ID),
		ModuleID: "verify", ResourceType: "verification_task",
		ResourceID: fmt.Sprint(row.ID), Status: 200,
		ActorType: model.ActorTypeUser, ActorID: fmt.Sprint(operator.ID),
		SemanticAction: semantic, Detail: string(detail),
	}
	if sa, ok := authsvc.ServiceAccountFrom(ctx); ok && sa != nil {
		entry.ActorType = model.ActorTypeService
		entry.ActorID = fmt.Sprintf("svc:%d", sa.ID)
	} else if operator.ID == 0 {
		entry.ActorType = model.ActorTypeSystem
		entry.ActorID = operatorName(operator)
	}
	s.audit.Record(ctx, entry)
}

// operatorName 展示名优先（与 diagnosis 域同口径）。
func operatorName(user *model.User) string {
	if user == nil {
		return ""
	}
	if user.DisplayName != "" {
		return user.DisplayName
	}
	return user.Username
}

// truncate 收敛到列宽。
func truncate(text string, limit int) string {
	out, _ := stringx.TruncBytes(text, limit)
	return out
}

// positiveOr 正值透传，否则取缺省。
func positiveOr(v, fallback int) int {
	if v > 0 {
		return v
	}
	return fallback
}

// 默认窗口/间隔（conf 可覆盖，缺省见 conf.Verify）。
func defaultBaselineWindowSec() int {
	return confValue(func(c conf.Config) int { return c.Verify.BaselineWindowSec }, 600)
}
func defaultVerifyWindowSec() int {
	return confValue(func(c conf.Config) int { return c.Verify.VerifyWindowSec }, 600)
}
func defaultVerifyAfterSec() int {
	return confValue(func(c conf.Config) int { return c.Verify.VerifyAfterSec }, 300)
}
func workerInterval() time.Duration {
	sec := confValue(func(c conf.Config) int { return c.Verify.WorkerIntervalSec }, 15)
	if sec < 1 {
		sec = 1
	}
	return time.Duration(sec) * time.Second
}

// confValue 读全局配置（未装配时用缺省，测试安全）。
func confValue(get func(conf.Config) int, fallback int) int {
	if conf.GlobalConfig == nil {
		return fallback
	}
	if v := get(*conf.GlobalConfig); v > 0 {
		return v
	}
	return fallback
}

// History authorizes the alert before looking up any live or prior attempts.
func (s *Service) History(ctx context.Context, operator *model.User, alertID uint64, page, pageSize int) ([]*View, int64, error) {
	if operator == nil {
		return nil, 0, apperrors.Unauthorized("login required")
	}
	a, err := dao.NewAlertRepository().GetInstance(ctx, alertID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, 0, apperrors.NotFound("alert not found")
	}
	if err != nil {
		return nil, 0, apperrors.Wrap(apperrors.CodeDBError, "load alert failed", err)
	}
	if _, err = s.projects.Get(ctx, operator, a.ProjectID); err != nil {
		return nil, 0, err
	}
	if page <= 0 || pageSize <= 0 || pageSize > maxListLimit || page > int(^uint(0)>>1)/pageSize {
		return nil, 0, apperrors.BadRequest("invalid history page")
	}
	rows, total, err := s.tasks.HistoryForAlert(ctx, a, pageSize, (page-1)*pageSize)
	if err != nil {
		return nil, 0, apperrors.Wrap(apperrors.CodeDBError, "load verification history failed", err)
	}
	out := make([]*View, 0, len(rows))
	for _, row := range rows {
		v := s.toView(&row.VerificationTask)
		if row.SnapshotJSON != "" {
			v = &View{}
			if err = json.Unmarshal([]byte(row.SnapshotJSON), v); err != nil {
				return nil, 0, apperrors.Wrap(apperrors.CodeInternalError, "invalid archived attempt", err)
			}
			annotateView(v)
		}
		v.Archived = row.SnapshotJSON != ""
		if v.ID != row.ID || v.AttemptID != row.SequenceID || v.ProjectID != a.ProjectID || v.AgentID != a.AgentID || v.ResourceID != a.ResourceID || v.CaseRef != fmt.Sprintf("alert:%d", a.ID) {
			return nil, 0, apperrors.Conflict("verification history scope mismatch")
		}
		out = append(out, v)
	}
	return out, total, nil
}
