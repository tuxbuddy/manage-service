// Package instance 实现实例/集群/资产清单域：集群 CRUD、资产概览、
// 节点软件包/补丁/插件/系统参数清单的上报与查询、批量导入导出。
//
// 说明：节点身份仍复用 agent 表（Agent 即实例），集群是项目内的分组。
package instance

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Service 实例/集群域服务。
type Service struct {
	clusters  *dao.ClusterRepository
	agents    *dao.AgentRepository
	inventory *dao.InventoryRepository
	repos     *dao.RepositoryRepository
	projects  *projectsvc.Service
}

func NewService() *Service {
	return &Service{
		clusters:  dao.NewClusterRepository(),
		agents:    dao.NewAgentRepository(),
		inventory: dao.NewInventoryRepository(),
		repos:     dao.NewRepositoryRepository(),
		projects:  projectsvc.NewService(),
	}
}

// ClusterView 集群视图。
type ClusterView struct {
	ID          uint64 `json:"id"`
	ProjectID   uint64 `json:"project_id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	AgentCount  int64  `json:"agent_count"`
	// CreatedBy 创建人 ID；CreatorName 由列表接口按 ID 回填（原版「创建人」列）。
	CreatedBy   uint64    `json:"created_by"`
	CreatorName string    `json:"creator_name,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// requireProjectAdmin 语义单源 projectsvc.RequireAdmin。
func (s *Service) requireProjectAdmin(ctx context.Context, operator *model.User, projectID uint64) error {
	return s.projects.RequireAdmin(ctx, operator, projectID)
}

// CreateCluster 创建集群。
func (s *Service) CreateCluster(ctx context.Context, operator *model.User, projectID uint64,
	name, description string,
) (*ClusterView, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, apperrors.BadRequest("cluster name is required")
	}
	if taken, err := s.clusters.NameTaken(ctx, projectID, name, 0); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "check cluster name failed", err)
	} else if taken {
		return nil, apperrors.Conflict("环境名称已存在")
	}
	cluster := &model.Cluster{ProjectID: projectID, Name: name, Description: strings.TrimSpace(description),
		CreatedBy: operator.ID}
	if err := s.clusters.Create(ctx, cluster); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create cluster failed", err)
	}
	counts, _ := s.agents.CountByCluster(ctx, cluster.ProjectID)
	view := s.toClusterView(cluster, counts[cluster.ID])
	// 创建响应也带上创建人名字，避免前端要等下一次列表刷新才能显示。
	if strings.TrimSpace(operator.DisplayName) != "" {
		view.CreatorName = operator.DisplayName
	} else {
		view.CreatorName = operator.Username
	}
	return view, nil
}

// ListClusters 列出项目下集群。
func (s *Service) ListClusters(ctx context.Context, operator *model.User, projectID uint64) ([]*ClusterView, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	bound, err := authsvc.ReadProject(ctx, authsvc.ScopeReadAgents)
	if err != nil {
		return nil, err
	}
	clusters, err := s.clusters.ListByProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list clusters failed", err)
	}
	views := make([]*ClusterView, 0, len(clusters))
	if bound != 0 {
		for _, c := range clusters {
			views = append(views, &ClusterView{ID: c.ID, ProjectID: c.ProjectID, Name: c.Name})
		}
		return views, nil
	}
	// 节点数一次聚合取回，替代此前每个集群一次 ListByProject 的 N+1。
	counts, _ := s.agents.CountByCluster(ctx, projectID)
	// 创建人用户名批量回填（同一个人只查一次）。
	userNames := map[uint64]string{}
	for _, cluster := range clusters {
		view := s.toClusterView(cluster, counts[cluster.ID])
		if cluster.CreatedBy > 0 {
			if name, ok := userNames[cluster.CreatedBy]; ok {
				view.CreatorName = name
			} else if user, userErr := dao.NewUserRepository().GetByID(ctx, cluster.CreatedBy); userErr == nil && user != nil {
				name = user.DisplayName
				if strings.TrimSpace(name) == "" {
					name = user.Username
				}
				userNames[cluster.CreatedBy] = name
				view.CreatorName = name
			}
		}
		views = append(views, view)
	}
	return views, nil
}

// UpdateCluster 修改集群名称/描述。
func (s *Service) UpdateCluster(ctx context.Context, operator *model.User, clusterID uint64,
	name, description *string,
) (*ClusterView, error) {
	cluster, err := s.loadCluster(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, cluster.ProjectID); err != nil {
		return nil, err
	}
	fields := map[string]any{}
	if name != nil {
		value := strings.TrimSpace(*name)
		if value == "" {
			return nil, apperrors.BadRequest("cluster name is required")
		}
		if taken, err := s.clusters.NameTaken(ctx, cluster.ProjectID, value, clusterID); err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "check cluster name failed", err)
		} else if taken {
			return nil, apperrors.Conflict("环境名称已存在")
		}
		fields["name"] = value
	}
	if description != nil {
		fields["description"] = strings.TrimSpace(*description)
	}
	if len(fields) > 0 {
		if err := s.clusters.Update(ctx, clusterID, fields); err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "update cluster failed", err)
		}
	}
	return s.loadClusterView(ctx, clusterID)
}

// DeleteCluster 删除集群；仍有节点归属时拒绝。
func (s *Service) DeleteCluster(ctx context.Context, operator *model.User, clusterID uint64) error {
	cluster, err := s.loadCluster(ctx, clusterID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, cluster.ProjectID); err != nil {
		return err
	}
	agents, err := s.agents.ListByProject(ctx, cluster.ProjectID)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "list agents failed", err)
	}
	for _, agent := range agents {
		if agent.ClusterID == clusterID {
			return apperrors.Conflict("cluster still has agents")
		}
	}
	if err := s.clusters.Delete(ctx, clusterID); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "delete cluster failed", err)
	}
	return nil
}

// Overview 项目概览统计。
type Overview struct {
	ProjectID         uint64 `json:"project_id"`
	MachineCount      int64  `json:"machine_count"`
	PhysicalCount     int64  `json:"physical_machine_count"`
	VirtualCount      int64  `json:"virtual_machine_count"`
	PhysicalInstalled int64  `json:"physical_agent_installed_count"`
	VirtualInstalled  int64  `json:"virtual_agent_installed_count"`
	OnlineCount       int64  `json:"online_count"`
	OfflineCount      int64  `json:"offline_count"`
	AgentInstalled    int64  `json:"agent_installed_count"`
	AgentMissing      int64  `json:"agent_missing_count"`
	// InitCount 是「初始化中」的资产数，即已录入但尚未安装 agent 的机器。
	// 控制台主机页的「初始化」格子读的就是这个语义（对应 status_count.init）。
	InitCount       int64            `json:"init_count"`
	BlockedCount    int64            `json:"blocked_count"`
	ClusterCount    int64            `json:"cluster_count"`
	RepositoryCount int64            `json:"repository_count"`
	StatusCount     map[string]int64 `json:"status_count"`
}

func (s *Service) Overview(ctx context.Context, operator *model.User, projectID uint64) (*Overview, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	offlineThreshold := agentsvc.DefaultOfflineThreshold
	if conf.GlobalConfig != nil && conf.GlobalConfig.Agent.OfflineThresholdSec > 0 {
		offlineThreshold = time.Duration(conf.GlobalConfig.Agent.OfflineThresholdSec) * time.Second
	}
	// 单条聚合 SQL 计算全部计数，避免每次 overview 全量 SELECT * agents
	// （含大 JSON 列）再在 Go 侧循环；节点数到万级时 O(N) 读取会线性放大（issue #90）。
	counts, err := s.agents.OverviewCounts(ctx, projectID, offlineThreshold)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "aggregate agents failed", err)
	}
	out := &Overview{
		ProjectID:         projectID,
		MachineCount:      counts.MachineCount,
		PhysicalCount:     counts.PhysicalCount,
		VirtualCount:      counts.VirtualCount,
		PhysicalInstalled: counts.PhysicalInstalled,
		VirtualInstalled:  counts.VirtualInstalled,
		AgentInstalled:    counts.AgentInstalled,
		AgentMissing:      counts.AgentMissing,
		BlockedCount:      counts.BlockedCount,
		OnlineCount:       counts.OnlineCount,
		OfflineCount:      counts.OfflineCount,
	}
	// status_count 的契约是「在线维度」：{init, online, offline}。
	// init = 已录入但未安装 agent 的资产，与 AgentMissing 同义。
	out.InitCount = out.AgentMissing
	out.StatusCount = map[string]int64{
		"init":    out.InitCount,
		"online":  out.OnlineCount,
		"offline": out.OfflineCount,
	}
	out.ClusterCount, _ = s.clusters.CountByProject(ctx, projectID)
	if total, err := s.repos.CountByProject(ctx, projectID); err == nil {
		out.RepositoryCount = total
	}
	return out, nil
}

// 资产上报的单类条数上限：agent 侧已按 100 个挂载点截断，这里再兜一层，
// 防止异常 agent 用超大数组把库撑爆（真实主机 users<100、nics<500、mounts<200、pci<200）。
const maxInventoryAssetRows = 5000

// truncateRunes 按字符（不是字节）截断到列宽。SQLite 不校验 varchar 长度，
// MySQL 会直接让整条 INSERT 失败——一个超长的用户名就会让该节点本轮资产整体丢失，
// 所以入库前必须按列宽收敛（与插件快照写回同一处理原则）。
func truncateRunes(value string, limit int) string {
	value = strings.TrimSpace(value)
	if limit <= 0 {
		return value
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}

// capInventoryRows 把上报条数收敛到上限，超出部分丢弃。
func capInventoryRows[T any](rows []T) []T {
	if len(rows) <= maxInventoryAssetRows {
		return rows
	}
	return rows[:maxInventoryAssetRows]
}

// InventoryPayload 是 agent 上报的完整清单。
type InventoryPayload struct {
	Workflows  model.WorkflowCapabilities `json:"workflow_capabilities"`
	OSKernel   string                     `json:"os_kernel"`
	CPUCount   int                        `json:"cpu_count"`
	MemoryKB   uint64                     `json:"memory_kb"`
	DiskKB     uint64                     `json:"disk_kb"`
	Packages   []InventoryPackage         `json:"packages"`
	Patches    []InventoryPatch           `json:"patches"`
	Plugins    []InventoryPlugin          `json:"plugins"`
	SystemArgs []InventorySystemArg       `json:"system_args"`
	// 主机资产四类（原版主机详情页签），采集见 manage-agent inventory_assets.go。
	Users []InventoryUser      `json:"users"`
	NICs  []InventoryNIC       `json:"nics"`
	Disks []InventoryDisk      `json:"disks"`
	PCI   []InventoryPCIDevice `json:"pci"`
}

// InventoryUser 是节点账号资产。
type InventoryUser struct {
	Name      string `json:"name"`
	UID       string `json:"uid"`
	GID       string `json:"gid"`
	Group     string `json:"group"`
	Home      string `json:"home"`
	Shell     string `json:"shell"`
	LastLogin string `json:"last_login"`
}

// InventoryNIC 是节点网卡资产。
type InventoryNIC struct {
	Name  string `json:"name"`
	MAC   string `json:"mac"`
	MTU   int    `json:"mtu"`
	State string `json:"state"`
	IPs   string `json:"ips"`
}

// InventoryDisk 是节点挂载点资产。
type InventoryDisk struct {
	Device     string `json:"device"`
	MountPoint string `json:"mount_point"`
	Filesystem string `json:"filesystem"`
	TotalBytes uint64 `json:"total_bytes"`
	UsedBytes  uint64 `json:"used_bytes"`
	AvailBytes uint64 `json:"avail_bytes"`
}

// InventoryPCIDevice 是节点 PCI 设备资产。
type InventoryPCIDevice struct {
	Slot   string `json:"slot"`
	Type   string `json:"type"`
	Vendor string `json:"vendor"`
}

type InventoryPackage struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Release string `json:"release"`
	Arch    string `json:"arch"`
	Source  string `json:"source"`
}

type InventoryPatch struct {
	Kernel string `json:"kernel"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

type InventoryPlugin struct {
	Name         string     `json:"name"`
	Version      string     `json:"version"`
	Status       string     `json:"status"`
	Description  string     `json:"description"`
	Enabled      bool       `json:"enabled"`
	Cron         string     `json:"cron"`
	RunOnBoot    bool       `json:"run_on_boot"`
	Running      bool       `json:"running"`
	PID          int        `json:"pid"`
	LastRunAt    *time.Time `json:"last_run_at,omitempty"`
	LastExitCode *int       `json:"last_exit_code,omitempty"`
	LastMessage  string     `json:"last_message"`
	// Capabilities 是插件级聚合能力声明（manage-agent sdk.Capabilities，
	// issue #6）：agent 一直有上报，此前控制面未解析、收到即丢（issue #74
	// 探查结论）。这里原样落库（序列化 JSON），逐探针能力名（ebpf.oncpu
	// 等）只在节点本地 sensor 清单，不在此载荷内。
	Capabilities *InventoryPluginCapabilities `json:"capabilities,omitempty"`
}

// InventoryPluginCapabilities 是 InventoryPlugin.Capabilities 的控制面侧
// 镜像（对齐 manage-agent plugins/sdk.Capabilities 的关键字段子集）。
type InventoryPluginCapabilities struct {
	Name             string `json:"name,omitempty"`
	Version          string `json:"version,omitempty"`
	Provider         string `json:"provider,omitempty"`
	RiskLevel        string `json:"risk_level,omitempty"`
	ReadOnly         bool   `json:"read_only,omitempty"`
	ApprovalRequired bool   `json:"approval_required,omitempty"`
}

type InventorySystemArg struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// ReplaceInventory 由 agent 上报；agent 必须存在且未被封禁。
func (s *Service) ReplaceInventory(ctx context.Context, agentID uint64, in InventoryPayload) error {
	agent, err := s.agents.GetByID(ctx, agentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperrors.NotFound("agent not found")
		}
		return apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if agent.Status != model.AgentStatusAllowed {
		return apperrors.Forbidden("agent is blocked")
	}
	now := time.Now().UTC()
	packages := make([]model.InstancePackage, 0, len(in.Packages))
	for _, item := range in.Packages {
		if strings.TrimSpace(item.Name) == "" {
			continue
		}
		packages = append(packages, model.InstancePackage{
			AgentID: agentID, Name: strings.TrimSpace(item.Name), Version: item.Version,
			Release: item.Release, Arch: item.Arch, Source: item.Source, CollectedAt: now,
		})
	}
	patches := make([]model.InstancePatch, 0, len(in.Patches))
	for _, item := range in.Patches {
		if strings.TrimSpace(item.Name) == "" {
			continue
		}
		patches = append(patches, model.InstancePatch{
			AgentID: agentID, Kernel: item.Kernel, Name: item.Name, Status: item.Status, CollectedAt: now,
		})
	}
	plugins := make([]model.InstancePlugin, 0, len(in.Plugins))
	for _, item := range in.Plugins {
		if strings.TrimSpace(item.Name) == "" {
			continue
		}
		// 插件级聚合能力原样 JSON 落库（issue #74：此前收到即丢）；老版本
		// agent 不报该字段时保持空串。
		capabilitiesJSON := ""
		if item.Capabilities != nil {
			if raw, merr := json.Marshal(item.Capabilities); merr == nil {
				capabilitiesJSON = string(raw)
			}
		}
		plugins = append(plugins, model.InstancePlugin{
			AgentID: agentID, Name: strings.TrimSpace(item.Name), Version: item.Version,
			Status: item.Status, Description: item.Description, Enabled: item.Enabled,
			Cron: item.Cron, RunOnBoot: item.RunOnBoot, Running: item.Running, PID: item.PID,
			LastRunAt: item.LastRunAt, LastExitCode: item.LastExitCode, LastMessage: item.LastMessage,
			CapabilitiesJSON: capabilitiesJSON, CollectedAt: now,
		})
	}
	args := make([]model.InstanceSystemArg, 0, len(in.SystemArgs))
	for _, item := range in.SystemArgs {
		if strings.TrimSpace(item.Name) == "" {
			continue
		}
		args = append(args, model.InstanceSystemArg{
			AgentID: agentID, Name: item.Name, Value: item.Value, CollectedAt: now,
		})
	}
	if err := s.inventory.Replace(ctx, agentID, packages, patches, plugins, args); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "replace inventory failed", err)
	}
	// 主机资产四类单独落库：老版本 agent 不报这些字段，此时是空切片，
	// ReplaceAssets 会把该节点对应的四张表清空——与「整表替换」语义一致。
	users := make([]model.InstanceUser, 0, len(in.Users))
	for _, item := range capInventoryRows(in.Users) {
		if strings.TrimSpace(item.Name) == "" {
			continue
		}
		users = append(users, model.InstanceUser{
			AgentID: agentID, Name: truncateRunes(item.Name, 128), UID: truncateRunes(item.UID, 32),
			GID: truncateRunes(item.GID, 32), GroupName: truncateRunes(item.Group, 128),
			Home: truncateRunes(item.Home, 255), Shell: truncateRunes(item.Shell, 255),
			LastLogin: truncateRunes(item.LastLogin, 255), CollectedAt: now,
		})
	}
	nics := make([]model.InstanceNIC, 0, len(in.NICs))
	for _, item := range capInventoryRows(in.NICs) {
		if strings.TrimSpace(item.Name) == "" {
			continue
		}
		nics = append(nics, model.InstanceNIC{
			AgentID: agentID, Name: truncateRunes(item.Name, 128), MAC: truncateRunes(item.MAC, 64),
			MTU: item.MTU, State: truncateRunes(item.State, 16), IPs: item.IPs, CollectedAt: now,
		})
	}
	disks := make([]model.InstanceDisk, 0, len(in.Disks))
	for _, item := range capInventoryRows(in.Disks) {
		if strings.TrimSpace(item.MountPoint) == "" {
			continue
		}
		disks = append(disks, model.InstanceDisk{
			AgentID: agentID, Device: truncateRunes(item.Device, 255),
			MountPoint: truncateRunes(item.MountPoint, 255), Filesystem: truncateRunes(item.Filesystem, 64),
			TotalBytes: item.TotalBytes,
			UsedBytes:  item.UsedBytes, AvailBytes: item.AvailBytes, CollectedAt: now,
		})
	}
	pci := make([]model.InstancePCIDevice, 0, len(in.PCI))
	for _, item := range capInventoryRows(in.PCI) {
		if strings.TrimSpace(item.Slot) == "" && strings.TrimSpace(item.Type) == "" {
			continue
		}
		pci = append(pci, model.InstancePCIDevice{
			AgentID: agentID, Slot: truncateRunes(item.Slot, 64), DeviceType: truncateRunes(item.Type, 128),
			Vendor: truncateRunes(item.Vendor, 255), CollectedAt: now,
		})
	}
	if err := s.inventory.ReplaceAssets(ctx, agentID, users, nics, disks, pci); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "replace inventory assets failed", err)
	}
	// An inventory without a manifest revokes every optional action on downgrade.
	caps, _ := json.Marshal(in.Workflows)
	fields := map[string]any{"last_seen_at": now, "workflow_capabilities_json": string(caps)}
	if in.OSKernel != "" {
		fields["os_kernel"] = in.OSKernel
	}
	if in.CPUCount > 0 {
		fields["cpu_count"] = in.CPUCount
	}
	if in.MemoryKB > 0 {
		fields["memory_kb"] = in.MemoryKB
	}
	if in.DiskKB > 0 {
		fields["disk_kb"] = in.DiskKB
	}
	if err := s.agents.UpdateRegistration(ctx, agentID, fields); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "update agent inventory summary failed", err)
	}
	return nil
}

// InventoryView 节点清单视图。
type InventoryView struct {
	Workflows  model.WorkflowCapabilities `json:"workflow_capabilities"`
	AgentID    uint64                     `json:"agent_id"`
	Packages   []*model.InstancePackage   `json:"packages"`
	Patches    []*model.InstancePatch     `json:"patches"`
	Plugins    []*model.InstancePlugin    `json:"plugins"`
	SystemArgs []*model.InstanceSystemArg `json:"system_args"`
	// 主机资产四类（对齐原版主机详情的用户 / 网卡 / PCI / 磁盘）。
	Users []*model.InstanceUser      `json:"users"`
	NICs  []*model.InstanceNIC       `json:"nics"`
	Disks []*model.InstanceDisk      `json:"disks"`
	PCI   []*model.InstancePCIDevice `json:"pci"`
}

func (s *Service) GetInventory(ctx context.Context, operator *model.User, agentID uint64) (*InventoryView, error) {
	a, err := agentsvc.NewService().GetFor(ctx, operator, agentID)
	if err != nil {
		return nil, err
	}
	packages, err := s.inventory.ListPackages(ctx, agentID, "")
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list packages failed", err)
	}
	patches, err := s.inventory.ListPatches(ctx, agentID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list patches failed", err)
	}
	plugins, err := s.inventory.ListPlugins(ctx, agentID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list plugins failed", err)
	}
	args, err := s.inventory.ListSystemArgs(ctx, agentID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list system args failed", err)
	}
	// 旧 sysinfo_collector 的 modules/system_args 数据保存在通用插件表；
	// 这里合并进实例清单，保持旧实例详情的“补丁/系统参数”页签可用。
	pluginPatches, pluginArgs := s.pluginInventory(ctx, agentID)
	patches = mergePatches(patches, pluginPatches)
	args = mergeSystemArgs(args, pluginArgs)
	// 资产四类：读失败不影响主清单，返回空切片让页面显式显示「暂无数据」。
	users, _ := s.inventory.ListUsers(ctx, agentID)
	nics, _ := s.inventory.ListNICs(ctx, agentID)
	disks, _ := s.inventory.ListDisks(ctx, agentID)
	pci, _ := s.inventory.ListPCI(ctx, agentID)
	return &InventoryView{Workflows: a.Workflows, AgentID: agentID, Packages: packages, Patches: patches, Plugins: plugins,
		SystemArgs: args, Users: users, NICs: nics, Disks: disks, PCI: pci}, nil
}

func (s *Service) pluginInventory(ctx context.Context, agentID uint64) (
	[]*model.InstancePatch, []*model.InstanceSystemArg,
) {
	svc := plugindata.NewService()
	modules, err := svc.LatestGroup(ctx, agentID, plugindata.SysInfoPlugin, "modules")
	if err != nil {
		return nil, nil
	}
	patches := make([]*model.InstancePatch, 0, len(modules))
	for _, row := range modules {
		tags := decodePluginTags(row.TagsJSON)
		name := strings.TrimSpace(row.StrValue)
		if name == "" {
			name = row.MetricName
		}
		if name == "" {
			continue
		}
		patches = append(patches, &model.InstancePatch{
			AgentID: agentID, Name: name, Status: tags["status"],
			Size: parseInt64(tags["size"]), LoadCount: int(parseInt64(tags["load_count"])),
			Dependencies: tags["dependencies"], Offset: tags["offset"], CollectedAt: row.TS,
		})
	}
	argsRows, err := svc.LatestGroup(ctx, agentID, plugindata.SysInfoPlugin, "system_args")
	if err != nil {
		return patches, nil
	}
	args := make([]*model.InstanceSystemArg, 0, len(argsRows))
	for _, row := range argsRows {
		name := strings.TrimSpace(row.StrValue)
		if name == "" {
			name = row.MetricName
		}
		value := decodePluginTags(row.TagsJSON)["val"]
		if value == "" && row.NumValue != nil {
			value = strconv.FormatFloat(*row.NumValue, 'f', -1, 64)
		}
		if name == "" {
			continue
		}
		args = append(args, &model.InstanceSystemArg{
			AgentID: agentID, Name: name, Value: value, CollectedAt: row.TS,
		})
	}
	return patches, args
}

func decodePluginTags(raw string) map[string]string {
	out := map[string]string{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func parseInt64(raw string) int64 {
	value, _ := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return value
}

func mergePatches(base, extra []*model.InstancePatch) []*model.InstancePatch {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]bool, len(extra))
	for _, row := range base {
		seen[row.Name] = true
	}
	for _, row := range extra {
		if row.Name == "" || seen[row.Name] {
			continue
		}
		seen[row.Name] = true
		base = append(base, row)
	}
	sort.Slice(base, func(i, j int) bool { return base[i].Name < base[j].Name })
	return base
}

func mergeSystemArgs(base, extra []*model.InstanceSystemArg) []*model.InstanceSystemArg {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]bool, len(base)+len(extra))
	for _, row := range base {
		seen[row.Name] = true
	}
	for _, row := range extra {
		if row.Name == "" || seen[row.Name] {
			continue
		}
		seen[row.Name] = true
		base = append(base, row)
	}
	sort.Slice(base, func(i, j int) bool { return base[i].Name < base[j].Name })
	return base
}

func (s *Service) ListPackages(ctx context.Context, operator *model.User, agentID uint64,
	keyword string,
) ([]*model.InstancePackage, error) {
	if _, err := agentsvc.NewService().GetFor(ctx, operator, agentID); err != nil {
		return nil, err
	}
	return s.inventory.ListPackages(ctx, agentID, keyword)
}

// ListAgentPlugins 返回单个节点的插件清单。
func (s *Service) ListAgentPlugins(ctx context.Context, operator *model.User,
	agentID uint64,
) ([]*model.InstancePlugin, error) {
	if _, err := agentsvc.NewService().GetFor(ctx, operator, agentID); err != nil {
		return nil, err
	}
	rows, err := s.inventory.ListPlugins(ctx, agentID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list plugins failed", err)
	}
	return rows, nil
}

// ProjectPluginView 是项目级插件视图，附带节点身份便于聚合展示。
type ProjectPluginView struct {
	AgentID      uint64     `json:"agent_id"`
	Hostname     string     `json:"hostname"`
	IP           string     `json:"ip"`
	ProjectID    uint64     `json:"project_id"`
	Name         string     `json:"name"`
	Version      string     `json:"version"`
	Status       string     `json:"status"`
	Description  string     `json:"description"`
	Enabled      bool       `json:"enabled"`
	Cron         string     `json:"cron"`
	RunOnBoot    bool       `json:"run_on_boot"`
	Running      bool       `json:"running"`
	PID          int        `json:"pid"`
	LastRunAt    *time.Time `json:"last_run_at,omitempty"`
	LastExitCode *int       `json:"last_exit_code,omitempty"`
	LastMessage  string     `json:"last_message"`
	CollectedAt  time.Time  `json:"collected_at"`
}

// ListProjectPlugins 返回项目内所有节点的插件，按节点/插件名排序。
func (s *Service) ListProjectPlugins(ctx context.Context, operator *model.User,
	projectID uint64,
) ([]*ProjectPluginView, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	agents, err := s.agents.ListByProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list project agents failed", err)
	}
	agentIDs := make([]uint64, 0, len(agents))
	byID := make(map[uint64]*model.Agent, len(agents))
	for _, agent := range agents {
		agentIDs = append(agentIDs, agent.ID)
		byID[agent.ID] = agent
	}
	rows, err := s.inventory.ListPluginsByAgents(ctx, agentIDs)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list project plugins failed", err)
	}
	out := make([]*ProjectPluginView, 0, len(rows))
	for _, row := range rows {
		agent := byID[row.AgentID]
		view := &ProjectPluginView{
			AgentID: row.AgentID, ProjectID: projectID, Name: row.Name, Version: row.Version,
			Status: row.Status, Description: row.Description, Enabled: row.Enabled, Cron: row.Cron,
			RunOnBoot: row.RunOnBoot, Running: row.Running, PID: row.PID, LastRunAt: row.LastRunAt,
			LastExitCode: row.LastExitCode, LastMessage: row.LastMessage, CollectedAt: row.CollectedAt,
		}
		if agent != nil {
			view.Hostname = agent.Hostname
			view.IP = agent.IP
		}
		out = append(out, view)
	}
	return out, nil
}

func (s *Service) loadCluster(ctx context.Context, clusterID uint64) (*model.Cluster, error) {
	cluster, err := s.clusters.GetByID(ctx, clusterID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("cluster not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return cluster, nil
}

func (s *Service) loadClusterView(ctx context.Context, clusterID uint64) (*ClusterView, error) {
	cluster, err := s.loadCluster(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	counts, _ := s.agents.CountByCluster(ctx, cluster.ProjectID)
	return s.toClusterView(cluster, counts[cluster.ID]), nil
}

// toClusterView 用预聚合的节点计数构造集群视图（见 AgentRepository.CountByCluster）。
func (s *Service) toClusterView(cluster *model.Cluster, agentCount int64) *ClusterView {
	return &ClusterView{
		ID: cluster.ID, ProjectID: cluster.ProjectID, Name: cluster.Name,
		Description: cluster.Description, AgentCount: agentCount,
		CreatedBy: cluster.CreatedBy,
		CreatedAt: cluster.CreatedAt, UpdatedAt: cluster.UpdatedAt,
	}
}

// Catalogs 返回当前用户可见的发行版与内核列表。
func (s *Service) Catalogs(ctx context.Context, operator *model.User) ([]string, []string, error) {
	if operator == nil {
		return nil, nil, apperrors.Unauthorized("login required")
	}
	all := operator.IsSuperAdmin
	var projectIDs []uint64
	if !all {
		ids, err := dao.NewProjectRepository().ListProjectIDsForUser(ctx, operator.ID)
		if err != nil {
			return nil, nil, apperrors.Wrap(apperrors.CodeDBError, "list projects failed", err)
		}
		projectIDs = ids
	}
	osNames, err := s.agents.DistinctValues(ctx, "os_name", projectIDs, all)
	if err != nil {
		return nil, nil, apperrors.Wrap(apperrors.CodeDBError, "list os names failed", err)
	}
	kernels, err := s.agents.DistinctValues(ctx, "os_kernel", projectIDs, all)
	if err != nil {
		return nil, nil, apperrors.Wrap(apperrors.CodeDBError, "list kernels failed", err)
	}
	return osNames, kernels, nil
}

func (s *Service) ListIPMappings(ctx context.Context, operator *model.User, agentID uint64) ([]*model.InstanceIPMapping, error) {
	if _, err := agentsvc.NewService().GetFor(ctx, operator, agentID); err != nil {
		return nil, err
	}
	return dao.NewInstanceIPRepository().List(ctx, agentID)
}

func (s *Service) AddIPMapping(ctx context.Context, operator *model.User, agentID uint64, ip string,
	primary bool,
) (*model.InstanceIPMapping, error) {
	if _, err := agentsvc.NewService().GetFor(ctx, operator, agentID); err != nil {
		return nil, err
	}
	ip = strings.TrimSpace(ip)
	if ip == "" {
		return nil, apperrors.BadRequest("ip is required")
	}
	// 映射 IP 与资产 IP 同源校验：脏值（如 999.9.9.9）落库后既不能被识别，
	// 也会让主机的多 IP 列表出现无法使用的地址。
	if err := agentsvc.ValidateIP(ip); err != nil {
		return nil, err
	}
	row := &model.InstanceIPMapping{AgentID: agentID, IP: ip, IsPrimary: primary, CreatedAt: time.Now().UTC()}
	if err := dao.NewInstanceIPRepository().Create(ctx, row); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "add ip mapping failed", err)
	}
	return row, nil
}

func (s *Service) DeleteIPMapping(ctx context.Context, operator *model.User, agentID, mappingID uint64) error {
	if _, err := agentsvc.NewService().GetFor(ctx, operator, agentID); err != nil {
		return err
	}
	if err := dao.NewInstanceIPRepository().Delete(ctx, mappingID, agentID); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "delete ip mapping failed", err)
	}
	return nil
}

// QuickSearch 快速搜索可见实例。
func (s *Service) QuickSearch(ctx context.Context, operator *model.User, keyword string) ([]*agentsvc.View, error) {
	views, _, _, _, err := agentsvc.NewService().ListFor(ctx, operator, 1, 20, "", keyword)
	return views, err
}

type ClusterMappingItem struct {
	AgentUUID string `json:"agent_uuid"`
	IP        string `json:"ip"`
	AssetID   string `json:"asset_id"`
}

// ClusterMappingView 是集群内实例映射视图（旧 ListClusterInstanceMappings）。
type ClusterMappingView struct {
	AgentID     uint64 `json:"agent_id"`
	AgentUUID   string `json:"agent_uuid"`
	Hostname    string `json:"hostname"`
	IP          string `json:"ip"`
	AssetID     string `json:"asset_id"`
	ClusterID   uint64 `json:"cluster_id"`
	ClusterName string `json:"cluster_name"`
}

// ListClusterMappings 返回项目（可按集群过滤）的实例映射。
func (s *Service) ListClusterMappings(ctx context.Context, operator *model.User, projectID, clusterID uint64) (
	[]*ClusterMappingView, error,
) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	var clusters []*model.Cluster
	clusterNames := map[uint64]string{}
	if clusterID > 0 {
		cluster, err := s.loadCluster(ctx, clusterID)
		if err != nil || cluster.ProjectID != projectID {
			return nil, apperrors.NotFound("cluster not found")
		}
		clusters = []*model.Cluster{cluster}
	} else {
		rows, err := s.clusters.ListByProject(ctx, projectID)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "list clusters failed", err)
		}
		clusters = rows
	}
	for _, cluster := range clusters {
		clusterNames[cluster.ID] = cluster.Name
	}
	agents, err := s.agents.ListByProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list agents failed", err)
	}
	out := make([]*ClusterMappingView, 0, len(agents))
	for _, agent := range agents {
		if clusterID > 0 && agent.ClusterID != clusterID {
			continue
		}
		out = append(out, &ClusterMappingView{
			AgentID: agent.ID, AgentUUID: agent.AgentUUID, Hostname: agent.Hostname,
			IP: agent.IP, AssetID: agent.AssetID, ClusterID: agent.ClusterID,
			ClusterName: clusterNames[agent.ClusterID],
		})
	}
	return out, nil
}

// AddClusterMapping 把单个实例归入集群。
func (s *Service) AddClusterMapping(ctx context.Context, operator *model.User, projectID, clusterID uint64,
	item ClusterMappingItem,
) error {
	cluster, err := s.loadCluster(ctx, clusterID)
	if err != nil || cluster.ProjectID != projectID {
		return apperrors.NotFound("cluster not found")
	}
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return err
	}
	var agent *model.Agent
	if item.AgentUUID != "" {
		agent, _ = s.agents.GetByUUID(ctx, item.AgentUUID)
	}
	if agent == nil && item.IP != "" {
		agent, _ = s.agents.GetByIP(ctx, item.IP)
	}
	if agent == nil {
		return apperrors.NotFound("agent not found")
	}
	_, err = agentsvc.NewService().Assign(ctx, operator, agent.ID, projectID, clusterID)
	return err
}

// ImportClusterMappings 按 uuid/ip 把实例批量归入集群。
func (s *Service) ImportClusterMappings(ctx context.Context, operator *model.User, projectID, clusterID uint64,
	items []ClusterMappingItem,
) (int, []string, error) {
	cluster, err := s.loadCluster(ctx, clusterID)
	if err != nil {
		return 0, nil, err
	}
	if cluster.ProjectID != projectID {
		return 0, nil, apperrors.BadRequest("cluster does not belong to project")
	}
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return 0, nil, err
	}
	agentSvc := agentsvc.NewService()
	assigned := 0
	failures := make([]string, 0)
	for _, item := range items {
		var agent *model.Agent
		if item.AgentUUID != "" {
			agent, _ = s.agents.GetByUUID(ctx, item.AgentUUID)
		}
		if agent == nil && item.IP != "" {
			agent, _ = s.agents.GetByIP(ctx, item.IP)
		}
		if agent == nil {
			failures = append(failures, "not found: "+item.AgentUUID+item.IP)
			continue
		}
		if _, err := agentSvc.Assign(ctx, operator, agent.ID, projectID, clusterID); err != nil {
			failures = append(failures, item.AgentUUID+item.IP+": "+err.Error())
			continue
		}
		assigned++
	}
	return assigned, failures, nil
}

// KernelStat 是集群内内核版本分布。
type KernelStat struct {
	Kernel string `json:"kernel"`
	Count  int64  `json:"count"`
}

// ClusterKernelStats 按 os_kernel 聚合项目/集群内节点；kernel 非空时只保留匹配项。
func (s *Service) ClusterKernelStats(ctx context.Context, operator *model.User,
	projectID, clusterID uint64, kernel string,
) ([]*KernelStat, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	agents, err := s.agents.ListByProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list project agents failed", err)
	}
	kernel = strings.TrimSpace(kernel)
	counts := map[string]int64{}
	for _, agent := range agents {
		if clusterID > 0 && agent.ClusterID != clusterID {
			continue
		}
		if kernel != "" && !strings.Contains(agent.OSKernel, kernel) {
			continue
		}
		name := strings.TrimSpace(agent.OSKernel)
		if name == "" {
			name = "unknown"
		}
		counts[name]++
	}
	out := make([]*KernelStat, 0, len(counts))
	for name, count := range counts {
		out = append(out, &KernelStat{Kernel: name, Count: count})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count == out[j].Count {
			return out[i].Kernel < out[j].Kernel
		}
		return out[i].Count > out[j].Count
	})
	return out, nil
}

// BusinessCount 是按业务层级聚合的实例数。
type BusinessCount struct {
	Level1 string `json:"business_level1"`
	Level2 string `json:"business_level2"`
	Level3 string `json:"business_level3"`
	Count  int64  `json:"count"`
}

// BusinessInstanceCounts 按业务线/部门等层级统计实例数。
func (s *Service) BusinessInstanceCounts(ctx context.Context, operator *model.User,
	projectID uint64, level1, level2 string, level3 []string,
) ([]*BusinessCount, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	agents, err := s.agents.ListByProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list project agents failed", err)
	}
	level3Set := map[string]bool{}
	for _, value := range level3 {
		if value = strings.TrimSpace(value); value != "" {
			level3Set[value] = true
		}
	}
	counts := map[string]*BusinessCount{}
	for _, agent := range agents {
		if level1 != "" && agent.BusinessLevel1 != level1 {
			continue
		}
		if level2 != "" && agent.BusinessLevel2 != level2 {
			continue
		}
		if len(level3Set) > 0 && !level3Set[agent.BusinessLevel3] {
			continue
		}
		key := agent.BusinessLevel1 + "\x00" + agent.BusinessLevel2 + "\x00" + agent.BusinessLevel3
		item := counts[key]
		if item == nil {
			item = &BusinessCount{Level1: agent.BusinessLevel1, Level2: agent.BusinessLevel2,
				Level3: agent.BusinessLevel3}
			counts[key] = item
		}
		item.Count++
	}
	out := make([]*BusinessCount, 0, len(counts))
	for _, item := range counts {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Level1 != out[j].Level1 {
			return out[i].Level1 < out[j].Level1
		}
		if out[i].Level2 != out[j].Level2 {
			return out[i].Level2 < out[j].Level2
		}
		return out[i].Level3 < out[j].Level3
	})
	return out, nil
}
