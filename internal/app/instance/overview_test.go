package instance

import (
	"context"
	"testing"
	"time"

	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestOverviewAggregatesWithoutLoadingAgents 校验 SQL 聚合口径与旧 Go 循环一致：
// blocked 计 offline；installed+fresh 计 online；未安装计 init；按项目过滤；
// 同时验证 cluster/repository 计数。
func TestOverviewAggregatesWithoutLoadingAgents(t *testing.T) {
	svc, admin, projectID := newClusterTestEnv(t)
	ctx := context.Background()
	conf.GlobalConfig.Agent.OfflineThresholdSec = 180

	if _, err := svc.CreateCluster(ctx, admin, projectID, "overview-cluster", ""); err != nil {
		t.Fatalf("create cluster: %v", err)
	}
	repoDAO := dao.NewRepositoryRepository()
	for _, name := range []string{"repo-a", "repo-b"} {
		if err := repoDAO.Create(ctx, &model.Repository{
			ProjectID: projectID, Name: name, PackageFormat: model.PackageFormatRPM,
			Arch: "x86_64", MirrorPath: "/" + name, Status: model.RepositoryStatusEnabled,
		}); err != nil {
			t.Fatalf("create repo %s: %v", name, err)
		}
	}

	offlineProject, err := projectsvc.NewService().Create(ctx, admin, "其他项目", "other-overview", "")
	if err != nil {
		t.Fatalf("create other project: %v", err)
	}
	now := time.Now().UTC()
	recent := now.Add(-30 * time.Second)
	stale := now.Add(-10 * time.Minute)
	agents := []*model.Agent{
		{AgentUUID: "ov-1", ProjectID: projectID, Hostname: "physical-online", IP: "10.0.0.1", MAC: "aa:00:00:00:00:01",
			ServerSubType: "physical", AgentInstalled: true, Status: model.AgentStatusAllowed,
			RegisteredAt: now, LastSeenAt: recent},
		{AgentUUID: "ov-2", ProjectID: projectID, Hostname: "virtual-stale", IP: "10.0.0.2", MAC: "aa:00:00:00:00:02",
			ServerSubType: "virtual", AgentInstalled: true, Status: model.AgentStatusAllowed,
			RegisteredAt: now, LastSeenAt: stale},
		{AgentUUID: "ov-3", ProjectID: projectID, Hostname: "physical-missing", IP: "10.0.0.3", MAC: "aa:00:00:00:00:03",
			ServerSubType: "physical", AgentInstalled: false, Status: model.AgentStatusAllowed,
			RegisteredAt: now, LastSeenAt: recent},
		{AgentUUID: "ov-4", ProjectID: projectID, Hostname: "virtual-blocked", IP: "10.0.0.4", MAC: "aa:00:00:00:00:04",
			ServerSubType: "virtual", AgentInstalled: true, Status: model.AgentStatusBlocked,
			RegisteredAt: now, LastSeenAt: recent},
		{AgentUUID: "ov-5", ProjectID: projectID, Hostname: "virtual-online", IP: "10.0.0.5", MAC: "aa:00:00:00:00:05",
			ServerSubType: "virtual", AgentInstalled: true, Status: model.AgentStatusAllowed,
			RegisteredAt: now, LastSeenAt: recent},
		{AgentUUID: "ov-6", ProjectID: projectID, Hostname: "container-online", IP: "10.0.0.6", MAC: "aa:00:00:00:00:06",
			ServerSubType: "container", AgentInstalled: true, Status: model.AgentStatusAllowed,
			RegisteredAt: now, LastSeenAt: recent},
		// 其他项目的节点不得计入
		{AgentUUID: "ov-other", ProjectID: offlineProject.ID, Hostname: "other", IP: "10.0.0.9", MAC: "aa:00:00:00:00:09",
			ServerSubType: "physical", AgentInstalled: true, Status: model.AgentStatusAllowed,
			RegisteredAt: now, LastSeenAt: recent},
	}
	agentDAO := dao.NewAgentRepository()
	for _, a := range agents {
		if err := agentDAO.Create(ctx, a); err != nil {
			t.Fatalf("create agent %s: %v", a.AgentUUID, err)
		}
	}

	got, err := svc.Overview(ctx, admin, projectID)
	if err != nil {
		t.Fatalf("overview: %v", err)
	}
	checks := []struct {
		name string
		got  int64
		want int64
	}{
		{"machine_count", got.MachineCount, 6},
		{"physical_machine_count", got.PhysicalCount, 2},
		{"virtual_machine_count", got.VirtualCount, 3},
		{"agent_installed_count", got.AgentInstalled, 5},
		{"physical_agent_installed_count", got.PhysicalInstalled, 1},
		{"virtual_agent_installed_count", got.VirtualInstalled, 3},
		{"agent_missing_count", got.AgentMissing, 1},
		{"init_count", got.InitCount, 1},
		{"blocked_count", got.BlockedCount, 1},
		{"online_count", got.OnlineCount, 3},
		{"offline_count", got.OfflineCount, 3},
		{"cluster_count", got.ClusterCount, 1},
		{"repository_count", got.RepositoryCount, 2},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
	if got.StatusCount["init"] != 1 || got.StatusCount["online"] != 3 || got.StatusCount["offline"] != 3 {
		t.Fatalf("status_count = %+v, want init=1 online=3 offline=3", got.StatusCount)
	}
}
