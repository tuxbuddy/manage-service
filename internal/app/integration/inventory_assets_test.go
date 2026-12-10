package integration

import (
	"context"
	"strconv"
	"strings"
	"testing"

	instancesvc "github.com/tuxbuddy/manage-service/internal/app/instance"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 主机资产四类（用户 / 网卡 / 磁盘 / PCI）的上报 → 入库 → 读回闭环，
// 以及两条容易出错的语义：
//  1. 整表替换：第二次上报只带 1 块盘时，旧挂载点不能残留；
//  2. 向后兼容：老版本 agent 不带资产字段时，四类应为空而不是保留上一次的旧数据。
func TestInventoryAssetsRoundTrip(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := instancesvc.NewService()

	payload := instancesvc.InventoryPayload{
		OSKernel: "6.6",
		Users: []instancesvc.InventoryUser{
			{Name: "root", UID: "0", GID: "0", Group: "root", Home: "/root", Shell: "/bin/bash", LastLogin: "从未登录"},
			{Name: "deploy", UID: "1000", GID: "1000", Group: "deploy", Home: "/home/deploy", Shell: "/bin/sh"},
		},
		NICs: []instancesvc.InventoryNIC{
			{Name: "eth0", MAC: "aa:bb:cc:dd:ee:01", MTU: 1500, State: "up", IPs: "10.0.0.1/24,fe80::1/64"},
			{Name: "lo", MAC: "", MTU: 65536, State: "up", IPs: "127.0.0.1/8"},
		},
		Disks: []instancesvc.InventoryDisk{
			{Device: "/dev/sda1", MountPoint: "/", Filesystem: "ext4", TotalBytes: 100, UsedBytes: 60, AvailBytes: 40},
			{Device: "tmpfs", MountPoint: "/run", Filesystem: "tmpfs", TotalBytes: 10, UsedBytes: 1, AvailBytes: 9},
		},
		PCI: []instancesvc.InventoryPCIDevice{
			{Slot: "00:00.0", Type: "Host bridge", Vendor: "Intel Corporation Device 1234"},
		},
	}
	if err := svc.ReplaceInventory(ctx, e.agent.ID, payload); err != nil {
		t.Fatalf("replace inventory: %v", err)
	}

	view, err := svc.GetInventory(ctx, e.admin, e.agent.ID)
	if err != nil {
		t.Fatalf("get inventory: %v", err)
	}
	if len(view.Users) != 2 || len(view.NICs) != 2 || len(view.Disks) != 2 || len(view.PCI) != 1 {
		t.Fatalf("asset counts = users %d nics %d disks %d pci %d, want 2/2/2/1",
			len(view.Users), len(view.NICs), len(view.Disks), len(view.PCI))
	}
	var rootChecked bool
	for _, user := range view.Users {
		if user.Name != "root" {
			continue
		}
		rootChecked = true
		if user.GroupName != "root" || user.Shell != "/bin/bash" || user.LastLogin != "从未登录" {
			t.Fatalf("root row = %+v", user)
		}
	}
	if !rootChecked {
		t.Fatal("root user missing from inventory view")
	}
	if view.Disks[0].TotalBytes != 10 && view.Disks[0].TotalBytes != 100 {
		t.Fatalf("disk total bytes lost: %+v", view.Disks[0])
	}
	if view.PCI[0].DeviceType != "Host bridge" || view.PCI[0].Vendor == "" {
		t.Fatalf("pci row = %+v", view.PCI[0])
	}

	// 整表替换：只报 1 块盘，旧的两条必须消失。
	payload.Disks = []instancesvc.InventoryDisk{
		{Device: "/dev/sdb1", MountPoint: "/data", Filesystem: "xfs", TotalBytes: 200, UsedBytes: 50, AvailBytes: 150},
	}
	if err := svc.ReplaceInventory(ctx, e.agent.ID, payload); err != nil {
		t.Fatalf("replace inventory (2nd): %v", err)
	}
	view, err = svc.GetInventory(ctx, e.admin, e.agent.ID)
	if err != nil {
		t.Fatalf("get inventory (2nd): %v", err)
	}
	if len(view.Disks) != 1 || view.Disks[0].MountPoint != "/data" {
		t.Fatalf("disks after replace = %+v, want single /data", view.Disks)
	}

	// 向后兼容：老 agent 不带资产字段 → 四类清空，而不是留旧值。
	if err := svc.ReplaceInventory(ctx, e.agent.ID, instancesvc.InventoryPayload{OSKernel: "6.6"}); err != nil {
		t.Fatalf("replace inventory (legacy): %v", err)
	}
	view, err = svc.GetInventory(ctx, e.admin, e.agent.ID)
	if err != nil {
		t.Fatalf("get inventory (legacy): %v", err)
	}
	if len(view.Users) != 0 || len(view.NICs) != 0 || len(view.Disks) != 0 || len(view.PCI) != 0 {
		t.Fatalf("legacy payload kept stale assets: users %d nics %d disks %d pci %d",
			len(view.Users), len(view.NICs), len(view.Disks), len(view.PCI))
	}
}

// 超长字段必须按列宽截断：SQLite 不校验 varchar，MySQL 会让整条 INSERT 失败，
// 一个 300 字符的用户名就能让该节点本轮资产整体丢失（与插件快照写回同类问题）。
// 同时验证单类条数上限，防止异常 agent 用超大数组撑爆库。
func TestInventoryAssetsTruncateAndCap(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := instancesvc.NewService()

	longName := strings.Repeat("u", 300)
	longMount := "/" + strings.Repeat("m", 300)
	users := make([]instancesvc.InventoryUser, 0, 6000)
	users = append(users, instancesvc.InventoryUser{Name: longName, UID: strings.Repeat("1", 40), Group: longName})
	for i := 0; i < 5999; i++ {
		users = append(users, instancesvc.InventoryUser{Name: "u" + strconv.Itoa(i), UID: strconv.Itoa(i)})
	}
	payload := instancesvc.InventoryPayload{
		Users: users,
		Disks: []instancesvc.InventoryDisk{{MountPoint: longMount, Device: longMount, Filesystem: strings.Repeat("f", 100)}},
		PCI: []instancesvc.InventoryPCIDevice{{
			Slot: strings.Repeat("s", 100), Type: strings.Repeat("t", 200), Vendor: strings.Repeat("v", 300),
		}},
	}
	if err := svc.ReplaceInventory(ctx, e.agent.ID, payload); err != nil {
		t.Fatalf("replace inventory: %v", err)
	}
	view, err := svc.GetInventory(ctx, e.admin, e.agent.ID)
	if err != nil {
		t.Fatalf("get inventory: %v", err)
	}
	if len(view.Users) != maxInventoryAssetRowsForTest {
		t.Fatalf("users = %d, want capped %d", len(view.Users), maxInventoryAssetRowsForTest)
	}
	var longUser *model.InstanceUser
	for _, user := range view.Users {
		if strings.HasPrefix(user.Name, "uuuu") {
			longUser = user
			break
		}
	}
	if longUser == nil {
		t.Fatal("long user name row missing after cap")
	}
	if len([]rune(longUser.Name)) != 128 || len([]rune(longUser.GroupName)) != 128 || len([]rune(longUser.UID)) != 32 {
		t.Fatalf("user fields not truncated: name=%d group=%d uid=%d",
			len([]rune(longUser.Name)), len([]rune(longUser.GroupName)), len([]rune(longUser.UID)))
	}
	if len(view.Disks) != 1 || len([]rune(view.Disks[0].MountPoint)) != 255 ||
		len([]rune(view.Disks[0].Filesystem)) != 64 {
		t.Fatalf("disk fields not truncated: %+v", view.Disks[0])
	}
	if len(view.PCI) != 1 || len([]rune(view.PCI[0].Slot)) != 64 ||
		len([]rune(view.PCI[0].DeviceType)) != 128 || len([]rune(view.PCI[0].Vendor)) != 255 {
		t.Fatalf("pci fields not truncated: %+v", view.PCI[0])
	}
}

// maxInventoryAssetRowsForTest 与 app 层 maxInventoryAssetRows 保持一致。
const maxInventoryAssetRowsForTest = 5000
