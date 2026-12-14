package k8s

// service_test.go K8s 元数据摄入测试（manage-service#40）：
// 替换语义 / 稳定 resource_id / 关联链标签 / 结构化 unsupported /
// 判据 2（入参与存储均无凭据字段）。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// setup 每用例独立内存库 + 一台在线节点。
func setup(t *testing.T) (*Service, *model.Agent) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ctx := context.Background()
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "uuid-k8s-1", ProjectID: 1, Hostname: "node-1",
		IP: "10.0.0.5", Arch: "arm64", Status: model.AgentStatusAllowed,
		AgentInstalled: true, RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	return NewService(), agent
}

// sampleReport 构造一份两类资源齐备的上报快照。
func sampleReport() Report {
	return Report{
		CollectedAt: time.Now().UTC(),
		Node: &NodeReport{
			UID: "node-uid-9", Name: "node-1",
			Labels:         map[string]string{"kubernetes.io/hostname": "node-1"},
			Phase:          "Ready",
			KubeletVersion: "v1.31.0",
			Capacity:       map[string]string{"cpu": "8", "memory": "32Gi"},
			APIStatus:      "ok",
		},
		Containers: []ContainerReport{
			{ID: "c-aaa", Name: "nginx", Image: "nginx:1.25", State: "running",
				Namespace: "prod", PodName: "web-7f9", PodUID: "pod-uid-1",
				SandboxID: "sb-1", CreatedAt: "2026-12-14T00:00:00Z"},
			{ID: "c-bbb", Name: "sidecar", Image: "sidecar:v1", State: "exited",
				Namespace: "prod", PodName: "web-7f9", PodUID: "pod-uid-1"},
		},
		Status: StatusReport{ContainersSupported: true, NodeSupported: true},
	}
}

func TestIngestProducesBothKinds(t *testing.T) {
	svc, agent := setup(t)
	ctx := context.Background()
	count, err := svc.Ingest(ctx, agent.ID, sampleReport())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if count != 3 {
		t.Fatalf("count = %d, want 3", count)
	}
	rows, err := dao.NewK8sResourceRepository().ListScoped(ctx, nil, "", 100)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	byKind := map[string]*dao.K8sResourceRow{}
	for _, row := range rows {
		byKind[row.Kind] = row
	}
	node := byKind[KindNode]
	if node == nil {
		t.Fatal("k8s.node row missing")
	}
	// 稳定 id：Node uid 主形态；关联标签闭合 host / capacity / api 状态。
	if node.ResourceID != "node-uid-9" || node.Status != "Ready" {
		t.Fatalf("node row = %+v", node)
	}
	nodeLabels := UnmarshalLabels(node.LabelsJSON)
	if nodeLabels["host_id"] != "uuid-k8s-1" ||
		nodeLabels["capacity.cpu"] != "8" ||
		nodeLabels["kubelet_version"] != "v1.31.0" ||
		nodeLabels["api_status"] != "ok" {
		t.Fatalf("node labels = %v", nodeLabels)
	}
	var container *dao.K8sResourceRow
	for _, row := range rows {
		if row.Kind == KindContainer && row.ResourceUID == "c-aaa" {
			container = row
		}
	}
	if container == nil {
		t.Fatal("container.instance row c-aaa missing")
	}
	// 稳定 id：container-<agent_uuid>-<cid> 复合形态（跨节点不撞）。
	if container.ResourceID != "container-uuid-k8s-1-c-aaa" ||
		container.Namespace != "prod" || container.Status != "running" {
		t.Fatalf("container row = %+v", container)
	}
	containerLabels := UnmarshalLabels(container.LabelsJSON)
	if containerLabels["pod.uid"] != "pod-uid-1" ||
		containerLabels["pod.name"] != "web-7f9" ||
		containerLabels["image"] != "nginx:1.25" ||
		containerLabels["host_id"] != "uuid-k8s-1" {
		t.Fatalf("container labels = %v", containerLabels)
	}
}

func TestIngestReplaceSemantics(t *testing.T) {
	svc, agent := setup(t)
	ctx := context.Background()
	if _, err := svc.Ingest(ctx, agent.ID, sampleReport()); err != nil {
		t.Fatalf("first ingest: %v", err)
	}
	// 第二轮：容器消亡（只剩 1 个）+ Node 降级 unsupported。
	next := sampleReport()
	next.Containers = next.Containers[:1]
	next.Node.Phase = ""
	next.Node.APIStatus = "unsupported"
	next.Node.APIReason = "node_api_not_configured"
	if _, err := svc.Ingest(ctx, agent.ID, next); err != nil {
		t.Fatalf("second ingest: %v", err)
	}
	rows, err := dao.NewK8sResourceRepository().ListScoped(ctx, nil, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2（消亡容器被替换删除）", len(rows))
	}
	for _, row := range rows {
		if row.Kind == KindNode && row.Status != "unsupported" {
			t.Fatalf("node status = %q, want unsupported", row.Status)
		}
		if row.Kind == KindContainer && row.ResourceUID != "c-aaa" {
			t.Fatalf("container = %+v", row)
		}
	}
	// 空快照 = 清空该 agent 的全部行。
	if _, err := svc.Ingest(ctx, agent.ID, Report{
		CollectedAt: time.Now().UTC(), Containers: []ContainerReport{},
	}); err != nil {
		t.Fatalf("empty ingest: %v", err)
	}
	rows, _ = dao.NewK8sResourceRepository().ListScoped(ctx, nil, "", 100)
	if len(rows) != 0 {
		t.Fatalf("rows after empty snapshot = %d, want 0", len(rows))
	}
}

func TestIngestNodeBridgeIDAndUnknownAgent(t *testing.T) {
	svc, agent := setup(t)
	ctx := context.Background()
	// Node uid 缺失 → k8snode-<agent_uuid> 桥接稳定 id。
	report := sampleReport()
	report.Node.UID = ""
	report.Containers = nil
	if _, err := svc.Ingest(ctx, agent.ID, report); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	rows, err := dao.NewK8sResourceRepository().ListScoped(ctx, nil, KindNode, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %d err %v", len(rows), err)
	}
	if rows[0].ResourceID != "k8snode-uuid-k8s-1" {
		t.Fatalf("bridge id = %q", rows[0].ResourceID)
	}
	// 未知 agent → ErrRecordNotFound（handler 映射 404）。
	if _, err := svc.Ingest(ctx, 424242, sampleReport()); err == nil {
		t.Fatal("unknown agent accepted")
	}
}

// TestIngestHasNoCredentialFields 判据 2（控制面侧）：入参 DTO 与落库行
// 的序列化形态都不含任何凭据字段——控制面在类型上不可能落 kubeconfig。
func TestIngestHasNoCredentialFields(t *testing.T) {
	svc, agent := setup(t)
	ctx := context.Background()
	report := sampleReport()
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	assertNoCredentialFields(t, string(raw))

	if _, err := svc.Ingest(ctx, agent.ID, report); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	rows, err := dao.NewK8sResourceRepository().ListScoped(ctx, nil, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		rowRaw, err := json.Marshal(row)
		if err != nil {
			t.Fatalf("marshal row: %v", err)
		}
		assertNoCredentialFields(t, string(rowRaw))
	}
}

// assertNoCredentialFields 断言 JSON 文本不出现凭据键（token/credential/
// kubeconfig/secret/cert）。
func assertNoCredentialFields(t *testing.T, raw string) {
	t.Helper()
	lower := strings.ToLower(raw)
	for _, forbidden := range []string{
		`"token`, `"credential`, `"kubeconfig`, `"secret`, `"cert`,
	} {
		if strings.Contains(lower, forbidden) {
			t.Fatalf("credential field %q leaked into payload: %s", forbidden, raw)
		}
	}
}
