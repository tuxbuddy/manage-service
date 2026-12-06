// Package instance 实现实例/集群/资产清单域：集群 CRUD、资产概览、
// 节点软件包/补丁/插件/系统参数清单的上报与查询、批量导入导出。
//
// 说明：节点身份仍复用 agent 表（Agent 即实例），集群是项目内的分组。
package instance

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"

	agentsvc "github.com/yi-nology/manage-service/internal/app/agent"
	projectsvc "github.com/yi-nology/manage-service/internal/app/project"
	apperrors "github.com/yi-nology/manage-service/internal/pkg/errors"
	"github.com/yi-nology/manage-service/internal/repo/db/dao"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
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
	ID          uint64    `json:"id"`
	ProjectID   uint64    `json:"project_id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	AgentCount  int64     `json:"agent_count"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func (s *Service) requireProjectAdmin(ctx context.Context, operator *model.User, projectID uint64) error {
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
	cluster := &model.Cluster{ProjectID: projectID, Name: name, Description: strings.TrimSpace(description)}
	if err := s.clusters.Create(ctx, cluster); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create cluster failed", err)
	}
	return s.toClusterView(ctx, cluster), nil
}

// ListClusters 列出项目下集群。
func (s *Service) ListClusters(ctx context.Context, operator *model.User, projectID uint64) ([]*ClusterView, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	clusters, err := s.clusters.ListByProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list clusters failed", err)
	}
	views := make([]*ClusterView, 0, len(clusters))
	for _, cluster := range clusters {
		views = append(views, s.toClusterView(ctx, cluster))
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
	ProjectID       uint64           `json:"project_id"`
	MachineCount    int64            `json:"machine_count"`
	PhysicalCount   int64            `json:"physical_machine_count"`
	VirtualCount    int64            `json:"virtual_machine_count"`
	OnlineCount     int64            `json:"online_count"`
	OfflineCount    int64            `json:"offline_count"`
	AgentInstalled  int64            `json:"agent_installed_count"`
	AgentMissing    int64            `json:"agent_missing_count"`
	BlockedCount    int64            `json:"blocked_count"`
	ClusterCount    int64            `json:"cluster_count"`
	RepositoryCount int64            `json:"repository_count"`
	StatusCount     map[string]int64 `json:"status_count"`
}

func (s *Service) Overview(ctx context.Context, operator *model.User, projectID uint64) (*Overview, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	agents, err := s.agents.ListByProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list agents failed", err)
	}
	agentSvc := agentsvc.NewService()
	out := &Overview{ProjectID: projectID, StatusCount: map[string]int64{}}
	for _, agent := range agents {
		out.MachineCount++
		switch agent.ServerSubType {
		case "physical":
			out.PhysicalCount++
		case "virtual":
			out.VirtualCount++
		}
		if agent.AgentInstalled {
			out.AgentInstalled++
		} else {
			out.AgentMissing++
		}
		if agent.Status == model.AgentStatusBlocked {
			out.BlockedCount++
			out.OfflineCount++
			continue
		}
		view, err := agentSvc.Get(ctx, agent.ID)
		if err != nil {
			continue
		}
		if view.Online == model.AgentOnline {
			out.OnlineCount++
		} else {
			out.OfflineCount++
		}
	}
	if counts, err := s.agents.CountByStatus(ctx, projectID); err == nil {
		out.StatusCount = counts
	}
	out.ClusterCount, _ = s.clusters.CountByProject(ctx, projectID)
	if _, total, err := s.repos.ListByProject(ctx, projectID, 1, 1, "", ""); err == nil {
		out.RepositoryCount = total
	}
	return out, nil
}

// InventoryPayload 是 agent 上报的完整清单。
type InventoryPayload struct {
	OSKernel   string               `json:"os_kernel"`
	CPUCount   int                  `json:"cpu_count"`
	MemoryKB   uint64               `json:"memory_kb"`
	DiskKB     uint64               `json:"disk_kb"`
	Packages   []InventoryPackage   `json:"packages"`
	Patches    []InventoryPatch     `json:"patches"`
	Plugins    []InventoryPlugin    `json:"plugins"`
	SystemArgs []InventorySystemArg `json:"system_args"`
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
	Name    string `json:"name"`
	Version string `json:"version"`
	Status  string `json:"status"`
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
		plugins = append(plugins, model.InstancePlugin{
			AgentID: agentID, Name: item.Name, Version: item.Version, Status: item.Status, CollectedAt: now,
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
	fields := map[string]any{"last_seen_at": now}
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
	AgentID    uint64                     `json:"agent_id"`
	Packages   []*model.InstancePackage   `json:"packages"`
	Patches    []*model.InstancePatch     `json:"patches"`
	Plugins    []*model.InstancePlugin    `json:"plugins"`
	SystemArgs []*model.InstanceSystemArg `json:"system_args"`
}

func (s *Service) GetInventory(ctx context.Context, operator *model.User, agentID uint64) (*InventoryView, error) {
	if _, err := agentsvc.NewService().GetFor(ctx, operator, agentID); err != nil {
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
	return &InventoryView{AgentID: agentID, Packages: packages, Patches: patches, Plugins: plugins,
		SystemArgs: args}, nil
}

func (s *Service) ListPackages(ctx context.Context, operator *model.User, agentID uint64,
	keyword string,
) ([]*model.InstancePackage, error) {
	if _, err := agentsvc.NewService().GetFor(ctx, operator, agentID); err != nil {
		return nil, err
	}
	return s.inventory.ListPackages(ctx, agentID, keyword)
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
	return s.toClusterView(ctx, cluster), nil
}

func (s *Service) toClusterView(ctx context.Context, cluster *model.Cluster) *ClusterView {
	agents, err := s.agents.ListByProject(ctx, cluster.ProjectID)
	var count int64
	if err == nil {
		for _, agent := range agents {
			if agent.ClusterID == cluster.ID {
				count++
			}
		}
	}
	return &ClusterView{
		ID: cluster.ID, ProjectID: cluster.ProjectID, Name: cluster.Name,
		Description: cluster.Description, AgentCount: count,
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
