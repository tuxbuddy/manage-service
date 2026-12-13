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
	} {
		if !names[want] {
			t.Fatalf("tool %s not registered", want)
		}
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
	found := false
	for _, p := range tool.Params {
		if p.Name == "approved" && p.Required {
			found = true
		}
	}
	if !found {
		t.Fatal("approved param must be declared required")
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
