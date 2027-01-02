// Package services 应用层服务装载点：进程内一次构造、两套传输（HTTP parity
// 与 legacy TCP 网关）共用同一实例集合。此前 handler/网关各自每请求
// NewService()：实例分裂使服务内状态互相看不见（repository 取消注册表、
// metric ClickHouse 单例等都为此打过补丁）。
package services

import (
	"context"

	"github.com/tuxbuddy/manage-service/internal/app/agent"
	agentreleasesvc "github.com/tuxbuddy/manage-service/internal/app/agentrelease"
	alertapp "github.com/tuxbuddy/manage-service/internal/app/alert"
	artifactsvc "github.com/tuxbuddy/manage-service/internal/app/artifact"
	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	baselineapp "github.com/tuxbuddy/manage-service/internal/app/baseline"
	bpftelemetry "github.com/tuxbuddy/manage-service/internal/app/bpftelemetry"
	commandsvc "github.com/tuxbuddy/manage-service/internal/app/command"
	diagnosisapp "github.com/tuxbuddy/manage-service/internal/app/diagnosis"
	evidencesvc "github.com/tuxbuddy/manage-service/internal/app/evidence"
	instancesvc "github.com/tuxbuddy/manage-service/internal/app/instance"
	jobsvc "github.com/tuxbuddy/manage-service/internal/app/job"
	k8ssvc "github.com/tuxbuddy/manage-service/internal/app/k8s"
	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	orgsvc "github.com/tuxbuddy/manage-service/internal/app/org"
	patchsvc "github.com/tuxbuddy/manage-service/internal/app/patch"
	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	relaysvc "github.com/tuxbuddy/manage-service/internal/app/relay"
	remediationsvc "github.com/tuxbuddy/manage-service/internal/app/remediation"
	resourcesvc "github.com/tuxbuddy/manage-service/internal/app/resource"
	selfupdatesvc "github.com/tuxbuddy/manage-service/internal/app/selfupdate"
	tasksvc "github.com/tuxbuddy/manage-service/internal/app/task"
	toptelemetry "github.com/tuxbuddy/manage-service/internal/app/toptelemetry"
	verifyapp "github.com/tuxbuddy/manage-service/internal/app/verify"
	vulnsvc "github.com/tuxbuddy/manage-service/internal/app/vuln"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
)

// Services 持有两套传输共用的领域服务实例集合。
type Services struct {
	Instance   *instancesvc.Service
	Agent      *agent.Service
	Artifact   *artifactsvc.Service
	Ops        *opssvc.Service
	Diagnosis  *diagnosisapp.Service
	Metric     *metricsvc.Service
	Org        *orgsvc.Service
	Audit      *auditsvc.Service
	Command    *commandsvc.Service
	Project    *projectsvc.Service
	PluginData *plugindata.Service
	BPF        *bpftelemetry.Service
	Task       *tasksvc.Service
	Resource   *resourcesvc.Service
	Alert      *alertapp.Service
	// SelfUpdate 自助升级控制面（manage-agent#38 M4）：清单发布 + 事件入账。
	SelfUpdate *selfupdatesvc.Service
	// AgentRelease 是 agent 自助升级（self-update）的清单/制品发布面（M5 发布脚本闭环）。
	AgentRelease *agentreleasesvc.Service
	// Verify 修复效果验证任务（issue #31，闭环第 8 阶段）。
	Verify *verifyapp.Service
	// K8s 节点侧 K8s 元数据摄入（manage-service#40：agent 只读采集 →
	// k8s.node / container.instance 资源行）。
	K8s *k8ssvc.Service
	// TopK 进程级 Top-K 指标序列（issue #54）：上报契约 / 高基数上限 /
	// Top-K 查询。
	TopK *toptelemetry.Service
	// Relay 中继节点配置（r31）：CRUD + 插件清单渲染/下发。
	Relay *relaysvc.Service
	// Vuln CVE 发现面（TuxBuddy#32 分期 1）：OSV 匹配 + 扫描调度（默认关）。
	Vuln *vulnsvc.Service
	// Baseline 安全基线面（TuxBuddy#35 一期）：ops plugin_action 触发 +
	// data_type=45 发现对账（默认关）。
	Baseline *baselineapp.Service
	// Job 作业中心：脚本 / Playbook / 目标选择器 / 调度 / 执行 / 危险规则。
	Job *jobsvc.Service
	// Patch 补丁管理：目录 / 基线 / 评估 / 治理计划 / 调度 / 风险。
	Patch *patchsvc.Service
	// Remediation 处置：待修复清单聚合 + 从清单/证据创建计划（复用 patch 域）。
	Remediation *remediationsvc.Service
	// Evidence 统一证据查询面：跨 patch / verification / diagnosis 的只读聚合。
	Evidence *evidencesvc.Service
}

var loaded *Services

// Init 构造并装载领域服务集合（进程内一次；读 conf.GlobalConfig）。
func Init() {
	agentSvc := agent.NewService()
	opsSvc := opssvc.NewService()
	artifactSvc := artifactsvc.NewService()
	alertSvc := alertapp.NewService()
	patchSvc := patchsvc.NewService(opsSvc)
	patchSvc.WithAssessmentAlerts(alertSvc)
	jobSvc := jobsvc.NewService(opsSvc, artifactSvc)
	jobSvc.WithScheduleAlerts(alertSvc)
	loaded = &Services{
		Instance:     instancesvc.NewService(),
		Agent:        agentSvc,
		Artifact:     artifactSvc,
		Ops:          opsSvc,
		Diagnosis:    diagnosisapp.NewService(),
		Metric:       metricsvc.NewService(),
		Org:          orgsvc.NewService(),
		Audit:        auditsvc.NewService(),
		Command:      commandsvc.NewService(),
		Project:      projectsvc.NewService(),
		PluginData:   plugindata.NewService(),
		BPF:          bpftelemetry.NewService(),
		Task:         tasksvc.NewService(),
		Resource:     resourcesvc.NewService(),
		Alert:        alertSvc,
		SelfUpdate:   selfupdatesvc.NewService(),
		AgentRelease: agentreleasesvc.NewService(),
		Verify:       verifyapp.NewService(),
		K8s:          k8ssvc.NewService(),
		TopK:         toptelemetry.NewService(),
		Relay:        relaysvc.NewService(agentSvc),
		Vuln:         vulnsvc.NewService(opsSvc),
		Baseline:     baselineapp.NewService(opsSvc),
		Job:          jobSvc,
		Patch:        patchSvc,
		Remediation:  remediationsvc.NewService(patchSvc),
		Evidence:     evidencesvc.NewService(),
	}
	// 内置资源 Provider 装配（#7 / #40）：agents（inventory → linux.host）
	// 与 k8s（节点侧只读采集 → k8s.node / container.instance）。幂等：
	// 进程内重复 Init 不重复注册。
	resourcesvc.RegisterBuiltinProviders()

	// bpf 遥测委托（issue #8）：插件数据入口按 data_type 分流后，41/42
	// 条目交给 BPF 服务入库。插件入口（HTTP + 旧 TCP 帧）共用同一委托。
	plugindata.SetTypedHandler(loaded.BPF)

	// 漏洞插件发现委托（data_type=44，manage-agent#123）：vuln-scanner 的
	// 全量发现按 agent 对账入库。显式传 ctx，生命周期随请求。
	plugindata.SetVulnFindingsHandler(
		func(ctx context.Context, agentID uint64, findings []plugindata.VulnPluginFinding) (int, error) {
			return loaded.Vuln.IngestPluginFindings(ctx, agentID, findings)
		})

	// 基线插件发现委托（data_type=45，manage-agent#126）：baseline-scanner
	// 的全量发现按 agent+engine 对账入库（attr.engine 标记本轮扫描引擎）。
	plugindata.SetBaselineFindingsHandler(
		func(ctx context.Context, agentID uint64, attr map[string]string,
			findings []plugindata.BaselinePluginFinding,
		) (int, error) {
			return loaded.Baseline.IngestPluginFindings(ctx, agentID, attr, findings)
		})

	// 统一 Task Domain 对账器装配（issue #3 / #9）：ops/diagnosis 域由
	// 各自 Service 直接实现（可注入节点侧状态查询）；command/repository
	// 域为库侧对账器（迟到回传收敛检查），节点结果 Outbox（manage-agent#3）
	// 落地后替换。
	tasksvc.RegisterReconciler(tasksvc.DomainOps, loaded.Ops)
	tasksvc.RegisterReconciler(tasksvc.DomainDiagnosis, loaded.Diagnosis)
	tasksvc.RegisterReconciler(tasksvc.DomainCommand,
		tasksvc.CommandReconciler(dao.NewActionRepository()))
	tasksvc.RegisterReconciler(tasksvc.DomainRepository,
		tasksvc.RepositoryReconciler(dao.NewTaskRepository()))
}

// Get 返回已装载集合（未装载 panic 即编程错误——装配序缺失当场暴露）。
func Get() *Services {
	return loaded
}
