package plugindata

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// data_type=45 解码：合法批次 + attr.engine 透传 + 缺必填字段拒绝 +
// engine 白名单 + 批次上限 + 空批次（[]）= 合法「全量清白」信号。
func TestDecodeBaselineFindings(t *testing.T) {
	raw := zlibRaw(t, buildPluginData("baseline-scanner", DataTypeBaselineFinding, []byte(`[
		{"baseline_id":"accounts_password_minlen_login_defs","title":"Set Password Minimum Length","severity":"medium","engine":"oscap","remediation":"set minlen >= 8"},
		{"baseline_id":"AUTH-9283","title":"No valid password policy","severity":"HIGH","engine":"lynis","category":"AUTH"},
		{"baseline_id":"SHLL-6220","title":"umask","severity":"weird-word","engine":"lynis"}
	]`)))
	payload, err := DecodeTyped(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.BaselineFindings) != 3 {
		t.Fatalf("findings = %d, want 3", len(payload.BaselineFindings))
	}
	if payload.BaselineFindings[0].Engine != "oscap" || payload.BaselineFindings[0].Remediation != "set minlen >= 8" {
		t.Fatalf("finding[0] = %+v", payload.BaselineFindings[0])
	}
	// severity 归一：medium→MEDIUM、未知词→UNKNOWN。
	if payload.BaselineFindings[0].Severity != "MEDIUM" || payload.BaselineFindings[2].Severity != "UNKNOWN" {
		t.Fatalf("severity normalize = %+v", payload.BaselineFindings)
	}

	// 缺必填字段（无 title）。
	bad := zlibRaw(t, buildPluginData("baseline-scanner", DataTypeBaselineFinding, []byte(`[{"baseline_id":"X","engine":"oscap"}]`)))
	if _, err := DecodeTyped(bad); err == nil {
		t.Fatal("missing title should fail")
	}
	// engine 白名单外拒绝。
	badEngine := zlibRaw(t, buildPluginData("baseline-scanner", DataTypeBaselineFinding, []byte(`[{"baseline_id":"X","title":"t","engine":"nessus"}]`)))
	if _, err := DecodeTyped(badEngine); err == nil {
		t.Fatal("unknown engine should fail")
	}
	// 批次上限。
	oversize := make([]byte, 0, 64)
	oversize = append(oversize, '[')
	for i := 0; i < 1001; i++ {
		oversize = append(oversize, []byte(fmt.Sprintf(`{"baseline_id":"R-%d","title":"t","engine":"oscap"},`, i))...)
	}
	oversize[len(oversize)-1] = ']'
	toolarge := zlibRaw(t, buildPluginData("baseline-scanner", DataTypeBaselineFinding, oversize))
	if _, err := DecodeTyped(toolarge); err == nil || !strings.Contains(err.Error(), "max 1000") {
		t.Fatalf("oversize batch should fail with cap message, got %v", err)
	}
	// 空批次（[]）合法 = 「该引擎全量清白」信号，engine 从 Attr 透传。
	empty := zlibRaw(t, buildPluginData("baseline-scanner", DataTypeBaselineFinding, []byte(`[]`)))
	emptyPayload, err := DecodeTyped(empty)
	if err != nil {
		t.Fatalf("empty batch decode: %v", err)
	}
	if len(emptyPayload.BaselineFindings) != 0 {
		t.Fatalf("empty batch findings = %d", len(emptyPayload.BaselineFindings))
	}
	// 插件名不符：解码层放行，dispatch 层拒绝（与 44 同口径）。
	wrong := zlibRaw(t, buildPluginData("os-monitor", DataTypeBaselineFinding, []byte(`[]`)))
	if _, err := DecodeTyped(wrong); err != nil {
		t.Fatalf("decode-level should accept, dispatch-level rejects plugin name: %v", err)
	}
}

// 入库委托接线（service 层）：handler 未装配时 45 上报得到明确错误。
func TestBaselineFindingsDispatch(t *testing.T) {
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
	SetBaselineFindingsHandler(nil)
	agents := dao.NewAgentRepository()
	agent := &model.Agent{AgentUUID: "baseline-scan-agent", Hostname: "baseline-host", Status: model.AgentStatusAllowed}
	if err := agents.Create(context.Background(), agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	raw := zlibRaw(t, buildPluginData("baseline-scanner", DataTypeBaselineFinding, []byte(`[
		{"baseline_id":"AUTH-9283","title":"No valid password policy","severity":"HIGH","engine":"lynis"}
	]`)))
	if _, err := svc.Ingest(context.Background(), agent.ID, raw); err == nil {
		t.Fatal("unwired handler should error")
	}
}
