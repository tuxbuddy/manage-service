package agent

import (
	"context"
	"testing"
	"time"

	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 主机列表的筛选维度必须彼此独立：设备类型（server_sub_type）、在线状态（online_state）、
// 准入状态（status）、固资编号（asset_id）、关键字（keyword）各走各的参数。
// 原实现缺前三个维度，前端只好把设备类型塞进 keyword、把在线状态塞进 status：
// keyword 按主机名模糊匹配 → 恒 0 条；status 只接受 allowed/blocked → 直接 400。
func TestListProjectForFilterDimensions(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	admin := seedUser(t, "root", true)
	project, err := projectsvc.NewService().Create(ctx, admin, "筛选测试", "filter-test", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	projectID := project.ID

	now := time.Now()
	seeds := []*model.Agent{
		{AgentUUID: "u-phys-on", ProjectID: projectID, Hostname: "phys-online", IP: "10.0.0.1",
			AssetID: "ZC-0001", ServerSubType: "physical", AgentInstalled: true,
			Status: model.AgentStatusAllowed, LastSeenAt: now.Add(-10 * time.Second)},
		{AgentUUID: "u-virt-on", ProjectID: projectID, Hostname: "virt-online", IP: "10.0.0.2",
			AssetID: "ZC-0002", ServerSubType: "virtual", AgentInstalled: true,
			Status: model.AgentStatusAllowed, LastSeenAt: now.Add(-10 * time.Second)},
		{AgentUUID: "u-phys-off", ProjectID: projectID, Hostname: "phys-offline", IP: "10.0.0.3",
			AssetID: "ZC-0003", ServerSubType: "physical", AgentInstalled: true,
			Status: model.AgentStatusAllowed, LastSeenAt: now.Add(-10 * time.Minute)},
		{AgentUUID: "u-virt-init", ProjectID: projectID, Hostname: "virt-init", IP: "10.0.0.4",
			AssetID: "ZC-0004", ServerSubType: "virtual", AgentInstalled: false,
			Status: model.AgentStatusAllowed, LastSeenAt: now.Add(-10 * time.Second)},
		{AgentUUID: "u-virt-blocked", ProjectID: projectID, Hostname: "virt-blocked", IP: "10.0.0.5",
			AssetID: "ZC-0005", ServerSubType: "virtual", AgentInstalled: true,
			Status: model.AgentStatusBlocked, LastSeenAt: now.Add(-10 * time.Second)},
	}
	for _, row := range seeds {
		if err := db.GetDB().Create(row).Error; err != nil {
			t.Fatalf("seed agent %s: %v", row.AgentUUID, err)
		}
	}

	cases := []struct {
		name   string
		filter ListFilter
		want   int64
	}{
		{"no filter", ListFilter{}, 5},
		{"device type physical", ListFilter{ServerSubType: "physical"}, 2},
		{"device type virtual", ListFilter{ServerSubType: "virtual"}, 3},
		{"online state online", ListFilter{OnlineState: model.AgentOnline}, 2},
		// 未装 agent、心跳过期、被封禁，三种都算离线，与 Overview 的口径一致。
		{"online state offline", ListFilter{OnlineState: model.AgentOffline}, 3},
		{"admission status blocked", ListFilter{Status: model.AgentStatusBlocked}, 1},
		{"admission status allowed", ListFilter{Status: model.AgentStatusAllowed}, 4},
		{"asset id", ListFilter{AssetID: "ZC-0002"}, 1},
		{"keyword by hostname", ListFilter{Keyword: "virt-online"}, 1},
		// keyword 只匹配主机名/IP/MAC，设备类型必须走 server_sub_type。
		{"keyword can not express device type", ListFilter{Keyword: "virtual"}, 0},
		{"dimensions combine", ListFilter{ServerSubType: "physical", OnlineState: model.AgentOnline}, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			views, total, _, _, err := svc.ListProjectFor(ctx, admin, projectID, 1, 50, c.filter)
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if total != c.want {
				t.Fatalf("total = %d, want %d", total, c.want)
			}
			if int64(len(views)) != c.want {
				t.Fatalf("views = %d, want %d", len(views), c.want)
			}
		})
	}
}

// 非法筛选值必须在控制面就报错，而不是返回空集让人误以为"没有数据"。
func TestListProjectForRejectsInvalidFilter(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	admin := seedUser(t, "root", true)
	project, err := projectsvc.NewService().Create(ctx, admin, "非法筛选", "bad-filter", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	cases := []struct {
		name   string
		filter ListFilter
	}{
		{"status is admission state only", ListFilter{Status: "offline"}},
		{"online state unknown", ListFilter{OnlineState: "unknown"}},
		{"device type unknown", ListFilter{ServerSubType: "container"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, _, _, err := svc.ListProjectFor(ctx, admin, project.ID, 1, 20, c.filter)
			assertBizError(t, err, apperrors.CodeBadRequest)
		})
	}
}

// 在线状态的判定窗口必须来自离线阈值，而不是硬编码。
func TestToRepoFilterUsesOfflineThreshold(t *testing.T) {
	svc := newTestService(t, 90*time.Second)
	filter := svc.toRepoFilter(ListFilter{OnlineState: model.AgentOnline})
	want := time.Now().Add(-90 * time.Second)
	if diff := filter.OnlineCutoff.Sub(want); diff > time.Second || diff < -time.Second {
		t.Fatalf("online cutoff = %v, want ~%v", filter.OnlineCutoff, want)
	}
}
