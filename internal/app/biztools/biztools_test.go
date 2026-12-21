package biztools

import (
	"encoding/json"
	"testing"
)

func TestRegistryBuiltinTools(t *testing.T) {
	list := List()
	if len(list) < 5 {
		t.Fatalf("builtin tools = %d, want >= 5", len(list))
	}
	names := map[string]bool{}
	for _, tool := range list {
		names[tool.Name] = true
		if tool.Method == "" || tool.Path == "" {
			t.Fatalf("tool %s missing method/path", tool.Name)
		}
	}
	for _, want := range []string{
		"manage_list_diagnosis_templates", "manage_create_diagnosis_task",
		"manage_get_diagnosis_task", "manage_cancel_diagnosis_task", "manage_list_tasks",
		"manage_get_instance_asset_context",
	} {
		if !names[want] {
			t.Fatalf("tool %s not registered", want)
		}
	}
	asset, ok := Get("manage_get_instance_asset_context")
	if !ok || asset.Method != "GET" || asset.Risk != "low" ||
		asset.Path != "/api/v1/projects/{project_id}/instances/{agent_id}/asset-context" {
		t.Fatalf("asset context tool = %+v", asset)
	}
}

func TestCreateDiagnosisTaskToolShape(t *testing.T) {
	tool, ok := Get("manage_create_diagnosis_task")
	if !ok {
		t.Fatal("create tool missing")
	}
	if tool.Risk != "high" || tool.Permission == "" {
		t.Fatalf("risk/permission = %q/%q", tool.Risk, tool.Permission)
	}
	// 入参描述必须可序列化（ai-service 工具目录直接消费）。
	raw, err := json.Marshal(tool)
	if err != nil || len(raw) == 0 {
		t.Fatalf("marshal: %v", err)
	}
	// 审批载体双入参（manage-service#48）：approved（medium/low 布尔位）与
	// approval_token（高危一次性凭证）都必须在目录中可发现——required 由
	// 描述约束（二选一，高危必凭证），静态目录不互斥标记。
	names := map[string]bool{}
	for _, p := range tool.Params {
		names[p.Name] = true
	}
	for _, want := range []string{"approved", "approval_token"} {
		if !names[want] {
			t.Fatalf("param %q must be declared", want)
		}
	}
	grant, ok := Get("manage_grant_diagnosis_approval")
	if !ok {
		t.Fatal("grant approval tool missing")
	}
	if grant.Risk != "high" || grant.Path == "" {
		t.Fatalf("grant tool = %+v", grant)
	}
}

func TestRegisterAndReset(t *testing.T) {
	defer Reset()
	Register(Tool{Name: "tool_x", Method: "GET", Path: "/x"})
	if _, ok := Get("tool_x"); !ok {
		t.Fatal("register failed")
	}
	Reset()
	if _, ok := Get("tool_x"); ok {
		t.Fatal("reset failed")
	}
}
