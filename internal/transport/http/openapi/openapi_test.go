package openapi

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

// update 重新生成入库契约（CI 不带此参数 = 比对模式，漂移即红）：
//
//	go test ./internal/transport/http/openapi -run TestOpenAPISpec -update
var update = flag.Bool("update", false, "重新生成 "+SpecFile)

// repoRoot 由本文件位置推到仓库根（internal/transport/http/openapi → 上 4 层）。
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

// TestOpenAPISpec 契约漂移检测（issue #16 判据 2）：从真实路由树重新生成
// OpenAPI 契约，与入库的 docs/openapi.json 逐字节比对；路由或请求/响应
// 结构变更而契约未重新生成 ⇒ CI 判红。
func TestOpenAPISpec(t *testing.T) {
	payload, err := Generate()
	if err != nil {
		t.Fatalf("生成契约失败: %v", err)
	}
	root := repoRoot(t)
	specPath := filepath.Join(root, filepath.FromSlash(SpecFile))

	if *update {
		if err := os.MkdirAll(filepath.Dir(specPath), 0o755); err != nil {
			t.Fatalf("创建目录失败: %v", err)
		}
		if err := os.WriteFile(specPath, payload, 0o644); err != nil {
			t.Fatalf("写入 %s 失败: %v", SpecFile, err)
		}
		t.Logf("已重新生成 %s（%d 字节）", SpecFile, len(payload))
		return
	}

	want, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("读取 %s 失败（首次生成请运行 -update）: %v", SpecFile, err)
	}
	if !bytes.Equal(payload, want) {
		t.Fatalf("%s 与实际路由/类型结构漂移。\n"+
			"修复：go test ./internal/transport/http/openapi -run TestOpenAPISpec -update\n"+
			"--- diff (want=入库契约, got=实际生成) ---\n%s",
			SpecFile, diffSummary(want, payload))
	}
}

// TestSpecStructure 契约结构自检（issue #16 判据 1/3）：
// 全量路由都进 paths、鉴权映射正确、覆盖率统计如实（数字与 paths 对得上）、
// info 带版本。即便有人手改了入库文件，这里也会拦住结构性破坏。
func TestSpecStructure(t *testing.T) {
	payload, err := Generate()
	if err != nil {
		t.Fatalf("生成契约失败: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(payload, &doc); err != nil {
		t.Fatalf("契约不是合法 JSON: %v", err)
	}
	if doc["openapi"] != "3.0.3" {
		t.Errorf("openapi 版本 = %v, want 3.0.3", doc["openapi"])
	}
	info, _ := doc["info"].(map[string]any)
	if info == nil {
		t.Fatal("缺少 info")
	}
	if info["version"] != SpecVersion {
		t.Errorf("info.version = %v, want %s", info["version"], SpecVersion)
	}
	if info["title"] == "" {
		t.Error("info.title 为空")
	}
	paths, _ := doc["paths"].(map[string]any)
	if len(paths) == 0 {
		t.Fatal("paths 为空")
	}

	// 与 routeinv 清单对账：每个 (method, path) 都有对应操作。
	invPath := filepath.Join(repoRoot(t), "docs", "routes.json")
	raw, err := os.ReadFile(invPath)
	if err != nil {
		t.Fatalf("读取 docs/routes.json 失败: %v", err)
	}
	var inv struct {
		Summary struct {
			Total int `json:"total"`
		} `json:"summary"`
		Routes []struct {
			Method string `json:"method"`
			Path   string `json:"path"`
			Auth   string `json:"auth"`
		} `json:"routes"`
	}
	if err := json.Unmarshal(raw, &inv); err != nil {
		t.Fatalf("解析 docs/routes.json 失败: %v", err)
	}
	checked := 0
	for _, r := range inv.Routes {
		tpl := pathTemplate(r.Path)
		item, ok := paths[tpl].(map[string]any)
		if !ok {
			t.Errorf("路由 %s %s 不在契约 paths 中", r.Method, r.Path)
			continue
		}
		field := strings.ToLower(r.Method)
		if r.Method == "CONNECT" {
			field = "x-connect"
		}
		op, ok := item[field].(map[string]any)
		if !ok {
			t.Errorf("契约缺少操作 %s %s", r.Method, r.Path)
			continue
		}
		checked++
		params, _ := op["parameters"].([]any)
		for _, raw := range params {
			p, _ := raw.(map[string]any)
			name, _ := p["name"].(string)
			if p["in"] == "query" && strings.Contains(tpl, "{"+name+"}") {
				t.Errorf("%s %s: 路径参数 %s 重复出现在 query", r.Method, r.Path, name)
			}
		}
		// 鉴权映射：public 必须显式空 security；其余必须声明对应 scheme。
		sec, _ := op["security"].([]any)
		switch r.Auth {
		case "public":
			if len(sec) != 0 {
				t.Errorf("%s %s: public 路由 security 应为空，实际 %v", r.Method, r.Path, sec)
			}
		default:
			if len(sec) == 0 {
				t.Errorf("%s %s: auth=%s 的路由必须声明 security", r.Method, r.Path, r.Auth)
			}
		}
		if op["operationId"] == "" || op["x-handler"] == "" {
			t.Errorf("%s %s: 缺少 operationId/x-handler", r.Method, r.Path)
		}
	}
	if checked != inv.Summary.Total {
		t.Errorf("契约覆盖操作数 = %d, 清单 total = %d", checked, inv.Summary.Total)
	}
	if checked < 300 {
		t.Errorf("契约操作数 %d 明显偏低（预期 ≥300），paths 解析可能出错", checked)
	}

	// 覆盖率统计自洽：x-coverage.response_data_typed 上限 = 操作总数。
	cov, _ := info["x-coverage"].(map[string]any)
	if cov == nil {
		t.Fatal("info.x-coverage 缺失")
	}
	if rt, ok := cov["routes_total"].(float64); !ok || int(rt) != inv.Summary.Total {
		t.Errorf("x-coverage.routes_total = %v, want %d", cov["routes_total"], inv.Summary.Total)
	}
	if pair, ok := cov["response_data_typed"].([]any); !ok || len(pair) != 2 {
		t.Fatalf("x-coverage.response_data_typed 格式错误: %v", cov["response_data_typed"])
	}
}

// TestSpecDeterministic 同一源码两次生成必须字节一致（否则 -update 会反复
// 产生无意义 diff，CI 门禁失去意义）。
func TestSpecDeterministic(t *testing.T) {
	first, err := Generate()
	if err != nil {
		t.Fatalf("第一次生成失败: %v", err)
	}
	second, err := Generate()
	if err != nil {
		t.Fatalf("第二次生成失败: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("两次生成结果不一致（存在非确定性输出）")
	}
}

// diffSummary 无第三方依赖的行级差异摘要（首处不同 + 计数）。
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
