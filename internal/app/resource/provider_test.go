// provider_test.go Provider 扩展机制测试（issue #7）：注册表契约、agents
// Provider 的归一化映射、跨 Provider 列表的项目可见性。
package resource

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// fakeProvider 遵循 Provider 契约的最小实现（注册表测试 + 归并行为验证）。
type fakeProvider struct {
	name   string
	source string
	kinds  []string
	rows   []*Resource
	err    error
	// capability 覆盖能力声明：nil = 用默认有效声明；置为不完整/非法声明
	// 用于验证注册期拒绝（manage-service#59 判据 3）。
	capability *Capability
}

// Capability 默认给一份完整合法声明（nil 覆盖时），显式覆盖时原样返回——
// 含零值 Capability，用于验证「缺字段即拒绝注册」。
func (f *fakeProvider) Capability() Capability {
	if f.capability != nil {
		return *f.capability
	}
	return Capability{ReadOnly: true, RiskLevel: RiskLow, ApprovalRequired: BoolPtr(false)}
}

func (f *fakeProvider) Name() string   { return f.name }
func (f *fakeProvider) Source() string { return f.source }
func (f *fakeProvider) Kinds() []string {
	return f.kinds
}
func (f *fakeProvider) List(_ context.Context, scope Scope) ([]*Resource, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := []*Resource{}
	for _, row := range f.rows {
		if scope.Kind != "" && scope.Kind != row.Kind {
			continue
		}
		if len(scope.ProjectIDs) > 0 && !scopeContains(scope.ProjectIDs, row.ProjectID) {
			continue
		}
		out = append(out, row)
	}
	return out, nil
}
func (f *fakeProvider) Get(_ context.Context, scope Scope, id string) (*Resource, error) {
	for _, row := range f.rows {
		if row.ID == id && (scope.Kind == "" || scope.Kind == row.Kind) {
			return row, nil
		}
	}
	return nil, nil
}

func scopeContains(ids []uint64, id uint64) bool {
	for _, one := range ids {
		if one == id {
			return true
		}
	}
	return false
}

// TestRegistryContract 注册表契约：注册 / 冲突拒绝 / 查找 / 确定性遍历 /
// 新 Provider 不改主链路（仅经注册钩子接入）。
func TestRegistryContract(t *testing.T) {
	reg := NewRegistry()
	first := &fakeProvider{name: "agents", source: "inventory", kinds: []string{KindLinuxHost}}
	if err := reg.Register(first); err != nil {
		t.Fatalf("register: %v", err)
	}
	// 名字冲突显式拒绝（不允许静默覆盖）。
	if err := reg.Register(&fakeProvider{name: "agents"}); err == nil {
		t.Fatal("duplicate registration accepted")
	}
	// nil / 空名拒绝。
	if err := reg.Register(nil); err == nil {
		t.Fatal("nil provider accepted")
	}
	if err := reg.Register(&fakeProvider{name: ""}); err == nil {
		t.Fatal("empty name accepted")
	}
	second := &fakeProvider{name: "k8s", source: "cluster", kinds: []string{KindK8sNode}}
	if err := reg.Register(second); err != nil {
		t.Fatalf("register second: %v", err)
	}
	if got := reg.Names(); len(got) != 2 || got[0] != "agents" || got[1] != "k8s" {
		t.Fatalf("names = %v, want deterministic registration order", got)
	}
	if p, ok := reg.Lookup("k8s"); !ok || p.Source() != "cluster" {
		t.Fatalf("lookup k8s = %+v ok=%v", p, ok)
	}
	if _, ok := reg.Lookup("cloud"); ok {
		t.Fatal("unknown provider found")
	}
	if len(reg.All()) != 2 {
		t.Fatalf("all = %d", len(reg.All()))
	}
	// 包级钩子注册到默认注册表（幂等装配不重复注册）。
	if err := RegisterProvider(&fakeProvider{name: "hook"}); err != nil {
		t.Fatalf("hook register: %v", err)
	}
	if err := RegisterProvider(&fakeProvider{name: "hook"}); err == nil {
		t.Fatal("hook duplicate accepted")
	}
	RegisterBuiltinProviders()
	RegisterBuiltinProviders() // 幂等
	if _, ok := defaultRegistry.Lookup(AgentsProviderName); !ok {
		t.Fatal("builtin agents provider missing after idempotent assembly")
	}
}

// TestCapabilityDeclarationRejected manage-service#59 判据 3：能力声明不完整
// 或非法一律拒绝注册——缺字段即拒绝，控制面绝不猜默认值（与「不伪造能力」
// 不变量同源）。
func TestCapabilityDeclarationRejected(t *testing.T) {
	cases := []struct {
		name string
		cap  Capability
		want string // 期望错误片段
	}{
		{"零值_三项全未声明", Capability{}, "read_only"},
		{"read_only未声明_false", Capability{RiskLevel: RiskLow, ApprovalRequired: BoolPtr(false)}, "read_only"},
		{"risk_level未声明_空串", Capability{ReadOnly: true, ApprovalRequired: BoolPtr(false)}, "risk_level"},
		{"risk_level非法值", Capability{ReadOnly: true, RiskLevel: "critical", ApprovalRequired: BoolPtr(false)}, "risk_level"},
		{"approval_required未声明_nil", Capability{ReadOnly: true, RiskLevel: RiskLow}, "approval_required"},
		{"高危但未要求审批", Capability{ReadOnly: true, RiskLevel: RiskHigh, ApprovalRequired: BoolPtr(false)}, "approval_required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := NewRegistry()
			decl := tc.cap
			err := reg.Register(&fakeProvider{name: "probe", capability: &decl})
			if err == nil {
				t.Fatalf("registration accepted for incomplete declaration: %+v", tc.cap)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want fragment %q", err, tc.want)
			}
		})
	}
}

// TestBuiltinProviderCapabilityContractValues manage-service#59 判据 2：内置
// Provider 的能力声明须与 Capability Contract §9 登记表一致——agents 与 k8s
// 均为 read_only=true / risk_level=low / approval_required=false
// （TuxBuddy/docs/specs/capability-contract.md §9.1）。
func TestBuiltinProviderCapabilityContractValues(t *testing.T) {
	for _, p := range []Provider{NewAgentsProvider(), NewK8sProvider()} {
		decl := p.Capability()
		if err := decl.validate(); err != nil {
			t.Fatalf("%s declaration invalid: %v", p.Name(), err)
		}
		if !decl.ReadOnly {
			t.Errorf("%s read_only = false, want true", p.Name())
		}
		if decl.RiskLevel != RiskLow {
			t.Errorf("%s risk_level = %q, want %q（契约 §9）", p.Name(), decl.RiskLevel, RiskLow)
		}
		if decl.ApprovalRequired == nil || *decl.ApprovalRequired {
			t.Errorf("%s approval_required = %v, want false（契约 §9）",
				p.Name(), decl.ApprovalRequired)
		}
	}
}

// TestAgentsProviderMapping agents Provider：agent 资产清单 → linux.host
// 统一资源（uuid 稳定 id + inventory 来源 + 桥接 id 兜底 + kind 过滤）。
func TestAgentsProviderMapping(t *testing.T) {
	_, _, project, agent := setup(t)
	ctx := context.Background()
	// 直接构造被测 Provider（注册表单例跨测试缓存 dao 句柄会引用旧库；
	// 生产装配由 services.Init 完成，注册契约在 TestRegistryContract 覆盖）。
	provider := NewAgentsProvider()
	rows, err := provider.List(ctx, Scope{ProjectIDs: []uint64{project.ID}})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	row := rows[0]
	if row.Kind != KindLinuxHost || row.ID != "uuid-res-1" || row.Source != "inventory" {
		t.Fatalf("row = %+v", row)
	}
	if row.AgentID != agent.ID || row.Hostname != "node-1" {
		t.Fatalf("row = %+v", row)
	}
	// kind 过滤：非本 Provider 的 kind 返回空。
	if got, err := provider.List(ctx, Scope{Kind: KindK8sNode,
		ProjectIDs: []uint64{project.ID}}); err != nil || len(got) != 0 {
		t.Fatalf("kind filter = %d err %v", len(got), err)
	}
	// 可见性：scope 外项目不可见（存在性不泄露）。
	if got, _ := provider.List(ctx, Scope{ProjectIDs: []uint64{424242}}); len(got) != 0 {
		t.Fatalf("out-of-scope rows = %d", len(got))
	}
	// 系统侧（空 scope）可见全量。
	if got, err := provider.List(ctx, Scope{}); err != nil || len(got) != 1 {
		t.Fatalf("system side rows = %d err %v", len(got), err)
	}
	// Get：uuid 主形态 + 数字桥接形态（与 Resolve 同口径）+ 不可见返回 nil
	//（不视为错误，存在性不泄露）。
	if got, err := provider.Get(ctx, Scope{ProjectIDs: []uint64{project.ID}},
		"uuid-res-1"); err != nil || got == nil || got.ID != "uuid-res-1" {
		t.Fatalf("get uuid = %+v err %v", got, err)
	}
	if got, err := provider.Get(ctx, Scope{ProjectIDs: []uint64{project.ID}},
		"agent-1"); err != nil || got == nil || got.ID != "uuid-res-1" {
		t.Fatalf("get bridge = %+v err %v", got, err)
	}
	if got, err := provider.Get(ctx, Scope{ProjectIDs: []uint64{project.ID}},
		"uuid-missing"); err != nil || got != nil {
		t.Fatalf("get missing = %+v err %v", got, err)
	}
	// uuid 缺失脏数据：桥接 id 兜底。
	broken := &model.Agent{ID: 77, AgentUUID: "", Hostname: "broken",
		ProjectID: project.ID, Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: time.Now().UTC(), LastSeenAt: time.Now().UTC()}
	if err := dao.NewAgentRepository().Create(ctx, broken); err != nil {
		t.Fatal(err)
	}
	rows, err = provider.List(ctx, Scope{ProjectIDs: []uint64{project.ID}})
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, r := range rows {
		if r.Hostname == "broken" && r.ID == "agent-77" {
			found = true
		}
	}
	if !found {
		t.Fatalf("broken agent not bridged: %+v", rows)
	}
}

// TestListResourcesAcrossProviders 跨 Provider 列表：跨源归并、项目可见性、
// kind/source 过滤、单 Provider 失败不拖垮整表。
func TestListResourcesAcrossProviders(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()
	reg := NewRegistry()
	reg.MustRegister(NewAgentsProvider())
	// 另一 Provider：同项目产出一个 k8s.node 资源 + 一个越权项目资源。
	reg.MustRegister(&fakeProvider{name: "k8s", source: "cluster",
		kinds: []string{KindK8sNode}, rows: []*Resource{
			{Kind: KindK8sNode, ID: "k8s-node-1", ProjectID: project.ID},
			{Kind: KindK8sNode, ID: "k8s-node-secret", ProjectID: 424242},
		}})
	// 故障 Provider：List 报错时被跳过。
	reg.MustRegister(&fakeProvider{name: "broken", source: "x",
		err: errors.New("upstream down")})
	svc.registry = reg

	rows, total, _, _, err := svc.ListResources(ctx, admin, 1, 50, "", "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 2 || len(rows) != 2 {
		t.Fatalf("rows = %d/%d, want 2 (broken provider skipped, out-of-scope hidden)",
			len(rows), total)
	}
	// 归并排序确定：kind 升序 → k8s.node 在前、linux.host 在后。
	if rows[0].Kind != KindK8sNode || rows[0].ID != "k8s-node-1" ||
		rows[1].Kind != KindLinuxHost || rows[1].ID != "uuid-res-1" ||
		rows[1].Source != ProviderSourceInventory {
		t.Fatalf("merge order = %+v / %+v", rows[0], rows[1])
	}
	// kind 过滤。
	rows, total, _, _, err = svc.ListResources(ctx, admin, 1, 50, KindK8sNode, "")
	if err != nil || total != 1 || rows[0].ID != "k8s-node-1" {
		t.Fatalf("kind filter rows = %+v total %d err %v", rows, total, err)
	}
	// source 过滤：Provider 注册键。
	rows, _, _, _, err = svc.ListResources(ctx, admin, 1, 50, "", AgentsProviderName)
	if err != nil || len(rows) != 1 || rows[0].Source != ProviderSourceInventory {
		t.Fatalf("source filter rows = %+v", rows)
	}
	// 未知 source → 404。
	if _, _, _, _, err := svc.ListResources(ctx, admin, 1, 50, "", "cloud"); err == nil {
		t.Fatal("unknown provider accepted")
	}
	// agent 行的 Resolve 视图也带来源标签（#6 与 #7 一致口径）。
	res, err := svc.Resolve(ctx, admin, agent.AgentUUID)
	if err != nil || res.Source != ProviderSourceInventory {
		t.Fatalf("resolve source = %+v err %v", res, err)
	}
}
