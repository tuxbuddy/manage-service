package dao

import (
	"context"
	"fmt"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 删除节点必须级联清理 IP 映射与资产清单，否则会留下指向已删节点的孤儿记录，
// 主键复用时新节点还会凭空继承这些数据。
func TestDeleteAgentCascadesAssetRows(t *testing.T) {
	gormDB, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := gormDB.AutoMigrate(&model.Agent{}, &model.InstanceIPMapping{}, &model.InstancePackage{},
		&model.InstancePatch{}, &model.InstancePlugin{}, &model.InstanceSystemArg{},
		&model.InstancePluginData{}, &model.AgentCertificate{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := &AgentRepository{db: gormDB}
	ctx := context.Background()

	agent := &model.Agent{AgentUUID: "uuid-1", Hostname: "host-1", IP: "10.0.0.1"}
	if err := gormDB.Create(agent).Error; err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	other := &model.Agent{AgentUUID: "uuid-2", Hostname: "host-2", IP: "10.0.0.2"}
	if err := gormDB.Create(other).Error; err != nil {
		t.Fatalf("seed other agent: %v", err)
	}

	mappings := []*model.InstanceIPMapping{
		{AgentID: agent.ID, IP: "10.0.0.1"},
		{AgentID: agent.ID, IP: "10.0.0.11"},
		{AgentID: other.ID, IP: "10.0.0.2"},
	}
	if err := gormDB.Create(&mappings).Error; err != nil {
		t.Fatalf("seed mappings: %v", err)
	}
	pkg := &model.InstancePackage{AgentID: agent.ID, Name: "bash"}
	if err := gormDB.Create(pkg).Error; err != nil {
		t.Fatalf("seed package: %v", err)
	}
	plugin := &model.InstancePlugin{AgentID: agent.ID, Name: "sample"}
	if err := gormDB.Create(plugin).Error; err != nil {
		t.Fatalf("seed plugin: %v", err)
	}
	cert := &model.AgentCertificate{AgentID: agent.ID, SerialNumber: "SN-1"}
	if err := gormDB.Create(cert).Error; err != nil {
		t.Fatalf("seed certificate: %v", err)
	}

	if err := repo.Delete(ctx, agent.ID); err != nil {
		t.Fatalf("delete agent: %v", err)
	}

	var mapCount, pkgCount, pluginCount, certCount int64
	gormDB.Model(&model.InstanceIPMapping{}).Where("agent_id = ?", agent.ID).Count(&mapCount)
	gormDB.Model(&model.InstancePackage{}).Where("agent_id = ?", agent.ID).Count(&pkgCount)
	gormDB.Model(&model.InstancePlugin{}).Where("agent_id = ?", agent.ID).Count(&pluginCount)
	gormDB.Model(&model.AgentCertificate{}).Where("agent_id = ?", agent.ID).Count(&certCount)
	if mapCount != 0 || pkgCount != 0 || pluginCount != 0 || certCount != 0 {
		t.Errorf("deleted agent left orphan rows: ip=%d pkg=%d plugin=%d cert=%d",
			mapCount, pkgCount, pluginCount, certCount)
	}

	// 其他节点的资产不能被误删。
	var keepMaps int64
	gormDB.Model(&model.InstanceIPMapping{}).Where("agent_id = ?", other.ID).Count(&keepMaps)
	if keepMaps != 1 {
		t.Errorf("other agent mappings = %d, want 1", keepMaps)
	}
}
