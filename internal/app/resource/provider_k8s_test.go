package resource

// provider_k8s_test.go k8s Provider 测试（manage-service#40 判据）：
//   - 判据 1：agent 上报快照 → k8s.node 与 container.instance 产出并接入
//     既有 Resource Contract（统一列表 + 稳定 id 解析 + 项目可见性）；
//   - 判据 2：控制面存储无凭据字段（摄入侧由 k8s 包测试锁死，此处对
//     Provider 归一化输出再断言一次）；
//   - 判据 3：Provider 能力声明只读（read_only 目录字段 + 结构性无写面）。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/app/k8s"
)

// ingestK8sReport 用摄入服务把一份快照落到某 agent 名下（端到端起点）。
func ingestK8sReport(t *testing.T, agentID uint64, report k8s.Report) {
	t.Helper()
	if _, err := k8s.NewService().Ingest(context.Background(), agentID, report); err != nil {
		t.Fatalf("ingest: %v", err)
	}
}

// sampleK8sReport 与 k8s 包测试同构的快照（Node uid + 两容器）。
func sampleK8sReport() k8s.Report {
	return k8s.Report{
		CollectedAt: time.Now().UTC(),
		Node: &k8s.NodeReport{
			UID: "node-uid-9", Name: "node-1",
			Labels:    map[string]string{"kubernetes.io/hostname": "node-1"},
			Phase:     "Ready",
			Capacity:  map[string]string{"cpu": "8"},
			APIStatus: "ok",
		},
		Containers: []k8s.ContainerReport{
			{ID: "c-aaa", Name: "nginx", Image: "nginx:1.25", State: "running",
				Namespace: "prod", PodName: "web-7f9", PodUID: "pod-uid-1"},
			{ID: "c-bbb", Name: "sidecar", Image: "sidecar:v1", State: "exited",
				Namespace: "prod", PodName: "web-7f9", PodUID: "pod-uid-1"},
		},
		Status: k8s.StatusReport{ContainersSupported: true, NodeSupported: true},
	}
}

// TestK8sProviderEndToEnd 判据 1：控制面下发面（agent 上报）→ 节点侧快照
// 落库 → k8s Provider 产出两种 kind → 统一列表与稳定 id 解析可用。
func TestK8sProviderEndToEnd(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()
	ingestK8sReport(t, agent.ID, sampleK8sReport())

	provider := NewK8sProvider()
	if provider.Name() != "k8s" || provider.Source() != ProviderSourceK8s {
		t.Fatalf("identity = %q/%q", provider.Name(), provider.Source())
	}
	kinds := provider.Kinds()
	if len(kinds) != 2 || kinds[0] != KindK8sNode ||
		kinds[1] != KindContainerInstance {
		t.Fatalf("kinds = %v", kinds)
	}

	rows, err := provider.List(ctx, Scope{ProjectIDs: []uint64{project.ID}})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3 (1 node + 2 containers)", len(rows))
	}
	byKind := map[string]*Resource{}
	for _, row := range rows {
		byKind[row.Kind] = row
	}
	node := byKind[KindK8sNode]
	if node == nil || node.ID != "node-uid-9" || node.Source != ProviderSourceK8s ||
		node.Status != "Ready" || node.Hostname != "node-1" {
		t.Fatalf("node resource = %+v", node)
	}
	// 关联链：host_id 指向 linux.host、capacity 归入 labels。
	if node.Labels["host_id"] != agent.AgentUUID ||
		node.Labels["capacity.cpu"] != "8" {
		t.Fatalf("node labels = %v", node.Labels)
	}
	var container *Resource
	for _, row := range rows {
		if row.Kind == KindContainerInstance &&
			row.ID == "container-"+agent.AgentUUID+"-c-aaa" {
			container = row
		}
	}
	if container == nil {
		t.Fatalf("container resource missing: %+v", rows)
	}
	if container.Source != ProviderSourceK8s ||
		container.Labels["pod.uid"] != "pod-uid-1" ||
		container.Labels["namespace"] != "prod" ||
		container.Labels["image"] != "nginx:1.25" ||
		container.Labels["host_id"] != agent.AgentUUID {
		t.Fatalf("container = %+v", container)
	}
	// 判据 2（Provider 输出侧）：归一化视图同样无凭据字段。
	raw, err := json.Marshal(rows)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, forbidden := range []string{`"token`, `"credential`, `"kubeconfig`} {
		if strings.Contains(strings.ToLower(string(raw)), forbidden) {
			t.Fatalf("credential field %q in provider output: %s", forbidden, raw)
		}
	}

	// 统一列表面（Service.ListResources，注入 k8s Provider）。
	svc.registry = NewRegistry()
	svc.registry.MustRegister(NewK8sProvider())
	got, total, _, _, err := svc.ListResources(ctx, admin, 1, 50,
		KindK8sNode, "")
	if err != nil || total != 1 || got[0].ID != "node-uid-9" {
		t.Fatalf("list k8s.node = %+v total %d err %v", got, total, err)
	}
	got, total, _, _, err = svc.ListResources(ctx, admin, 1, 50,
		"", "k8s")
	if err != nil || total != 3 {
		t.Fatalf("list source=k8s total %d err %v", total, err)
	}
	for _, row := range got {
		if row.Source != ProviderSourceK8s {
			t.Fatalf("source = %q", row.Source)
		}
	}

	// 稳定 id 解析面（GET /resources/:id 的 service 面）：Node uid 与
	// container 复合 id 都走同一 Resolve。
	res, err := svc.Resolve(ctx, admin, "node-uid-9")
	if err != nil || res.Kind != KindK8sNode || res.ID != "node-uid-9" {
		t.Fatalf("resolve node = %+v err %v", res, err)
	}
	res, err = svc.Resolve(ctx, admin,
		"container-"+agent.AgentUUID+"-c-aaa")
	if err != nil || res.Kind != KindContainerInstance {
		t.Fatalf("resolve container = %+v err %v", res, err)
	}
	// Get：scope 外 → nil（不视为错误）。
	if got, err := provider.Get(ctx, Scope{ProjectIDs: []uint64{424242}},
		"node-uid-9"); err != nil || got != nil {
		t.Fatalf("out-of-scope get = %+v err %v", got, err)
	}
	// Get：未知 id → nil。
	if got, err := provider.Get(ctx, Scope{}, "no-such-id"); err != nil || got != nil {
		t.Fatalf("missing get = %+v err %v", got, err)
	}
}

// TestK8sProviderScopeAndKindFilter 项目可见性与 kind 过滤（越权资源隐藏、
// 系统侧全量）。
func TestK8sProviderScopeAndKindFilter(t *testing.T) {
	_, _, project, agent := setup(t)
	ctx := context.Background()
	ingestK8sReport(t, agent.ID, sampleK8sReport())

	provider := NewK8sProvider()
	// 范围外项目：空结果（存在性不泄露）。
	if rows, err := provider.List(ctx, Scope{ProjectIDs: []uint64{424242}}); err != nil ||
		len(rows) != 0 {
		t.Fatalf("out-of-scope rows = %d err %v", len(rows), err)
	}
	// kind 过滤：只出 container.instance。
	rows, err := provider.List(ctx, Scope{Kind: KindContainerInstance,
		ProjectIDs: []uint64{project.ID}})
	if err != nil || len(rows) != 2 {
		t.Fatalf("kind filter rows = %d err %v", len(rows), err)
	}
	for _, row := range rows {
		if row.Kind != KindContainerInstance {
			t.Fatalf("kind = %q", row.Kind)
		}
	}
	// 无关 kind（linux.host）→ 空（不越界产出别的 kind）。
	if rows, err := provider.List(ctx, Scope{Kind: KindLinuxHost,
		ProjectIDs: []uint64{project.ID}}); err != nil || len(rows) != 0 {
		t.Fatalf("linux.host rows = %d err %v", len(rows), err)
	}
	// 系统侧（空 scope）全量。
	if rows, err := provider.List(ctx, Scope{}); err != nil || len(rows) != 3 {
		t.Fatalf("system rows = %d err %v", len(rows), err)
	}
}

// TestK8sProviderReadOnlyDeclaration 判据 3：Provider 能力声明为只读——
// 目录字段 read_only=true、kinds 双注册；写操作面不存在（Provider 接口
// 结构性只有 List/Get，HTTP 面唯一写入口是 agent 摄入端点，控制台无
// k8s 写路由——由 routeinv 清单门禁守护）。
func TestK8sProviderReadOnlyDeclaration(t *testing.T) {
	svc, _, _, _ := setup(t)
	svc.registry = NewRegistry()
	svc.registry.MustRegister(NewK8sProvider())
	svc.registry.MustRegister(NewAgentsProvider())

	provs := svc.Providers()
	if len(provs) != 2 {
		t.Fatalf("providers = %d, want 2", len(provs))
	}
	var k8sEntry map[string]any
	for _, entry := range provs {
		if entry["name"] == "k8s" {
			k8sEntry = entry
		}
	}
	if k8sEntry == nil {
		t.Fatal("k8s provider missing from directory")
	}
	if readOnly, ok := k8sEntry["read_only"].(bool); !ok || !readOnly {
		t.Fatalf("k8s read_only declaration = %v", k8sEntry["read_only"])
	}
	kinds, ok := k8sEntry["kinds"].([]string)
	if !ok || len(kinds) != 2 {
		t.Fatalf("kinds = %v", k8sEntry["kinds"])
	}
	// manage-service#59 判据 1/2：目录逐条带 risk_level / approval_required，
	// k8s 取值与 Capability Contract §9.1 一致（low / false）。
	if risk, ok := k8sEntry["risk_level"].(string); !ok || risk != RiskLow {
		t.Fatalf("k8s risk_level = %v, want %q（契约 §9.1）",
			k8sEntry["risk_level"], RiskLow)
	}
	if approval, ok := k8sEntry["approval_required"].(bool); !ok || approval {
		t.Fatalf("k8s approval_required = %v, want false（契约 §9.1）",
			k8sEntry["approval_required"])
	}
	// inventory 同样是只读声明（Provider 契约整体无写方法），且两个新字段
	// 必须都存在——缺字段即视为未声明，不允许缺省。
	for _, entry := range provs {
		if readOnly, ok := entry["read_only"].(bool); !ok || !readOnly {
			t.Fatalf("provider %v missing read_only", entry["name"])
		}
		if risk, ok := entry["risk_level"].(string); !ok || risk == "" {
			t.Fatalf("provider %v missing risk_level", entry["name"])
		}
		if _, ok := entry["approval_required"].(bool); !ok {
			t.Fatalf("provider %v missing approval_required", entry["name"])
		}
	}
	// agents 的取值与 Capability Contract §9 登记一致（low / false）。
	for _, entry := range provs {
		if entry["name"] != AgentsProviderName {
			continue
		}
		if risk, _ := entry["risk_level"].(string); risk != RiskLow {
			t.Fatalf("agents risk_level = %v, want %q（契约 §9）", entry["risk_level"], RiskLow)
		}
		if approval, _ := entry["approval_required"].(bool); approval {
			t.Fatalf("agents approval_required = %v, want false（契约 §9）",
				entry["approval_required"])
		}
	}
}
