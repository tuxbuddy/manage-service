package baseline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	async "github.com/oekit/concurrency/async"
	"github.com/oekit/logx"
	"github.com/oekit/pkg/stringx"
	"gorm.io/gorm"

	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// service.go — 安全基线扫描编排（安全防护 epic 一期，TuxBuddy#35，
// manage-service#116）。
//
// 与漏洞扫描（#112 控制面集中匹配）不同：基线扫描在节点侧执行
// （baseline-scanner 插件，manage-agent#126）。控制面职责 = 触发 + 对账：
//
//   - 触发 = ops plugin_action {plugin, action: run, timeout_sec}（复用现有
//     ops 扇出/租约/回执，agent 协议零新增）；手动触发异步步进（run 行
//     running → 随 ops 任务终态落 success/partial/failed），定时调度
//     （RunScheduler）同步逐项目步进，均与 vuln 同语义。
//   - 发现 = 插件 data_type=45 上报（attr.engine 标记本轮引擎），按
//     (agent_id, baseline_id, engine) 对账：新增插入、仍在刷 last_seen、
//     缺席 resolved。**空批次 = 该引擎全量清白**（插件扫描全过时推 "[]"，
//     attr.engine 标明引擎）→ 引擎范围内全量 resolved；无引擎归属的空
//     载荷跳过对账（无法圈定范围，宁可保守——误清空比漏清空更糟，与
//     包清单空清单保护同哲学）。
//
// 开关（baseline.scan_enabled）关闭时零任务零外呼；列表/统计 API 无害常开。

// PluginName 与插件清单 name 逐字一致（datachan 原样转发插件自编码帧；
// vuln-scanner 的拼写分裂是存量教训）。
const PluginName = "baseline-scanner"

// pluginPayloadTimeoutSec 下发插件动作的节点侧执行窗口（秒）——oscap 全量
// CIS 可达 10-30 分钟，与插件清单 timeout 上限（7200）同量级。
const pluginPayloadTimeoutSec = 7200

// runWaitTimeout 触发后等待 ops 任务终态的上限（超时按 partial 落终态，
// 说明节点侧扫描仍在进行或租约丢失——发现仍会经 data_type=45 到账）。
const (
	runPollInterval = 15 * time.Second
	runWaitTimeout  = 90 * time.Minute
)

// baselineKey 是基线发现幂等键的字符串形态（与 uk_baseline_finding 对应）。
type baselineKey struct {
	AgentID    uint64
	BaselineID string
	Engine     string
}

func (k baselineKey) String() string {
	return fmt.Sprintf("%d|%s|%s", k.AgentID, k.BaselineID, k.Engine)
}

// Service 安全基线领域服务。
type Service struct {
	agents    *dao.AgentRepository
	baselines *dao.BaselineRepository
	projects  *projectsvc.Service
	ops       *opssvc.Service
	nowFn     func() time.Time
}

// NewService 构造服务（ops 为触发通道 plugin_action，nil 时回退自建实例，
// standalone 测试形态）。容忍 conf 未装载：取零值 = 关闭。
func NewService(ops *opssvc.Service) *Service {
	if ops == nil {
		ops = opssvc.NewService()
	}
	return &Service{
		agents:    dao.NewAgentRepository(),
		baselines: dao.NewBaselineRepository(),
		projects:  projectsvc.NewService(),
		ops:       ops,
		nowFn:     time.Now,
	}
}

// ScanEnabled 返回扫描总开关当前值（每次读配置，热改重启后生效）。
func (s *Service) ScanEnabled() bool {
	return conf.GlobalConfig != nil && conf.GlobalConfig.Baseline.ScanEnabled
}

// SummaryView 项目基线概览（severity/engine 双维计数 + 开关与最近扫描）。
type SummaryView struct {
	SeverityCounts map[string]int64       `json:"severity_counts"`
	EngineCounts   map[string]int64       `json:"engine_counts"`
	OpenTotal      int64                  `json:"open_total"`
	ScanEnabled    bool                   `json:"scan_enabled"`
	LastRun        *model.BaselineScanRun `json:"last_run,omitempty"`
}

// normalizeBaselineSeverity 把插件上报的 severity 归一到模型约定四档
// （HIGH/MEDIUM/LOW/UNKNOWN，基线扫描不产生 CRITICAL；大小写/同义词容忍）。
func normalizeBaselineSeverity(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "critical", "high", "important":
		return "HIGH"
	case "moderate", "medium":
		return "MEDIUM"
	case "low":
		return "LOW"
	}
	return "UNKNOWN"
}

// engineCountsOpenTotal 汇总 open 总数。
func engineCountsOpenTotal(counts map[string]int64) int64 {
	open := int64(0)
	for _, count := range counts {
		open += count
	}
	return open
}

// ListFindings 项目维度发现列表。
func (s *Service) ListFindings(ctx context.Context, operator *model.User, projectID uint64,
	severity, status, engine string, agentID uint64, keyword string, page, pageSize int,
) ([]*model.BaselineFinding, int64, int, int, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, 0, 0, 0, err
	}
	page, pageSize = paging.Normalize(page, pageSize, 50, 200)
	rows, total, err := s.baselines.ListForProject(ctx, projectID, dao.BaselineFilter{
		Severity: strings.ToUpper(strings.TrimSpace(severity)),
		Status:   strings.ToLower(strings.TrimSpace(status)),
		Engine:   strings.ToLower(strings.TrimSpace(engine)),
		AgentID:  agentID, Keyword: keyword, Page: page, PageSize: pageSize,
	})
	if err != nil {
		return nil, 0, 0, 0, wrapDB(err)
	}
	return rows, total, page, pageSize, nil
}

// ListAgentFindings 节点维度发现列表（实例详情复用；项目可见性按 operator）。
func (s *Service) ListAgentFindings(ctx context.Context, operator *model.User, agentID uint64,
	onlyOpen bool,
) ([]*model.BaselineFinding, error) {
	agent, err := s.agents.GetByID(ctx, agentID)
	if err != nil {
		return nil, wrapDB(err)
	}
	if _, err := s.projects.Get(ctx, operator, agent.ProjectID); err != nil {
		return nil, err
	}
	rows, err := s.baselines.ListForAgent(ctx, agentID, onlyOpen, 0)
	if err != nil {
		return nil, wrapDB(err)
	}
	return rows, nil
}

// Summary 项目基线概览（不受扫描开关影响）。
func (s *Service) Summary(ctx context.Context, operator *model.User, projectID uint64) (
	*SummaryView, error,
) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	counts, err := s.baselines.SummaryBySeverity(ctx, projectID)
	if err != nil {
		return nil, wrapDB(err)
	}
	engineCounts, err := s.baselines.SummaryByEngine(ctx, projectID)
	if err != nil {
		return nil, wrapDB(err)
	}
	last, err := s.baselines.LastRun(ctx, projectID)
	if err != nil {
		return nil, wrapDB(err)
	}
	return &SummaryView{
		SeverityCounts: counts,
		EngineCounts:   engineCounts,
		OpenTotal:      engineCountsOpenTotal(counts),
		ScanEnabled:    s.ScanEnabled(),
		LastRun:        last,
	}, nil
}

// ListScans 扫描历史。
func (s *Service) ListScans(ctx context.Context, operator *model.User, projectID uint64, limit int) (
	[]*model.BaselineScanRun, error,
) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	rows, err := s.baselines.ListRuns(ctx, projectID, limit)
	if err != nil {
		return nil, wrapDB(err)
	}
	return rows, nil
}

// TriggerScan 手动触发一次项目基线扫描；同项目已有 running 任务时拒绝。
// 异步步进：HTTP 请求只落 run 行并下发 ops 触发，终态随任务回执回填
// （前端轮询扫描记录）。
func (s *Service) TriggerScan(ctx context.Context, operator *model.User, projectID uint64) (
	*model.BaselineScanRun, error,
) {
	if !s.ScanEnabled() {
		return nil, apperrors.BadRequest(
			"baseline scanning is disabled; set baseline.scan_enabled (BASELINE_SCAN_ENABLED=true) to enable")
	}
	if err := s.projects.RequireAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	if last, err := s.baselines.LastRun(ctx, projectID); err != nil {
		return nil, wrapDB(err)
	} else if last != nil && last.Status == model.BaselineScanRunning {
		return nil, apperrors.Conflict("a baseline scan is already running for this project")
	}
	run := &model.BaselineScanRun{
		ProjectID: projectID, Trigger: "manual", Status: model.BaselineScanRunning,
		StartedAt: s.nowFn().UTC(), CreatedAt: s.nowFn().UTC(),
	}
	if err := s.baselines.CreateRun(ctx, run); err != nil {
		return nil, wrapDB(err)
	}
	// 独立 context：HTTP 请求结束后扫描继续步进（结果落库，前端轮询任务记录）。
	scanCtx := context.Background()
	async.GoSafeLabeled(fmt.Sprintf("baseline-scan-%d", run.ID), func() { s.executeScan(scanCtx, run, "manual", operator) })
	return run, nil
}

// RunScheduler 定时调度入口（bootstrap 拉起；enabled=false 或 interval<=0
// 时直接返回、不留 ticker）。热启用需重启进程。
func (s *Service) RunScheduler(ctx context.Context, logger logx.Logger) {
	var cfg conf.BaselineConfig
	if conf.GlobalConfig != nil {
		cfg = conf.GlobalConfig.Baseline
	}
	if !cfg.ScanEnabled || cfg.ScanIntervalHours <= 0 {
		logger.Info("baseline scan scheduler disabled",
			"scan_enabled", cfg.ScanEnabled, "interval_hours", cfg.ScanIntervalHours)
		return
	}
	interval := time.Duration(cfg.ScanIntervalHours) * time.Hour
	logger.Info("baseline scan scheduler started", "interval", interval.String())
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// 系统操作者（与仓库定时同步的 scheduler 用户同语义）。
	system := &model.User{ID: 0, Username: "scheduler", IsSuperAdmin: true}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			projectIDs, err := s.agents.DistinctProjectIDs(ctx)
			if err != nil {
				logger.Error("baseline scheduler list projects failed", logx.ErrKey, err)
				continue
			}
			for _, projectID := range projectIDs {
				run, err := s.ScheduleScan(ctx, system, projectID)
				if err != nil {
					logger.Warn("baseline scheduled scan skipped", "project_id", projectID, logx.ErrKey, err)
					continue
				}
				logger.Info("baseline scheduled scan finished",
					"project_id", projectID, "run_id", run.ID, "status", run.Status)
			}
		}
	}
}

// ScheduleScan 定时触发的同步执行形态：同项目扫描中则跳过（调度器下一
// 周期再试），执行完返回终态记录。
func (s *Service) ScheduleScan(ctx context.Context, system *model.User, projectID uint64) (
	*model.BaselineScanRun, error,
) {
	if !s.ScanEnabled() {
		return nil, apperrors.BadRequest("baseline scanning is disabled")
	}
	if last, err := s.baselines.LastRun(ctx, projectID); err != nil {
		return nil, wrapDB(err)
	} else if last != nil && last.Status == model.BaselineScanRunning {
		return nil, apperrors.Conflict("a baseline scan is already running for this project")
	}
	run := &model.BaselineScanRun{
		ProjectID: projectID, Trigger: "schedule", Status: model.BaselineScanRunning,
		StartedAt: s.nowFn().UTC(), CreatedAt: s.nowFn().UTC(),
	}
	if err := s.baselines.CreateRun(ctx, run); err != nil {
		return nil, wrapDB(err)
	}
	s.executeScan(ctx, run, "schedule", system)
	return run, nil
}

// executeScan 触发主流程：枚举节点 → ops plugin_action 扇出（500/任务
// 上限分片）→ 轮询任务终态 → 回填 run。单任务失败不中断整轮（终态按
// 全部任务聚合 partial/failed）。
func (s *Service) executeScan(ctx context.Context, run *model.BaselineScanRun, trigger string,
	operator *model.User,
) {
	logger := logx.Default()
	finish := func(status string, message string) {
		now := s.nowFn().UTC()
		truncated, _ := stringx.TruncBytes(message, 512)
		fields := map[string]any{
			"status": status, "message": truncated, "finished_at": now,
			"ops_task_id":  run.OpsTaskID,
			"agents_total": run.AgentsTotal, "agents_scanned": run.AgentsScanned,
			"agents_failed": run.AgentsFailed,
		}
		if err := s.baselines.FinishRun(ctx, run.ID, fields); err != nil {
			logger.Error("baseline scan finish failed", "run_id", run.ID, logx.ErrKey, err)
		}
	}

	agentIDs, err := s.agents.AgentIDsByProject(ctx, run.ProjectID)
	if err != nil {
		finish(model.BaselineScanFailed, "list agents: "+err.Error())
		return
	}
	if len(agentIDs) == 0 {
		finish(model.BaselineScanFailed, "no agents in project")
		return
	}
	run.AgentsTotal = int32(len(agentIDs))

	payload, _ := json.Marshal(map[string]any{
		"plugin": PluginName, "action": "run", "timeout_sec": pluginPayloadTimeoutSec,
	})
	views, firstTaskID, err := s.dispatchPluginActions(ctx, operator, run.ProjectID, agentIDs, payload)
	if err != nil {
		finish(model.BaselineScanFailed, "dispatch plugin_action: "+err.Error())
		return
	}
	run.OpsTaskID = firstTaskID

	// 聚合等待全部任务终态（单节点扫描可达 10-30 分钟，超时按 partial
	// 落终态——发现仍会经 data_type=45 到账，run 行只反映触发面）。
	deadline := time.Now().Add(runWaitTimeout)
	for {
		if ctx.Err() != nil {
			finish(model.BaselineScanFailed, "scan canceled: "+ctx.Err().Error())
			return
		}
		done, scanned, failed, message := s.aggregateTaskViews(ctx, operator, views)
		run.AgentsScanned = scanned
		run.AgentsFailed = failed
		if done || time.Now().After(deadline) {
			status := model.BaselineScanSuccess
			switch {
			case failed > 0 && scanned > 0:
				status = model.BaselineScanPartial
			case failed > 0 && scanned == 0:
				status = model.BaselineScanFailed
			case !done:
				status = model.BaselineScanPartial
				message += "; wait timeout（节点侧扫描仍在进行，发现继续异步到账）"
			}
			if message != "" {
				message = "plugin_action: " + message
			}
			finish(status, message)
			return
		}
		select {
		case <-ctx.Done():
			finish(model.BaselineScanFailed, "scan canceled: "+ctx.Err().Error())
			return
		case <-time.After(runPollInterval):
		}
	}
}

// dispatchPluginActions 按 ops 单任务 500 节点上限分片下发 plugin_action，
// 返回任务视图列表与首个任务 ID（0 = 无）。
func (s *Service) dispatchPluginActions(ctx context.Context, operator *model.User,
	projectID uint64, agentIDs []uint64, payload []byte,
) ([]*opssvc.View, uint64, error) {
	const perTask = 500
	var views []*opssvc.View
	first := uint64(0)
	for start := 0; start < len(agentIDs); start += perTask {
		end := start + perTask
		if end > len(agentIDs) {
			end = len(agentIDs)
		}
		view, err := s.ops.Create(ctx, operator, projectID, model.OpsActionPlugin,
			agentIDs[start:end], payload)
		if err != nil {
			return views, first, err
		}
		if first == 0 {
			first = view.ID
		}
		views = append(views, view)
	}
	return views, first, nil
}

// aggregateTaskViews 轮询任务视图聚合目标态：返回是否全部终态、成功/失败
// 节点数与首个失败原因（有界）。
func (s *Service) aggregateTaskViews(ctx context.Context, operator *model.User,
	views []*opssvc.View,
) (done bool, scanned, failed int32, message string) {
	done = true
	for _, view := range views {
		latest, err := s.ops.Get(ctx, operator, view.ID)
		if err != nil {
			failed += int32(len(view.Targets))
			if message == "" {
				message = fmt.Sprintf("task #%d query failed: %v", view.ID, err)
			}
			done = false
			continue
		}
		switch latest.Status {
		case model.OpsTaskSuccess, model.OpsTaskPartialSuccess, model.OpsTaskFailed,
			model.OpsTaskCanceled, model.OpsTaskUnknown:
			// 终态（unknown 也视为到达可判停的稳定态）。
		default:
			done = false
		}
		for _, target := range latest.Targets {
			switch target.Status {
			case model.OpsTargetSuccess:
				scanned++
			case model.OpsTargetFailed, model.OpsTargetTimeout, model.OpsTargetCanceled,
				model.OpsTargetDenied, model.OpsTargetUnknown:
				failed++
				if message == "" {
					message = fmt.Sprintf("agent #%d: %s", target.AgentID, target.Status)
				}
			}
		}
	}
	return done, scanned, failed, message
}

// IngestPluginFindings 接收 baseline-scanner 插件（data_type=45）上报的
// 一次扫描全量发现：按 agent+engine 归属落 findings（source=plugin-baseline）
// 并做引擎范围对账（TuxBuddy#35 一期，#116）。attr.engine 是本轮扫描引擎
// （插件侧编码进 PluginData.Attr）；空批次 + engine 归属 = 该引擎全量清白。
// 返回入库条数。上限 1000 与 plugindata 解码侧一致。
func (s *Service) IngestPluginFindings(ctx context.Context, agentID uint64,
	attr map[string]string, findings []plugindata.BaselinePluginFinding,
) (int, error) {
	agent, err := s.agents.GetByID(ctx, agentID)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return 0, apperrors.NotFound("agent not found")
		}
		return 0, wrapDB(err)
	}
	if len(findings) > 1000 {
		findings = findings[:1000]
	}
	now := s.nowFn().UTC()
	candidates := make(map[baselineKey]*model.BaselineFinding, len(findings))
	engines := map[string]bool{}
	for _, item := range findings {
		engine := strings.ToLower(strings.TrimSpace(item.Engine))
		key := baselineKey{agentID, item.BaselineID, engine}
		if _, exists := candidates[key]; exists {
			continue
		}
		engines[engine] = true
		candidates[key] = &model.BaselineFinding{
			ProjectID: agent.ProjectID, AgentID: agentID,
			BaselineID:  item.BaselineID,
			Title:       strings.TrimSpace(item.Title),
			Severity:    normalizeBaselineSeverity(item.Severity),
			Engine:      engine,
			Remediation: strings.TrimSpace(item.Remediation),
			Category:    strings.TrimSpace(item.Category),
			Source:      "plugin-baseline",
			Status:      model.BaselineStatusOpen,
			FirstSeenAt: now, LastSeenAt: now, CreatedAt: now, UpdatedAt: now,
		}
	}
	if len(engines) == 0 {
		// 空批次：引擎归属来自 attr（插件对「扫描全过」推 []）。
		if engine := strings.ToLower(strings.TrimSpace(attr["engine"])); engine != "" {
			engines[engine] = true
		}
	}
	if len(engines) == 0 {
		// 无引擎归属：无法圈定对账范围，保守跳过（不误清空）。
		return 0, nil
	}
	stats, err := s.reconcileFindings(ctx, agentID, engines, candidates, now)
	if err != nil {
		return 0, err
	}
	return int(stats.found), nil
}

// baselineReconcileStats 单节点对账差量。
type baselineReconcileStats struct {
	found, updated, resolved int
}

// reconcileFindings 候选集与存量 open 发现按引擎范围对账：新增插入、仍在
// 刷 last_seen、范围外（本轮引擎未覆盖/已不再出现）resolved。
func (s *Service) reconcileFindings(ctx context.Context, agentID uint64, engines map[string]bool,
	candidates map[baselineKey]*model.BaselineFinding, now time.Time,
) (*baselineReconcileStats, error) {
	existing, err := s.baselines.OpenFindingsByAgent(ctx, agentID)
	if err != nil {
		return nil, wrapDB(err)
	}
	existingByKey := make(map[baselineKey]*model.BaselineFinding, len(existing))
	for _, row := range existing {
		existingByKey[baselineKey{row.AgentID, row.BaselineID, row.Engine}] = row
	}

	stats := &baselineReconcileStats{}
	var insertRows []*model.BaselineFinding
	var touchIDs, resolveIDs []uint64
	for key, candidate := range candidates {
		if row, exists := existingByKey[key]; exists {
			touchIDs = append(touchIDs, row.ID)
			stats.updated++
			continue
		}
		insertRows = append(insertRows, candidate)
		stats.found++
	}
	for _, row := range existing {
		if !engines[row.Engine] {
			// 本轮扫描未覆盖的引擎（插件单引擎执行）：不参与对账。
			continue
		}
		key := baselineKey{row.AgentID, row.BaselineID, row.Engine}
		if _, still := candidates[key]; !still {
			resolveIDs = append(resolveIDs, row.ID)
			stats.resolved++
		}
	}
	if err := s.baselines.CreateFindings(ctx, insertRows); err != nil {
		return nil, wrapDB(err)
	}
	if err := s.baselines.TouchFindings(ctx, touchIDs, now); err != nil {
		return nil, wrapDB(err)
	}
	if err := s.baselines.ResolveFindings(ctx, resolveIDs, now); err != nil {
		return nil, wrapDB(err)
	}
	return stats, nil
}

// wrapDB 统一把 DAO 错误转业务错误（与其它域一致，走 apperrors.WrapDB）。
func wrapDB(err error) error {
	if err == nil {
		return nil
	}
	if err == gorm.ErrRecordNotFound {
		return apperrors.NotFound("record not found")
	}
	return apperrors.WrapDB(err)
}
