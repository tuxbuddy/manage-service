// inbound_test.go 外部告警入站（issue #38）：Alertmanager/Prometheus 推送 →
// 统一告警实例（source=external）、fingerprint 幂等（firing→update /
// resolved→resolve）、项目/节点绑定与 L1→L2 联动门控。
package alert

import (
	"context"
	"strconv"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// amAlert 构造一条入站告警（AM webhook 归一化后的形态）。
func amAlert(fingerprint, status string, labels, annotations map[string]string) InboundAlert {
	if labels == nil {
		labels = map[string]string{}
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	return InboundAlert{
		Fingerprint: fingerprint, Status: status,
		Labels: labels, Annotations: annotations, Source: "alertmanager",
	}
}

// TestIngestExternalCreatesQueryableInstance 判据 1：推送 AM 格式告警 →
// 控制面产生可查告警实例（source=external，项目/节点绑定）。
func TestIngestExternalCreatesQueryableInstance(t *testing.T) {
	svc, _, _, admin, project, agent, _ := setup(t)
	ctx := context.Background()

	summary, err := svc.IngestExternal(ctx, []InboundAlert{amAlert("fp-1", "firing",
		map[string]string{
			"project_id": "0", // 占位，下面改用真实项目
			"alertname":  "DiskSmartDegraded",
			"severity":   "critical",
			"agent_id":   "0",
		},
		map[string]string{"summary": "SMART 不可纠正扇区劣化"})})
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	// project_id=0 未命中配置缺省 → 该条被拒绝（项目绑定是硬前置）。
	if summary.Rejected != 1 {
		t.Fatalf("summary = %+v, want 1 rejected", summary)
	}

	// 带真实项目与节点标签的推送：入库可查。
	summary, err = svc.IngestExternal(ctx, []InboundAlert{amAlert("fp-1", "firing",
		map[string]string{
			"project_id": itoa(project.ID),
			"alertname":  "DiskSmartDegraded",
			"severity":   "critical",
			"agent_id":   itoa(agent.ID),
		},
		map[string]string{"summary": "SMART 不可纠正扇区劣化", "value": "6"})})
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if summary.Created != 1 {
		t.Fatalf("summary = %+v, want created=1", summary)
	}
	row := latestAlert(t, ctx)
	if row.Source != model.AlertSourceExternal || row.Fingerprint != "fp-1" {
		t.Fatalf("alert source=%q fingerprint=%q", row.Source, row.Fingerprint)
	}
	if row.ProjectID != project.ID || row.AgentID != agent.ID {
		t.Fatalf("binding project=%d agent=%d", row.ProjectID, row.AgentID)
	}
	if row.Kind != "DiskSmartDegraded" || row.Severity != "critical" {
		t.Fatalf("kind=%q severity=%q", row.Kind, row.Severity)
	}
	if row.State != model.AlertStateFiring || row.RuleID != 0 {
		t.Fatalf("state=%q rule_id=%d", row.State, row.RuleID)
	}
	// 判据 1：经查询面可查。
	got, err := svc.GetAlert(ctx, admin, row.ID)
	if err != nil || got.Fingerprint != "fp-1" {
		t.Fatalf("get alert: %v row=%+v", err, got)
	}
}

// TestIngestExternalFingerprintIdempotent 判据 2：重复推送同一 fingerprint
// 不重复建实例——firing→update，resolved→resolve，重复 resolved 幂等跳过。
func TestIngestExternalFingerprintIdempotent(t *testing.T) {
	svc, _, _, admin, project, agent, _ := setup(t)
	ctx := context.Background()
	labels := map[string]string{
		"project_id": itoa(project.ID), "alertname": "HighTemp",
		"agent_id": itoa(agent.ID),
	}

	// 首次 firing → created。
	first, err := svc.IngestExternal(ctx, []InboundAlert{amAlert("fp-dup", "firing", labels, nil)})
	if err != nil || first.Created != 1 {
		t.Fatalf("first = %+v err=%v", first, err)
	}
	// 重复 firing → updated（不开新行、不重复联动/通知）。
	second, err := svc.IngestExternal(ctx, []InboundAlert{amAlert("fp-dup", "firing", labels, nil)})
	if err != nil || second.Updated != 1 || second.Created != 0 {
		t.Fatalf("second = %+v err=%v", second, err)
	}
	if got := alertsCount(t, ctx); got != 1 {
		t.Fatalf("alert rows = %d, want 1", got)
	}
	// resolved → 收敛开口告警。
	third, err := svc.IngestExternal(ctx, []InboundAlert{amAlert("fp-dup", "resolved", labels, nil)})
	if err != nil || third.Resolved != 1 {
		t.Fatalf("third = %+v err=%v", third, err)
	}
	row := latestAlert(t, ctx)
	if row.State != model.AlertStateResolved || row.ResolvedAt == nil {
		t.Fatalf("state=%q resolved_at=%v", row.State, row.ResolvedAt)
	}
	// 重复 resolved → 幂等跳过（无开口可收敛）。
	fourth, err := svc.IngestExternal(ctx, []InboundAlert{amAlert("fp-dup", "resolved", labels, nil)})
	if err != nil || fourth.Skipped != 1 {
		t.Fatalf("fourth = %+v err=%v", fourth, err)
	}
	if got := alertsCount(t, ctx); got != 1 {
		t.Fatalf("alert rows = %d, want 1", got)
	}
	_ = admin
	_ = agent
}

// TestIngestExternalResolvedCancelsDiagnosis 联动诊断在途时收到 resolved →
// 同步取消任务（与人工 resolve 同语义）。
func TestIngestExternalResolvedCancelsDiagnosis(t *testing.T) {
	svc, link, _, _, project, agent, _ := setup(t)
	ctx := context.Background()
	conf.GlobalConfig.Alert.AutoDiagEnabled = true
	conf.GlobalConfig.Alert.InboundAutoDiag = true
	labels := map[string]string{
		"project_id": itoa(project.ID), "alertname": "DiskIOError",
		"agent_id": itoa(agent.ID),
	}
	if _, err := svc.IngestExternal(ctx, []InboundAlert{amAlert("fp-cancel", "firing", labels, nil)}); err != nil {
		t.Fatal(err)
	}
	row := latestAlert(t, ctx)
	if row.State != model.AlertStateDiagnosing || row.DiagnosisTaskID == 0 {
		t.Fatalf("state=%q task=%d, want diagnosing", row.State, row.DiagnosisTaskID)
	}
	if create, _ := link.calls(); create != 1 {
		t.Fatalf("linker create = %d, want 1", create)
	}
	if _, err := svc.IngestExternal(ctx, []InboundAlert{amAlert("fp-cancel", "resolved", labels, nil)}); err != nil {
		t.Fatal(err)
	}
	if got := latestAlert(t, ctx); got.State != "resolved" || got.ResolutionReason != "upstream" || got.DiagnosisStatus != "canceled" {
		t.Fatalf("upstream resolution lost diagnosis status: %+v", got)
	}
	if _, cancel := link.calls(); cancel != 1 {
		t.Fatalf("linker cancel = %d, want 1 (resolved 同步取消在途诊断)", cancel)
	}
}

// TestIngestExternalLinkageGates 判据 3：外部告警可触发 L1→L2（双门控
// 开 → fake linker 收到联动请求；入站授权关 → 只记抑制原因不下发）。
func TestIngestExternalLinkageGates(t *testing.T) {
	svc, link, _, _, project, agent, _ := setup(t)
	ctx := context.Background()
	labels := map[string]string{
		"project_id": itoa(project.ID), "alertname": "BlockIOSlow",
		"agent_id": itoa(agent.ID), "template": "blockio_slow",
	}

	// 入站授权关（缺省）：不下发，抑制原因留痕。
	if _, err := svc.IngestExternal(ctx, []InboundAlert{amAlert("fp-gate", "firing", labels, nil)}); err != nil {
		t.Fatal(err)
	}
	row := latestAlert(t, ctx)
	if row.SuppressedReason != "inbound_requires_manual_diagnosis" {
		t.Fatalf("suppressed = %q", row.SuppressedReason)
	}
	if create, _ := link.calls(); create != 0 {
		t.Fatalf("linker create = %d, want 0", create)
	}
	// 关闭首条，打开双门控 → 联动下发。
	if _, err := svc.ResolveAlert(ctx, mustAdmin(t, ctx), row.ID); err != nil {
		t.Fatal(err)
	}
	conf.GlobalConfig.Alert.AutoDiagEnabled = true
	conf.GlobalConfig.Alert.InboundAutoDiag = true
	if _, err := svc.IngestExternal(ctx, []InboundAlert{amAlert("fp-gate2", "firing", labels, nil)}); err != nil {
		t.Fatal(err)
	}
	row2 := latestAlert(t, ctx)
	if row2.State != model.AlertStateDiagnosing || row2.DiagnosisTaskID == 0 {
		t.Fatalf("state=%q task=%d, want diagnosing", row2.State, row2.DiagnosisTaskID)
	}
	if link.lastReq.ProjectID != project.ID || link.lastReq.AgentID != agent.ID {
		t.Fatalf("link request = %+v", link.lastReq)
	}
	// 模板走 labels 的 template（白名单内）→ 诊断域收到该模板。
	if link.lastReq.Template != model.DiagnosisTemplateBlockIOSlow {
		t.Fatalf("template = %q, want blockio_slow", link.lastReq.Template)
	}
}

// TestIngestExternalAgentBinding 节点绑定：agent_id 显式绑定；instance 标签
// 按 hostname 回落；都缺则入库但不联动（抑制原因 external_agent_unresolved）。
func TestIngestExternalAgentBinding(t *testing.T) {
	svc, link, _, _, project, agent, _ := setup(t)
	ctx := context.Background()
	conf.GlobalConfig.Alert.AutoDiagEnabled = true
	conf.GlobalConfig.Alert.InboundAutoDiag = true

	// instance 标签（host:port 形态）→ hostname 匹配。
	byInstance, err := svc.IngestExternal(ctx, []InboundAlert{amAlert("fp-inst", "firing",
		map[string]string{
			"project_id": itoa(project.ID), "alertname": "NetFlap",
			"instance": agent.Hostname + ":9100",
		}, nil)})
	if err != nil || byInstance.Created != 1 {
		t.Fatalf("byInstance = %+v err=%v", byInstance, err)
	}
	row := latestAlert(t, ctx)
	if row.AgentID != agent.ID {
		t.Fatalf("instance 绑定 agent=%d, want %d", row.AgentID, agent.ID)
	}

	// 无节点标签：入库但抑制联动。
	byNone, err := svc.IngestExternal(ctx, []InboundAlert{amAlert("fp-none", "firing",
		map[string]string{"project_id": itoa(project.ID), "alertname": "NoAgent"}, nil)})
	if err != nil || byNone.Created != 1 {
		t.Fatalf("byNone = %+v err=%v", byNone, err)
	}
	row2 := latestAlert(t, ctx)
	if row2.AgentID != 0 {
		t.Fatalf("agent_id = %d, want 0", row2.AgentID)
	}
	if row2.SuppressedReason != "external_agent_unresolved" {
		t.Fatalf("suppressed = %q", row2.SuppressedReason)
	}
	if create, _ := link.calls(); create != 1 {
		t.Fatalf("linker create = %d, want 1 (仅已绑定节点联动)", create)
	}
}

// TestIngestExternalNoTokenConfigDisabled 入站缺省禁用由配置面把守（handler
// 层返回 404）；服务层另测缺省项目拒绝：project_id 标签与配置缺省都缺。
func TestIngestExternalMissingProjectRejected(t *testing.T) {
	svc, _, _, _, _, _, _ := setup(t)
	ctx := context.Background()
	summary, err := svc.IngestExternal(ctx, []InboundAlert{amAlert("fp-x", "firing",
		map[string]string{"alertname": "NoProject"}, nil)})
	if err != nil {
		t.Fatal(err)
	}
	if summary.Rejected != 1 || summary.Results[0].Reason == "" {
		t.Fatalf("summary = %+v", summary)
	}
	// 配置缺省项目回落。
	conf.GlobalConfig.Alert.InboundProjectID = 424242
	defer func() { conf.GlobalConfig.Alert.InboundProjectID = 0 }()
	summary, err = svc.IngestExternal(ctx, []InboundAlert{amAlert("fp-y", "firing",
		map[string]string{"alertname": "DefaultProject"}, nil)})
	if err != nil {
		t.Fatal(err)
	}
	if summary.Rejected != 1 || summary.Results[0].Reason != "project 424242 not found" {
		t.Fatalf("summary = %+v", summary)
	}
}

// TestIngestExternalLabelFallbackFingerprint 未携带 fingerprint（Prometheus
// 推送形态）→ 由 labels 确定性计算：同 labels 必得同指纹（幂等前提）。
func TestIngestExternalLabelFallbackFingerprint(t *testing.T) {
	svc, _, _, _, project, _, _ := setup(t)
	ctx := context.Background()
	labels := map[string]string{
		"project_id": itoa(project.ID), "alertname": "PromAlert",
		"instance": "10.0.0.9:9100",
	}
	first, err := svc.IngestExternal(ctx, []InboundAlert{amAlert("", "firing", labels, nil)})
	if err != nil || first.Created != 1 {
		t.Fatalf("first = %+v err=%v", first, err)
	}
	second, err := svc.IngestExternal(ctx, []InboundAlert{amAlert("", "firing", labels, nil)})
	if err != nil || second.Updated != 1 {
		t.Fatalf("second = %+v err=%v", second, err)
	}
	if got := alertsCount(t, ctx); got != 1 {
		t.Fatalf("alert rows = %d, want 1", got)
	}
	if first.Results[0].Fingerprint != second.Results[0].Fingerprint {
		t.Fatalf("fingerprint 不稳定: %q vs %q",
			first.Results[0].Fingerprint, second.Results[0].Fingerprint)
	}
}

// mustAdmin 取种子管理员（联动取消等断言用）。
func mustAdmin(t *testing.T, ctx context.Context) *model.User {
	t.Helper()
	admin, err := dao.NewUserRepository().GetByUsername(ctx, "root")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	return admin
}

func itoa(v uint64) string {
	return strconv.FormatUint(v, 10)
}
