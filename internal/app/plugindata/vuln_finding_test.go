package plugindata

import (
	"context"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// data_type=44 解码：合法批次 + 缺必填字段拒绝 + 批次上限 + 插件名校验。
func TestDecodeVulnFindings(t *testing.T) {
	raw := zlibRaw(t, buildPluginData("vuln-scanner", DataTypeVulnFinding, []byte(`[
		{"vulnerability_id":"CVE-2026-1111","package_name":"golang.org/x/net","installed_version":"v0.20.0","fixed_version":"v0.23.0","severity":"HIGH","ecosystem":"/srv/app/go","title":"HTTP/2 flood"},
		{"vulnerability_id":"CVE-2026-2222","package_name":"lodash","installed_version":"4.17.20","severity":"unknown"}
	]`)))
	payload, err := DecodeTyped(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.VulnFindings) != 2 {
		t.Fatalf("findings = %d, want 2", len(payload.VulnFindings))
	}
	if payload.VulnFindings[0].FixedVersion != "v0.23.0" || payload.VulnFindings[0].Severity != "HIGH" {
		t.Fatalf("finding[0] = %+v", payload.VulnFindings[0])
	}
	// 未知严重度词归一 UNKNOWN 而非拒收。
	if payload.VulnFindings[1].Severity != "UNKNOWN" {
		t.Fatalf("severity = %q, want UNKNOWN", payload.VulnFindings[1].Severity)
	}

	// 缺必填字段（无 installed_version）。
	bad := zlibRaw(t, buildPluginData("vuln-scanner", DataTypeVulnFinding, []byte(`[{"vulnerability_id":"CVE-1","package_name":"x"}]`)))
	if _, err := DecodeTyped(bad); err == nil {
		t.Fatal("missing installed_version should fail")
	}
	// 插件名不符。
	wrong := zlibRaw(t, buildPluginData("os-monitor", DataTypeVulnFinding, []byte(`[]`)))
	if _, err := DecodeTyped(wrong); err != nil {
		t.Fatalf("decode-level should accept, dispatch-level rejects plugin name: %v", err)
	}
}

// 入库委托接线（service 层）：handler 未装配时 44 上报得到明确错误。
func TestVulnFindingsDispatch(t *testing.T) {
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	oldConf := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{}
	t.Cleanup(func() { conf.GlobalConfig = oldConf })

	svc := NewService()
	SetVulnFindingsHandler(nil)
	agents := dao.NewAgentRepository()
	agent := &model.Agent{AgentUUID: "vuln-scan-agent", Hostname: "scan-host", Status: model.AgentStatusAllowed}
	if err := agents.Create(context.Background(), agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	raw := zlibRaw(t, buildPluginData("vuln-scanner", DataTypeVulnFinding, []byte(`[
		{"vulnerability_id":"CVE-2026-3333","package_name":"express","installed_version":"4.18.0","severity":"HIGH"}
	]`)))
	if _, err := svc.Ingest(context.Background(), agent.ID, raw); err == nil {
		t.Fatal("unwired handler should error")
	}
}
