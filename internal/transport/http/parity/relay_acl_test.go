package parity

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func aclJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

func TestRelayACLCRUDManifestAndAudit(t *testing.T) {
	env := newRelayEnvWithConfig(t, func(cfg *conf.Config) {
		cfg.Relay.ACLEnabled = true
		cfg.Relay.AuditEnabled = true
	})
	base := "/api/v1/projects/" + itoa(env.project.ID) + "/relay/acl"

	// 非法前缀/服务名/动作被拒。
	badBodies := []map[string]any{
		{"source_prefix": "bad", "target_prefix": "/a/b", "action": "allow"},
		{"source_prefix": "/a", "target_prefix": "/a/b", "action": "maybe"},
		{"source_prefix": "/a", "target_prefix": "/a/b", "services": []string{"bad name"}, "action": "allow"},
	}
	for _, b := range badBodies {
		_, code, _, _ := relayPerform(t, env.h, http.MethodPost, base, aclJSON(t, b))
		if code == 0 {
			t.Fatalf("invalid ACL accepted: %+v", b)
		}
	}

	create := map[string]any{
		"source_prefix": "/dc1", "target_prefix": "/dc1/a", "services": []string{"http"}, "action": "allow",
	}
	status, code, msg, data := relayPerform(t, env.h, http.MethodPost, base, aclJSON(t, create))
	if status != 200 || code != 0 {
		t.Fatalf("create ACL status=%d code=%d msg=%s", status, code, msg)
	}
	rule, _ := data["rule"].(map[string]any)
	ruleID := uint64(rule["id"].(float64))
	if rule["enabled"] != true || rule["action"] != "allow" {
		t.Fatalf("created rule = %+v", rule)
	}

	update := map[string]any{
		"source_prefix": "/dc1", "target_prefix": "/dc1/a", "services": []string{"http"}, "action": "allow", "enabled": false,
	}
	_, code, msg, data = relayPerform(t, env.h, http.MethodPut, "/api/v1/relay/acl/"+itoa(ruleID), aclJSON(t, update))
	if code != 0 {
		t.Fatalf("update ACL code=%d msg=%s", code, msg)
	}
	if updated := data["rule"].(map[string]any); updated["enabled"] != false {
		t.Fatalf("updated rule = %+v", updated)
	}

	// 节点清单渲染包含 acl/audit 段与规则（仅启用规则，当前被禁用则 rules 为空）。
	nodeBody := map[string]any{"agent_id": env.agent.ID, "name": "acl-node", "node_id": "/acltest/a"}
	_, code, msg, nodeData := relayPerform(t, env.h, http.MethodPost, "/api/v1/projects/"+itoa(env.project.ID)+"/relay/nodes", aclJSON(t, nodeBody))
	if code != 0 {
		t.Fatalf("create node code=%d msg=%s", code, msg)
	}
	nodeID := uint64(nodeData["node"].(map[string]any)["id"].(float64))
	_, code, msg, yamlData := relayPerform(t, env.h, http.MethodGet, "/api/v1/relay/nodes/"+itoa(nodeID)+"/yaml", "")
	if code != 0 {
		t.Fatalf("yaml code=%d msg=%s", code, msg)
	}
	yamlText, _ := yamlData["yaml"].(string)
	if !strings.Contains(yamlText, "acl:") || !strings.Contains(yamlText, "audit:") || !strings.Contains(yamlText, "enabled: true") {
		t.Fatalf("manifest missing acl/audit sections: %s", yamlText)
	}
	// 重新启用规则后清单应包含规则字段。
	update["enabled"] = true
	_, code, msg, _ = relayPerform(t, env.h, http.MethodPut, "/api/v1/relay/acl/"+itoa(ruleID), aclJSON(t, update))
	if code != 0 {
		t.Fatalf("re-enable ACL code=%d msg=%s", code, msg)
	}
	_, _, _, yamlData = relayPerform(t, env.h, http.MethodGet, "/api/v1/relay/nodes/"+itoa(nodeID)+"/yaml", "")
	yamlText, _ = yamlData["yaml"].(string)
	if !strings.Contains(yamlText, "source_prefix: /dc1") || !strings.Contains(yamlText, "target_prefix: /dc1/a") {
		t.Fatalf("manifest missing ACL rule: %s", yamlText)
	}

	// 删除规则。
	_, code, msg, _ = relayPerform(t, env.h, http.MethodDelete, "/api/v1/relay/acl/"+itoa(ruleID), "")
	if code != 0 {
		t.Fatalf("delete ACL code=%d msg=%s", code, msg)
	}

	// ACL 变更业务审计。
	logs, total, err := S().Audit.List(context.Background(), env.admin, auditsvc.Filter{
		Path: "/api/v1/relay/acl/", Page: 1, PageSize: 20,
	})
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	if total < 3 {
		t.Fatalf("ACL audit total = %d, want >= 3", total)
	}
	seen := map[string]bool{}
	for _, row := range logs {
		seen[row.SemanticAction] = true
	}
	for _, want := range []string{model.SemanticRelayACLCreate, model.SemanticRelayACLUpdate, model.SemanticRelayACLDelete} {
		if !seen[want] {
			t.Fatalf("missing ACL audit semantic %s (seen=%v)", want, seen)
		}
	}

	// OPEN 审计查询：按项目/节点/结果过滤。
	repo := dao.NewRelayOpenEventRepository()
	rows := []*model.RelayOpenEvent{
		{ProjectID: env.project.ID, AgentID: env.agent.ID, NodeID: "/acltest/a", TraceID: "t-ok", Origin: "/acltest/a", Target: "/acltest/a/b", Service: "http", Result: "ok", DurationMs: 5, Bytes: 32, ObservedAt: time.Now().UTC()},
		{ProjectID: env.project.ID, AgentID: env.agent.ID, NodeID: "/acltest/a", TraceID: "t-deny", Origin: "/acltest/a", Target: "/acltest/a/b", Service: "http", Result: "denied", DurationMs: 0, Bytes: 0, ObservedAt: time.Now().UTC()},
	}
	if err := repo.Insert(context.Background(), rows); err != nil {
		t.Fatalf("insert open audit: %v", err)
	}
	auditPath := "/api/v1/projects/" + itoa(env.project.ID) + "/relay/audit?result=denied&node_id=/acltest/a&page=1&page_size=10"
	_, code, msg, data = relayPerform(t, env.h, http.MethodGet, auditPath, "")
	if code != 0 {
		t.Fatalf("audit query code=%d msg=%s", code, msg)
	}
	if data["total"].(float64) != 1 {
		t.Fatalf("audit filtered total = %v", data["total"])
	}
	list, _ := data["list"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["trace_id"] != "t-deny" {
		t.Fatalf("audit filtered list = %+v", list)
	}
	_, code, msg, data = relayPerform(t, env.h, http.MethodGet, "/api/v1/projects/"+itoa(env.project.ID)+"/relay/audit", "")
	if code != 0 || data["total"].(float64) != 2 {
		t.Fatalf("audit all code=%d total=%v msg=%s", code, data["total"], msg)
	}
	_, code, _, _ = relayPerform(t, env.h, http.MethodGet, "/api/v1/projects/"+itoa(env.project.ID)+"/relay/audit?from=garbage", "")
	if code == 0 {
		t.Fatal("invalid from accepted")
	}
}

func TestRelayACLAuditSwitchesOffKeepManifestUnchanged(t *testing.T) {
	env := newRelayEnv(t)
	nodeBody := map[string]any{"agent_id": env.agent.ID, "name": "plain-node", "node_id": "/plain/a"}
	_, code, msg, nodeData := relayPerform(t, env.h, http.MethodPost, "/api/v1/projects/"+itoa(env.project.ID)+"/relay/nodes", aclJSON(t, nodeBody))
	if code != 0 {
		t.Fatalf("create node code=%d msg=%s", code, msg)
	}
	nodeID := uint64(nodeData["node"].(map[string]any)["id"].(float64))
	_, _, _, yamlData := relayPerform(t, env.h, http.MethodGet, "/api/v1/relay/nodes/"+itoa(nodeID)+"/yaml", "")
	yamlText, _ := yamlData["yaml"].(string)
	if strings.Contains(yamlText, "acl:") || strings.Contains(yamlText, "audit:") {
		t.Fatalf("disabled switch rendered acl/audit in manifest: %s", yamlText)
	}
	_, _, _, listData := relayPerform(t, env.h, http.MethodGet, "/api/v1/projects/"+itoa(env.project.ID)+"/relay/nodes", "")
	if listData["acl_enabled"] != false || listData["audit_enabled"] != false {
		t.Fatalf("list switches = acl:%v audit:%v", listData["acl_enabled"], listData["audit_enabled"])
	}
}
