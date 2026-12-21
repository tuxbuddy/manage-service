package vuln

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	async "github.com/oekit/concurrency/async"
	"github.com/oekit/logx"
	"github.com/oekit/pkg/stringx"
	"gorm.io/gorm"

	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	"github.com/tuxbuddy/manage-service/internal/app/plugindata"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// service.go — CVE 扫描编排（TuxBuddy#32 分期 1，issue #112）。
//
// 数据流：项目节点 → 各自 instance_packages 包清单 → (ecosystem, name,
// version) 批量匹配 OSV → 与存量 findings 对账（新增/续在/解决）。
// 全程 agent 零参与；开关（VULN_SCAN_ENABLED）关闭时不外呼、不产生任务，
// 列表/统计 API 不受开关影响。

// findingKey 是 finding 幂等键的字符串形态（与 uk_vuln_finding 对应）。
type findingKey struct {
	AgentID          uint64
	VulnerabilityID  string
	PackageName      string
	InstalledVersion string
}

func (k findingKey) String() string {
	return fmt.Sprintf("%d|%s|%s|%s", k.AgentID, k.VulnerabilityID, k.PackageName, k.InstalledVersion)
}

// Service 漏洞扫描领域服务。
type Service struct {
	agents    *dao.AgentRepository
	inventory *dao.InventoryRepository
	vulns     *dao.VulnRepository
	projects  *projectsvc.Service
	ops       *opssvc.Service
	client    *osvClient
	ocsa      *ocsaClient
	nowFn     func() time.Time
}

// NewService 构造服务（OSV 客户端按进程启动时的配置固化；改地址需重启）。
// ops 为修复下发的执行通道（package_install），nil 时回退自建实例
// （standalone 测试形态）。容忍 conf 未装载（services.Init 在部分测试装配序
// 里先于 conf 置位）：取零值 = 关闭 + 官方 OSV 地址兜底，ScanEnabled 走
// 调用时读取。
func NewService(ops *opssvc.Service) *Service {
	cfg := conf.VulnConfig{}
	if conf.GlobalConfig != nil {
		cfg = conf.GlobalConfig.Vuln
	}
	timeout := 30 * time.Second
	if cfg.RequestTimeoutSec > 0 {
		timeout = time.Duration(cfg.RequestTimeoutSec) * time.Second
	}
	if ops == nil {
		ops = opssvc.NewService()
	}
	ocsaTimeout := timeout
	return &Service{
		agents:    dao.NewAgentRepository(),
		inventory: dao.NewInventoryRepository(),
		vulns:     dao.NewVulnRepository(),
		projects:  projectsvc.NewService(),
		ops:       ops,
		client:    newOSVClient(cfg.OSVAPIURL, timeout),
		ocsa:      newOcsaClient(cfg.OcsaAPIURL, ocsaTimeout),
		nowFn:     time.Now,
	}
}

// ScanEnabled 返回扫描总开关当前值（每次读配置，热改重启后生效）。
func (s *Service) ScanEnabled() bool {
	return conf.GlobalConfig != nil && conf.GlobalConfig.Vuln.ScanEnabled
}

// RemediationEnabled 返回修复下发总开关当前值（VULN_REMEDIATION_ENABLED）。
func (s *Service) RemediationEnabled() bool {
	return conf.GlobalConfig != nil && conf.GlobalConfig.Vuln.RemediationEnabled
}

// OcsaEnabled 返回 OCSA 公告源接入开关当前值（VULN_OCSA_ENABLED）。
func (s *Service) OcsaEnabled() bool {
	return conf.GlobalConfig != nil && conf.GlobalConfig.Vuln.OcsaEnabled
}

// ListFindings 项目维度发现列表。
func (s *Service) ListFindings(ctx context.Context, operator *model.User, projectID uint64,
	severity, status string, agentID uint64, keyword string, page, pageSize int,
) ([]*model.VulnerabilityFinding, int64, int, int, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, 0, 0, 0, err
	}
	page, pageSize = paging.Normalize(page, pageSize, 50, 200)
	rows, total, err := s.vulns.ListForProject(ctx, projectID, dao.VulnFilter{
		Severity: strings.ToUpper(strings.TrimSpace(severity)),
		Status:   strings.ToLower(strings.TrimSpace(status)),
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
) ([]*model.VulnerabilityFinding, error) {
	agent, err := s.agents.GetByID(ctx, agentID)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, apperrors.NotFound("agent not found")
		}
		return nil, wrapDB(err)
	}
	if _, err := s.projects.Get(ctx, operator, agent.ProjectID); err != nil {
		return nil, err
	}
	rows, err := s.vulns.ListForAgent(ctx, agentID, onlyOpen, 200)
	if err != nil {
		return nil, wrapDB(err)
	}
	return rows, nil
}

// ---- 修复面（TuxBuddy#32 分期 2，issue #114）----

// vulnPackageNamePattern 与仓库域同名模式一致：修复下发的包名最终落到
// package_install 的 agent 端 shell 渲染，必须同口径校验。
var vulnPackageNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:+@/-]*$`)

// FixPlanItem 修复计划条目：一个待升级包聚合它关联的全部发现。
type FixPlanItem struct {
	PackageName      string   `json:"package_name"`
	InstalledVersion string   `json:"installed_version"`
	FixedVersions    []string `json:"fixed_versions"`
	CVEIDs           []string `json:"cve_ids"`
	FindingIDs       []uint64 `json:"finding_ids"`
}

// FixPlanView 节点修复计划预览（只读，不受 remediation 开关门控）。
type FixPlanView struct {
	AgentID uint64 `json:"agent_id"`
	// PackageManager 按节点 OS family 推导（dnf / apt-get），仅用于命令
	// 展示；实际下发走 ops package_install，包管理器由 agent 侧自检。
	PackageManager string         `json:"package_manager"`
	Items          []*FixPlanItem `json:"items"`
	// Command 是等价的预览命令（install 语义 = 取仓库内最新可用版本；
	// 固定版本依赖软件仓已同步到含修复的上游，见 docs/vuln.md）。
	Command string `json:"command"`
	// RemediationEnabled 修复下发总开关当前值。
	RemediationEnabled bool `json:"remediation_enabled"`
}

// FixPlan 生成节点修复计划：open 发现按包聚合、按 OS family 给出预览命令。
func (s *Service) FixPlan(ctx context.Context, operator *model.User, agentID uint64) (*FixPlanView, error) {
	agent, err := s.agents.GetByID(ctx, agentID)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, apperrors.NotFound("agent not found")
		}
		return nil, wrapDB(err)
	}
	if _, err := s.projects.Get(ctx, operator, agent.ProjectID); err != nil {
		return nil, err
	}
	rows, err := s.vulns.ListForAgent(ctx, agentID, true, 0)
	if err != nil {
		return nil, wrapDB(err)
	}
	byPackage := map[string]*FixPlanItem{}
	order := make([]string, 0, len(rows))
	for _, row := range rows {
		item, exists := byPackage[row.PackageName]
		if !exists {
			item = &FixPlanItem{
				PackageName:      row.PackageName,
				InstalledVersion: row.InstalledVersion,
				FixedVersions:    []string{},
				CVEIDs:           []string{},
				FindingIDs:       []uint64{},
			}
			byPackage[row.PackageName] = item
			order = append(order, row.PackageName)
		}
		if row.FixedVersion != "" && !containsStr(item.FixedVersions, row.FixedVersion) {
			item.FixedVersions = append(item.FixedVersions, row.FixedVersion)
		}
		if row.CVEID != "" && !containsStr(item.CVEIDs, row.CVEID) {
			item.CVEIDs = append(item.CVEIDs, row.CVEID)
		}
		item.FindingIDs = append(item.FindingIDs, row.ID)
	}
	items := make([]*FixPlanItem, 0, len(order))
	for _, name := range order {
		items = append(items, byPackage[name])
	}
	manager := "apt-get"
	if rpmOSFamily(agent.OSFamily) {
		// rpm/dnf 系按族判定；deb 系与未识别 family 保守回落 apt-get。
		manager = "dnf"
	}
	names := append([]string(nil), order...)
	command := ""
	if len(names) > 0 {
		command = fmt.Sprintf("%s install -y -- %s", manager, strings.Join(names, " "))
	}
	return &FixPlanView{
		AgentID:            agentID,
		PackageManager:     manager,
		Items:              items,
		Command:            command,
		RemediationEnabled: s.RemediationEnabled(),
	}, nil
}

// Remediate 对节点执行修复：把 finding 对应的包（去重）交给 ops
// package_install 下发。双门控：vuln.remediation_enabled 总开关 +
// 项目管理员权限（ops.Create 内再校验一次）；findingIDs 必须全部属于
// 该节点且为 open，防止跨节点/已解决发现混入下发清单。
func (s *Service) Remediate(ctx context.Context, operator *model.User, agentID uint64,
	findingIDs []uint64,
) (*opssvc.View, []string, error) {
	if !s.RemediationEnabled() {
		return nil, nil, apperrors.BadRequest(
			"vulnerability remediation is disabled; set vuln.remediation_enabled " +
				"(VULN_REMEDIATION_ENABLED=true) to enable")
	}
	agent, err := s.agents.GetByID(ctx, agentID)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil, apperrors.NotFound("agent not found")
		}
		return nil, nil, wrapDB(err)
	}
	if err := s.projects.RequireAdmin(ctx, operator, agent.ProjectID); err != nil {
		return nil, nil, err
	}
	rows, err := s.vulns.ListForAgent(ctx, agentID, true, 0)
	if err != nil {
		return nil, nil, wrapDB(err)
	}
	allowed := make(map[uint64]*model.VulnerabilityFinding, len(rows))
	for _, row := range rows {
		allowed[row.ID] = row
	}
	// 去重保序：同一包多发现只下发一次。
	packageNames := make([]string, 0, len(findingIDs))
	seen := map[string]bool{}
	for _, id := range findingIDs {
		row, ok := allowed[id]
		if !ok {
			return nil, nil, apperrors.BadRequest(fmt.Sprintf("finding %d is not an open finding of agent %d", id, agentID))
		}
		if seen[row.PackageName] {
			continue
		}
		if !vulnPackageNamePattern.MatchString(row.PackageName) {
			return nil, nil, apperrors.BadRequest("invalid package name: " + row.PackageName)
		}
		seen[row.PackageName] = true
		packageNames = append(packageNames, row.PackageName)
	}
	if len(packageNames) == 0 {
		return nil, nil, apperrors.BadRequest("no findings selected for remediation")
	}
	payload, _ := json.Marshal(map[string]any{"packages": packageNames, "action": "install"})
	task, err := s.ops.Create(ctx, operator, agent.ProjectID, model.OpsActionPackageInstall,
		[]uint64{agentID}, payload)
	if err != nil {
		return nil, nil, err
	}
	return task, packageNames, nil
}

// rpmOSFamily 判定节点是否 rpm/dnf 系（与仓库域预检族同一覆盖面）。
func rpmOSFamily(family string) bool {
	switch strings.ToLower(strings.TrimSpace(family)) {
	case "rhel", "centos", "opencloudos", "rocky", "almalinux", "alma", "kylin", "fedora":
		return true
	}
	return false
}

// containsStr 字符串切片包含判定（计划聚合去重用，量级 <200）。
func containsStr(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

// SummaryView 项目漏洞概览：严重度分布 + 最近扫描状态。
type SummaryView struct {
	SeverityCounts map[string]int64 `json:"severity_counts"`
	OpenTotal      int64            `json:"open_total"`
	ScanEnabled    bool             `json:"scan_enabled"`
	// RemediationEnabled 修复下发总开关当前值（前端控制修复入口可用性）。
	RemediationEnabled bool               `json:"remediation_enabled"`
	LastRun            *model.VulnScanRun `json:"last_run,omitempty"`
}

// Summary 项目概览（页面统计卡 + 扫描横幅）。
func (s *Service) Summary(ctx context.Context, operator *model.User, projectID uint64) (*SummaryView, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	counts, err := s.vulns.SummaryBySeverity(ctx, projectID)
	if err != nil {
		return nil, wrapDB(err)
	}
	last, err := s.vulns.LastRun(ctx, projectID)
	if err != nil {
		return nil, wrapDB(err)
	}
	open := int64(0)
	for _, count := range counts {
		open += count
	}
	return &SummaryView{
		SeverityCounts: counts,
		OpenTotal:      open,
		ScanEnabled:    s.ScanEnabled(),
		LastRun:        last,

		RemediationEnabled: s.RemediationEnabled(),
	}, nil
}

// ListScans 扫描历史。
func (s *Service) ListScans(ctx context.Context, operator *model.User, projectID uint64, limit int) (
	[]*model.VulnScanRun, error,
) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	rows, err := s.vulns.ListRuns(ctx, projectID, limit)
	if err != nil {
		return nil, wrapDB(err)
	}
	return rows, nil
}

// TriggerScan 手动触发一次项目扫描；同项目已有 running 任务时拒绝。
// 扫描异步执行（HTTP 请求只创建任务记录），返回任务记录供前端轮询。
func (s *Service) TriggerScan(ctx context.Context, operator *model.User, projectID uint64) (
	*model.VulnScanRun, error,
) {
	if !s.ScanEnabled() {
		return nil, apperrors.BadRequest(
			"vulnerability scanning is disabled; set vuln.scan_enabled (VULN_SCAN_ENABLED=true) to enable")
	}
	if err := s.projects.RequireAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	if last, err := s.vulns.LastRun(ctx, projectID); err != nil {
		return nil, wrapDB(err)
	} else if last != nil && last.Status == model.VulnScanRunning {
		return nil, apperrors.Conflict("a vulnerability scan is already running for this project")
	}
	run := &model.VulnScanRun{
		ProjectID: projectID, Trigger: "manual", Status: model.VulnScanRunning,
		StartedAt: s.nowFn().UTC(), CreatedAt: s.nowFn().UTC(),
	}
	if err := s.vulns.CreateRun(ctx, run); err != nil {
		return nil, wrapDB(err)
	}
	// 独立 context：HTTP 请求结束后扫描继续跑（结果落库，前端轮询任务记录）。
	scanCtx := context.Background()
	async.GoSafeLabeled(fmt.Sprintf("vuln-scan-%d", run.ID), func() { s.executeScan(scanCtx, run, "manual") })
	return run, nil
}

// RunScheduler 定时调度入口（bootstrap 拉起；enabled=false 或 interval<=0
// 时直接返回、不留 ticker）。热启用需重启进程。
func (s *Service) RunScheduler(ctx context.Context, logger logx.Logger) {
	var cfg conf.VulnConfig
	if conf.GlobalConfig != nil {
		cfg = conf.GlobalConfig.Vuln
	}
	if !cfg.ScanEnabled || cfg.ScanIntervalHours <= 0 {
		logger.Info("vuln scan scheduler disabled",
			"scan_enabled", cfg.ScanEnabled, "interval_hours", cfg.ScanIntervalHours)
		return
	}
	interval := time.Duration(cfg.ScanIntervalHours) * time.Hour
	logger.Info("vuln scan scheduler started", "interval", interval.String())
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
				logger.Error("vuln scheduler list projects failed", logx.ErrKey, err)
				continue
			}
			for _, projectID := range projectIDs {
				run, err := s.ScheduleScan(ctx, system, projectID)
				if err != nil {
					logger.Warn("vuln scheduled scan skipped", "project_id", projectID, logx.ErrKey, err)
					continue
				}
				// ScheduleScan 已同步执行完（定时路径不同步跑异步 goroutine，
				// 便于逐项目顺序执行、避免 N 个项目同时打 OSV）。
				logger.Info("vuln scheduled scan finished",
					"project_id", projectID, "run_id", run.ID, "status", run.Status)
			}
		}
	}
}

// ScheduleScan 定时触发的同步执行形态：同项目扫描中则跳过（调度器下一
// 周期再试），执行完返回终态记录。
func (s *Service) ScheduleScan(ctx context.Context, system *model.User, projectID uint64) (
	*model.VulnScanRun, error,
) {
	if !s.ScanEnabled() {
		return nil, apperrors.BadRequest("vulnerability scanning is disabled")
	}
	if last, err := s.vulns.LastRun(ctx, projectID); err != nil {
		return nil, wrapDB(err)
	} else if last != nil && last.Status == model.VulnScanRunning {
		return nil, apperrors.Conflict("a vulnerability scan is already running for this project")
	}
	run := &model.VulnScanRun{
		ProjectID: projectID, Trigger: "schedule", Status: model.VulnScanRunning,
		StartedAt: s.nowFn().UTC(), CreatedAt: s.nowFn().UTC(),
	}
	if err := s.vulns.CreateRun(ctx, run); err != nil {
		return nil, wrapDB(err)
	}
	s.executeScan(ctx, run, "schedule")
	return run, nil
}

// executeScan 扫描主流程：枚举节点 → 读清单 → OSV 匹配 → 对账 → 回填任务。
// 单节点失败不中断整轮（任务终态 partial/failed）。
func (s *Service) executeScan(ctx context.Context, run *model.VulnScanRun, trigger string) {
	logger := logx.Default()
	finish := func(status string, message string) {
		now := s.nowFn().UTC()
		truncated, _ := stringx.TruncBytes(message, 512)
		// 计数与终态一起落库：内存 struct 的增量只在扫描 goroutine 里可见，
		// 前端/测试读的是任务行（只写 status/message 会把计数丢在内存里）。
		fields := map[string]any{
			"status": status, "message": truncated, "finished_at": now,
			"agents_total": run.AgentsTotal, "agents_scanned": run.AgentsScanned,
			"agents_failed": run.AgentsFailed, "findings_new": run.FindingsNew,
			"findings_updated": run.FindingsUpdated, "findings_resolved": run.FindingsResolved,
		}
		if err := s.vulns.FinishRun(ctx, run.ID, fields); err != nil {
			logger.Error("vuln scan finish failed", "run_id", run.ID, logx.ErrKey, err)
		}
	}

	agents, err := s.agents.ListByProject(ctx, run.ProjectID)
	if err != nil {
		finish(model.VulnScanFailed, "list agents: "+err.Error())
		return
	}
	run.AgentsTotal = int32(len(agents))

	var cfg conf.VulnConfig
	if conf.GlobalConfig != nil {
		cfg = conf.GlobalConfig.Vuln
	}
	maxPackages := cfg.MaxPackagesPerAgent
	if maxPackages <= 0 {
		maxPackages = 2000
	}
	batchSize := cfg.QueryBatchSize
	if batchSize <= 0 || batchSize > 1000 {
		batchSize = 500
	}

	var (
		scanned, failed          int32
		newN, updatedN, resolved int32
		skipNotes                []string
	)
	for _, agent := range agents {
		if err := ctx.Err(); err != nil {
			finish(model.VulnScanFailed, "scan canceled: "+err.Error())
			return
		}
		packages, err := s.inventory.ListPackages(ctx, agent.ID, "")
		if err != nil {
			failed++
			skipNotes = append(skipNotes, fmt.Sprintf("%s(#%d): list packages failed", agent.Hostname, agent.ID))
			continue
		}
		if len(packages) == 0 {
			// 无清单不做对账：清单上报失败时把已有发现全部判 resolved 是误报。
			skipNotes = append(skipNotes, fmt.Sprintf("%s(#%d): empty inventory", agent.Hostname, agent.ID))
			continue
		}
		truncated := false
		if len(packages) > maxPackages {
			packages = packages[:maxPackages]
			truncated = true
		}

		ecosystem, ok := ecosystemFor(agent.OSFamily, agent.OSVersionID)
		var stats *agentScanStats
		switch {
		case ok:
			// OSV 源：ubuntu/debian/rocky/almalinux。
			stats, err = s.scanAgent(ctx, run, agent, ecosystem, packages, batchSize)
		case s.OcsaEnabled() && strings.EqualFold(strings.TrimSpace(agent.OSFamily), "opencloudos"):
			// OCSA 源（issue #113）：本地公告缓存匹配，不外呼；
			// 缓存过期先刷新（失败用旧缓存继续）。
			s.ensureOcsaFresh(ctx, logger)
			var advisories []*model.VulnAdvisory
			advisories, err = s.vulns.ListAdvisoriesByMajor(ctx, majorVersion(agent.OSVersionID))
			if err != nil {
				break
			}
			stats, err = s.scanAgentOCSA(ctx, run, agent, advisories, packages)
		default:
			skipNotes = append(skipNotes,
				fmt.Sprintf("%s(#%d): no source for %s/%s", agent.Hostname, agent.ID, agent.OSFamily, agent.OSVersionID))
			continue
		}
		if err != nil {
			failed++
			skipNotes = append(skipNotes, fmt.Sprintf("%s(#%d): %v", agent.Hostname, agent.ID, err))
			continue
		}
		if truncated {
			stats.note = fmt.Sprintf("%d packages truncated", maxPackages)
		}
		scanned++
		newN += stats.found
		updatedN += stats.updated
		resolved += stats.resolved
		if stats.note != "" {
			skipNotes = append(skipNotes, fmt.Sprintf("%s(#%d): %s", agent.Hostname, agent.ID, stats.note))
		}
	}

	run.AgentsScanned = scanned
	run.AgentsFailed = failed
	run.FindingsNew = newN
	run.FindingsUpdated = updatedN
	run.FindingsResolved = resolved
	message := strings.Join(skipNotes, "; ")
	switch {
	case failed > 0 && scanned == 0:
		finish(model.VulnScanFailed, message)
	case failed > 0:
		finish(model.VulnScanPartial, message)
	default:
		finish(model.VulnScanSuccess, message)
	}
}

// agentScanStats 单节点扫描差量。
type agentScanStats struct {
	found    int32
	updated  int32
	resolved int32
	note     string
}

// scanAgent 匹配单节点并完成对账；err 只在 OSV 调用/落库失败时返回。
func (s *Service) scanAgent(ctx context.Context, run *model.VulnScanRun, agent *model.Agent,
	ecosystem string, packages []*model.InstancePackage, batchSize int,
) (*agentScanStats, error) {
	// 只匹配 rpm/deb 两类清单（source 由采集侧标注），避免混入无法判生态的行。
	queries := make([]osvQuery, 0, len(packages))
	pkgByIndex := make([]*model.InstancePackage, 0, len(packages))
	for _, pkg := range packages {
		if pkg.Source != model.PackageFormatRPM && pkg.Source != model.PackageFormatDEB {
			continue
		}
		queries = append(queries, osvQuery{
			Package: osvPackage{Name: pkg.Name, Ecosystem: ecosystem},
			Version: packageVersion(pkg.Version, pkg.Release),
		})
		pkgByIndex = append(pkgByIndex, pkg)
	}
	now := s.nowFn().UTC()
	candidates := make(map[findingKey]*model.VulnerabilityFinding)
	for start := 0; start < len(queries); start += batchSize {
		end := start + batchSize
		if end > len(queries) {
			end = len(queries)
		}
		results, err := s.client.QueryBatch(ctx, queries[start:end])
		if err != nil {
			return nil, err
		}
		for i, vulns := range results {
			pkg := pkgByIndex[start+i]
			for _, vuln := range vulns {
				key := findingKey{agent.ID, vuln.ID, pkg.Name, packageVersion(pkg.Version, pkg.Release)}
				if _, exists := candidates[key]; exists {
					continue
				}
				aliases, _ := json.Marshal(vuln.Aliases)
				candidates[key] = &model.VulnerabilityFinding{
					ProjectID: run.ProjectID, AgentID: agent.ID,
					VulnerabilityID: vuln.ID, CVEID: cveAlias(vuln),
					AliasesJSON:      string(aliases),
					Summary:          strings.TrimSpace(vuln.Summary),
					Severity:         normalizeSeverity(vuln),
					PackageName:      pkg.Name,
					InstalledVersion: key.InstalledVersion,
					FixedVersion:     fixedVersionFor(vuln, ecosystem, pkg.Name),
					Arch:             pkg.Arch,
					Ecosystem:        ecosystem, Source: "osv",
					Status:      model.VulnStatusOpen,
					FirstSeenAt: now, LastSeenAt: now, CreatedAt: now, UpdatedAt: now,
				}
			}
		}
	}

	return s.reconcileFindings(ctx, agent.ID, "osv", candidates, now)
}

// reconcileFindings 候选集与存量 open 发现对账（OSV/OCSA/插件共用）：
// 按 source 隔离——只对账同来源的存量行，新增插入、仍在刷 last_seen、
// 消失 resolved；其它来源的发现保持不变。
func (s *Service) reconcileFindings(ctx context.Context, agentID uint64, source string,
	candidates map[findingKey]*model.VulnerabilityFinding, now time.Time,
) (*agentScanStats, error) {
	existing, err := s.vulns.OpenFindingsByAgentSource(ctx, agentID, source)
	if err != nil {
		return nil, wrapDB(err)
	}
	existingByKey := make(map[findingKey]*model.VulnerabilityFinding, len(existing))
	for _, row := range existing {
		existingByKey[findingKey{row.AgentID, row.VulnerabilityID, row.PackageName, row.InstalledVersion}] = row
	}

	stats := &agentScanStats{}
	var insertRows []*model.VulnerabilityFinding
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
	for key, row := range existingByKey {
		if _, still := candidates[key]; !still {
			resolveIDs = append(resolveIDs, row.ID)
			stats.resolved++
		}
	}
	if err := s.vulns.CreateFindings(ctx, insertRows); err != nil {
		return nil, wrapDB(err)
	}
	if err := s.vulns.TouchFindings(ctx, touchIDs, now); err != nil {
		return nil, wrapDB(err)
	}
	if err := s.vulns.ResolveFindings(ctx, resolveIDs, now); err != nil {
		return nil, wrapDB(err)
	}
	return stats, nil
}

// scanAgentOCSA 本地公告匹配（issue #113）：包名/架构/主版本一致且
// installed < fixed（rpmvercmp）即命中；对账与 OSV 源共用 reconcileFindings。
func (s *Service) scanAgentOCSA(ctx context.Context, run *model.VulnScanRun, agent *model.Agent,
	advisories []*model.VulnAdvisory, packages []*model.InstancePackage,
) (*agentScanStats, error) {
	now := s.nowFn().UTC()
	candidates := make(map[findingKey]*model.VulnerabilityFinding)
	for _, pkg := range packages {
		// OCSA 公告只覆盖 rpm 系包。
		if pkg.Source != model.PackageFormatRPM {
			continue
		}
		advisory := matchAdvisories(advisories, agent.OSVersionID, pkg.Name, pkg.Version, pkg.Release, pkg.Arch)
		if advisory == nil {
			continue
		}
		key := findingKey{agent.ID, advisory.SAID, pkg.Name, packageVersion(pkg.Version, pkg.Release)}
		if _, exists := candidates[key]; exists {
			continue
		}
		candidates[key] = &model.VulnerabilityFinding{
			ProjectID: run.ProjectID, AgentID: agent.ID,
			VulnerabilityID: advisory.SAID, CVEID: advisory.CVEID,
			Summary:          advisory.Summary,
			Severity:         advisory.Severity,
			PackageName:      pkg.Name,
			InstalledVersion: key.InstalledVersion,
			FixedVersion:     advisoryVersionString(advisory.Epoch, advisory.FixedVersion, advisory.FixedRelease),
			Arch:             pkg.Arch,
			Ecosystem:        advisory.ProductID, Source: "ocsa",
			Status:      model.VulnStatusOpen,
			FirstSeenAt: now, LastSeenAt: now, CreatedAt: now, UpdatedAt: now,
		}
	}
	return s.reconcileFindings(ctx, agent.ID, "ocsa", candidates, now)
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

// IngestPluginFindings 接收 vuln-scanner 插件（data_type=44）上报的一次
// 扫描全量发现：按 agent 归属落 findings（source=plugin-trivy）并与存量
// 对账——不在最新批次里的旧发现自动 resolved（TuxBuddy#32 分期 4，#123）。
// 返回入库条数。上限 2000 与 plugindata 解码侧一致。
func (s *Service) IngestPluginFindings(ctx context.Context, agentID uint64,
	findings []plugindata.VulnPluginFinding,
) (int, error) {
	agent, err := s.agents.GetByID(ctx, agentID)
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return 0, apperrors.NotFound("agent not found")
		}
		return 0, wrapDB(err)
	}
	if len(findings) > 2000 {
		findings = findings[:2000]
	}
	now := s.nowFn().UTC()
	candidates := make(map[findingKey]*model.VulnerabilityFinding, len(findings))
	for _, item := range findings {
		key := findingKey{agentID, item.VulnerabilityID, item.PackageName, item.InstalledVersion}
		if _, exists := candidates[key]; exists {
			continue
		}
		candidates[key] = &model.VulnerabilityFinding{
			ProjectID: agent.ProjectID, AgentID: agentID,
			VulnerabilityID: item.VulnerabilityID, CVEID: item.CVEID,
			Summary:          strings.TrimSpace(item.Title),
			Severity:         severityBucket(item.Severity),
			PackageName:      item.PackageName,
			InstalledVersion: item.InstalledVersion,
			FixedVersion:     item.FixedVersion,
			Ecosystem:        item.Ecosystem, Source: "plugin-trivy",
			Status:      model.VulnStatusOpen,
			FirstSeenAt: now, LastSeenAt: now, CreatedAt: now, UpdatedAt: now,
		}
	}
	stats, err := s.reconcileFindings(ctx, agentID, "plugin-trivy", candidates, now)
	if err != nil {
		return 0, err
	}
	return int(stats.found), nil
}
