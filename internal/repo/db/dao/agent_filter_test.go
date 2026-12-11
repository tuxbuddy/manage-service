package dao

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 在线状态过滤必须对"时间列的存储格式"免疫：SQLite 把时间按原始文本存，
// 不同写入方的格式不同（gorm 写 '2026-12-11T13:00:31.559446+08:00'，
// 其它工具可能写 '2026-12-11 05:00:31+00:00'）。
// 若直接用字符串比大小，格式不同的行会被误判成离线，列表与统计卡就对不上。
func TestListScopedOnlineStateAcrossTimeFormats(t *testing.T) {
	gormDB, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := gormDB.AutoMigrate(&model.Agent{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := &AgentRepository{db: gormDB}
	ctx := context.Background()

	now := time.Now()
	// gorm 写入：ISO 'T' 分隔、带时区。
	if err := gormDB.Create(&model.Agent{AgentUUID: "uuid-gorm-online", Hostname: "gorm-online",
		ProjectID: 1, ServerSubType: "physical", AgentInstalled: true,
		Status: model.AgentStatusAllowed, LastSeenAt: now.Add(-5 * time.Second)}).Error; err != nil {
		t.Fatalf("seed gorm online: %v", err)
	}
	if err := gormDB.Create(&model.Agent{AgentUUID: "uuid-gorm-offline", Hostname: "gorm-offline",
		ProjectID: 1, ServerSubType: "physical", AgentInstalled: true,
		Status: model.AgentStatusAllowed, LastSeenAt: now.Add(-30 * time.Minute)}).Error; err != nil {
		t.Fatalf("seed gorm offline: %v", err)
	}
	// 其它写入方：空格分隔的 UTC 文本。
	rawSeeds := []struct {
		uuid     string
		hostname string
		lastSeen string
	}{
		{"uuid-raw-online", "raw-online", now.Add(-5 * time.Second).UTC().Format("2006-01-02 15:04:05") + "+00:00"},
		{"uuid-raw-offline", "raw-offline", now.Add(-30 * time.Minute).UTC().Format("2006-01-02 15:04:05") + "+00:00"},
	}
	for _, seed := range rawSeeds {
		if err := gormDB.Exec(
			"INSERT INTO agents (agent_uuid, project_id, hostname, server_sub_type, agent_installed, status, registered_at, last_seen_at) "+
				"VALUES (?, 1, ?, 'physical', 1, ?, ?, ?)",
			seed.uuid, seed.hostname, model.AgentStatusAllowed,
			now.UTC().Format("2006-01-02 15:04:05")+"+00:00", seed.lastSeen,
		).Error; err != nil {
			t.Fatalf("seed raw %s: %v", seed.uuid, err)
		}
	}

	cutoff := now.Add(-3 * time.Minute)
	cases := []struct {
		name        string
		onlineState string
		want        int64
	}{
		{"online", model.AgentOnline, 2},
		{"offline", model.AgentOffline, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, total, err := repo.ListScoped(ctx, 1, 50, AgentFilter{
				OnlineState: c.onlineState, OnlineCutoff: cutoff,
			}, []uint64{1}, false)
			if err != nil {
				t.Fatalf("list %s: %v", c.onlineState, err)
			}
			if total != c.want {
				t.Fatalf("%s total = %d, want %d", c.onlineState, total, c.want)
			}
		})
	}
}
