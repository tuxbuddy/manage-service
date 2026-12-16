package routeinv

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// update 重新生成清单与摘要（CI 不带此参数 = 比对模式，漂移即红）：
//
//	go test ./internal/transport/http/routeinv -run TestRoutesInventory -update
var update = flag.Bool("update", false, "重新生成 docs/routes.json 与 docs/PARITY.md 的清单统计块")

const (
	routesJSONRel = "docs/routes.json"
	parityMDRel   = "docs/PARITY.md"
	blockBegin    = "<!-- route-inventory:begin 以下内容由 go test ./internal/transport/http/routeinv -update 生成，勿手改 -->"
	blockEnd      = "<!-- route-inventory:end -->"
)

// repoRoot 由本文件位置推到仓库根（internal/transport/http/routeinv → 上 4 层）。
func repoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller 失败")
	}
	root, err := filepath.Abs(filepath.Join(filepath.Dir(thisFile), "..", "..", "..", ".."))
	if err != nil {
		t.Fatalf("解析仓库根失败: %v", err)
	}
	return root
}

// TestRoutesInventory 路由清单漂移检测（issue #13 验收 1/2/3）：
// 从真实路由树重新采集清单，与入库的 docs/routes.json 及 docs/PARITY.md
// 统计块逐字节比对；不一致 = 实际注册路由与契约清单脱节 = 判红。
func TestRoutesInventory(t *testing.T) {
	inv, err := Collect()
	if err != nil {
		t.Fatalf("采集路由清单失败: %v", err)
	}
	if inv.Summary.Total == 0 {
		t.Fatal("清单为空：注册流程未执行")
	}

	// 验收 4：ai / ops / metric 三个域必须在清单中且为 manual 契约（缺口可见）。
	for _, domain := range []string{"ai", "ops", "metric"} {
		if inv.Summary.ByDomain[domain] == 0 {
			t.Errorf("域 %q 不在清单中（domainRules/AST 映射缺失）", domain)
		}
	}
	// 契约状态只允许登记过的取值，且 parity 源必须是 manual 缺口标注。
	for _, r := range inv.Routes {
		switch r.Contract {
		case ContractIDL, ContractManual, ContractLegacyMirror, ContractInfra:
		default:
			t.Errorf("route %s %s: 非法契约状态 %q", r.Method, r.Path, r.Contract)
		}
		if r.Source == SourceParity && r.Contract != ContractManual {
			t.Errorf("route %s %s: parity 源必须标注 manual，实际 %q",
				r.Method, r.Path, r.Contract)
		}
		if r.Domain == "" || r.Auth == "" || r.Risk == "" {
			t.Errorf("route %s %s: 缺少 domain/auth/risk 标注: %+v", r.Method, r.Path, r)
		}
	}

	payload, err := json.MarshalIndent(inv, "", "  ")
	if err != nil {
		t.Fatalf("序列化清单失败: %v", err)
	}
	payload = append(payload, '\n')
	root := repoRoot(t)

	if *update {
		writeOrFatal(t, filepath.Join(root, routesJSONRel), payload)
		updateParityBlock(t, filepath.Join(root, parityMDRel))
		t.Logf("已重新生成 %s 与 %s 统计块（共 %d 条路由）",
			routesJSONRel, parityMDRel, inv.Summary.Total)
		return
	}

	routesPath := filepath.Join(root, routesJSONRel)
	want, err := os.ReadFile(routesPath)
	if err != nil {
		t.Fatalf("读取 %s 失败（首次生成请运行 -update）: %v", routesJSONRel, err)
	}
	if !bytes.Equal(payload, want) {
		t.Fatalf("%s 与实际注册路由漂移（新增/删除/属性变更未重新生成）。\n"+
			"修复：go test ./internal/transport/http/routeinv -run TestRoutesInventory -update\n"+
			"--- diff (want=入库清单, got=实际注册) ---\n%s",
			routesJSONRel, diffSummary(want, payload))
	}

	mdPath := filepath.Join(root, parityMDRel)
	md, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", parityMDRel, err)
	}
	gotBlock, err := extractBlock(string(md))
	if err != nil {
		t.Fatalf("%s 缺少清单统计块（请运行 -update 生成）: %v", parityMDRel, err)
	}
	wantBlock := strings.TrimSpace(paritySummaryBlock(inv))
	if gotBlock != wantBlock {
		t.Fatalf("%s 的路由统计块与实际清单不一致。\n"+
			"修复：go test ./internal/transport/http/routeinv -run TestRoutesInventory -update\n"+
			"--- want ---\n%s\n--- got ---\n%s", parityMDRel, wantBlock, gotBlock)
	}
}

func writeOrFatal(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("写入 %s 失败: %v", path, err)
	}
}

// extractBlock 取 markers 之间的内容（不含 markers 本身）。
func extractBlock(md string) (string, error) {
	i := strings.Index(md, blockBegin)
	if i < 0 {
		return "", fmt.Errorf("未找到起始标记 %q", blockBegin)
	}
	rest := md[i+len(blockBegin):]
	j := strings.Index(rest, blockEnd)
	if j < 0 {
		return "", fmt.Errorf("未找到结束标记 %q", blockEnd)
	}
	return strings.TrimSpace(rest[:j]), nil
}

// updateParityBlock 用最新统计块替换 markers 之间内容；无标记则在文件末尾追加整节。
func updateParityBlock(t *testing.T, mdPath string) {
	t.Helper()
	md, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", mdPath, err)
	}
	inv, err := Collect()
	if err != nil {
		t.Fatalf("重新采集清单失败: %v", err)
	}
	block := paritySummaryBlock(inv)
	content := string(md)
	i := strings.Index(content, blockBegin)
	j := strings.Index(content, blockEnd)
	var next string
	switch {
	case i >= 0 && j > i:
		next = content[:i+len(blockBegin)] + "\n" + block + "\n" + content[j:]
	case i < 0 && j < 0:
		next = strings.TrimRight(content, "\n") + "\n\n## 全量路由清单统计（issue #13）\n\n" +
			blockBegin + "\n" + block + "\n" + blockEnd + "\n"
	default:
		t.Fatalf("%s 的清单统计块标记不配对（begin=%d end=%d）", mdPath, i, j)
	}
	writeOrFatal(t, mdPath, []byte(next))
}

// paritySummaryBlock 生成统计块正文（markers 之间内容）。
func paritySummaryBlock(inv *Inventory) string {
	s := inv.Summary
	var b strings.Builder
	fmt.Fprintf(&b, "清单文件：[`routes.json`](routes.json)（机器可读，共 %d 条；每条含 method/path/domain/source/contract/auth/risk/listeners/handler）。\n",
		s.Total)
	b.WriteString("采集方式：构造不监听端口的 Hertz 实例，调用与生产相同的 `cmd/server/bootstrap.RegisterMainRoutes/RegisterAgentRoutes` 遍历路由树；\n")
	b.WriteString("校验：`go test ./internal/transport/http/routeinv -run TestRoutesInventory`（CI 全量 `go test ./...` 覆盖），清单与实际注册不一致即判红；重新生成加 `-update`。\n\n")

	b.WriteString("| 来源 source | 路由数 | 契约 contract | 说明 |\n|---|---:|---|---|\n")
	rows := []struct{ source, contract, note string }{
		{SourceIDL, ContractIDL, "`idl/*.proto` 定义 + hz 生成（gen/http）"},
		{SourceParity, ContractManual, "parity 层手写，契约只在代码里——IDL 迁移缺口"},
		{SourceLegacyMirror, ContractLegacyMirror, "`/repo/*` 仓库文件镜像（mirror 包）"},
		{SourceLegacyTRPC, ContractLegacyMirror, "`/trpc.*` 旧契约兼容入口（legacytrpc 包）"},
		{SourceInfra, ContractInfra, "探活 / 构建版本 / Prometheus 指标"},
	}
	for _, r := range rows {
		fmt.Fprintf(&b, "| %s | %d | %s | %s |\n", r.source, s.BySource[r.source],
			r.contract, r.note)
	}
	fmt.Fprintf(&b, "| **合计** | **%d** | | |\n\n", s.Total)

	b.WriteString("按域（domain = handler 所在源文件/包，未命中规则即判红）：\n\n")
	b.WriteString("| 域 domain | 路由数 | 契约分布 |\n|---|---:|---|\n")
	contractByDomain := map[string]map[string]int{}
	for _, r := range inv.Routes {
		if contractByDomain[r.Domain] == nil {
			contractByDomain[r.Domain] = map[string]int{}
		}
		contractByDomain[r.Domain][r.Contract]++
	}
	for _, domain := range sortedKeys(s.ByDomain) {
		parts := []string{}
		for _, c := range sortedKeys(contractByDomain[domain]) {
			parts = append(parts, fmt.Sprintf("%s=%d", c, contractByDomain[domain][c]))
		}
		fmt.Fprintf(&b, "| %s | %d | %s |\n", domain, s.ByDomain[domain],
			strings.Join(parts, " "))
	}
	authParts := make([]string, 0, len(s.ByAuth))
	for _, a := range sortedKeys(s.ByAuth) {
		authParts = append(authParts, fmt.Sprintf("%s=%d", a, s.ByAuth[a]))
	}
	fmt.Fprintf(&b, "\n鉴权分布：%s\n", strings.Join(authParts, " "))
	riskParts := make([]string, 0, len(s.ByRisk))
	for _, risk := range sortedKeys(s.ByRisk) {
		riskParts = append(riskParts, fmt.Sprintf("%s=%d", risk, s.ByRisk[risk]))
	}
	fmt.Fprintf(&b, "\n风险分布：%s\n", strings.Join(riskParts, " "))
	return b.String()
}

// diffSummary 在无第三方依赖下给出可读的行级差异摘要（首处不同 + 计数）。
func diffSummary(want, got []byte) string {
	wl := strings.Split(string(want), "\n")
	gl := strings.Split(string(got), "\n")
	max := len(wl)
	if len(gl) > max {
		max = len(gl)
	}
	shown := 0
	var b strings.Builder
	for i := 0; i < max && shown < 20; i++ {
		var w, g string
		if i < len(wl) {
			w = wl[i]
		}
		if i < len(gl) {
			g = gl[i]
		}
		if w != g {
			fmt.Fprintf(&b, "行 %d:\n  入库: %s\n  实际: %s\n", i+1, w, g)
			shown++
		}
	}
	if shown == 0 {
		b.WriteString("（内容长度不同但前 20 行一致，可能存在尾部差异）\n")
	}
	return b.String()
}

// TestAgentDiagnosisRoutesDualListener（manage-service#74 回归）：agent 面诊断
// 拉取/回报必须在主监听器与 agent 专用监听器同时注册。agent 可能只连主监听器
// （控制台 + agent 接入共用，43 环境即此形态），只挂 agent 监听器时诊断拉取
// 恒 404，任务永远 pending 且每轮询周期刷 404 日志。
func TestAgentDiagnosisRoutesDualListener(t *testing.T) {
	inv, err := Collect()
	if err != nil {
		t.Fatalf("采集路由清单失败: %v", err)
	}
	// (method, path) → 是否已在主监听器注册。
	want := map[string]bool{
		"GET:/api/v1/agents/:agent_id/diagnosis-tasks":                  false,
		"POST:/api/v1/agents/:agent_id/diagnosis-tasks/:task_id/result": false,
	}
	for _, r := range inv.Routes {
		key := r.Method + ":" + r.Path
		if _, ok := want[key]; !ok {
			continue
		}
		hasMain := false
		for _, l := range r.Listeners {
			if l == "main" {
				hasMain = true
				break
			}
		}
		if hasMain {
			want[key] = true
		} else {
			t.Errorf("route %s 未在主监听器注册（listeners=%v），仅连主监听器的 agent 拉取恒 404",
				key, r.Listeners)
		}
	}
	for key, ok := range want {
		if !ok {
			t.Errorf("route %s 不在路由清单中（注册被删或清单漂移）", key)
		}
	}
}

// TestAgentK8sResourcesDualListener（manage-service#40/#74 同类回归）：agent 面
// K8s 元数据上报必须在主监听器与 agent 专用监听器同时注册。只挂 agent 监听器
// 时，仅连主监听器的 agent 上报 k8s-resources 恒 404，节点侧
// container.instance / k8s.node 快照永远进不了控制面（TuxBuddy#9 身份链断点）。
func TestAgentK8sResourcesDualListener(t *testing.T) {
	inv, err := Collect()
	if err != nil {
		t.Fatalf("采集路由清单失败: %v", err)
	}
	const key = "POST:/api/v1/agents/:agent_id/k8s-resources"
	found := false
	for _, r := range inv.Routes {
		if r.Method+":"+r.Path != key {
			continue
		}
		found = true
		hasMain := false
		for _, l := range r.Listeners {
			if l == "main" {
				hasMain = true
				break
			}
		}
		if !hasMain {
			t.Errorf("route %s 未在主监听器注册（listeners=%v），仅连主监听器的 agent 上报恒 404",
				key, r.Listeners)
		}
	}
	if !found {
		t.Errorf("route %s 不在路由清单中（注册被删或清单漂移）", key)
	}
}
