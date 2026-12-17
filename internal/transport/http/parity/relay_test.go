// relay_test.go 中继节点配置面（r31）的 handler 层回归：CRUD、校验、
// 插件清单渲染与 apply 下发任务载荷（plugin_action configure）。
package parity

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"gopkg.in/yaml.v3"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/app/services"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type relayEnv struct {
	h       *server.Hertz
	admin   *model.User
	member  *model.User
	project *model.Project
	agent   *model.Agent
	agent2  *model.Agent
}

func newRelayEnv(t *testing.T) *relayEnv {
	t.Helper()
	return newRelayEnvWithConfig(t, nil)
}

// newRelayEnvWithConfig 允许测试在 services.Init 前注入 CA/签发开关等配置。
func newRelayEnvWithConfig(t *testing.T, configure func(*conf.Config)) *relayEnv {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Auth: conf.AuthConfig{JWTSecret: "relay-test", TokenTTLHours: 1, AdminInitialPassword: "relay-pass"},
	}
	if configure != nil {
		configure(conf.GlobalConfig)
	}
	t.Cleanup(func() { conf.GlobalConfig = old })
	authsvc.ResetDefaultForTest()
	t.Cleanup(authsvc.ResetDefaultForTest)

	ctx := context.Background()
	auth := authsvc.NewService()
	if _, err := auth.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	member := &model.User{Username: "member-relay", PasswordHash: "x", Status: 1}
	if err := dao.NewUserRepository().Create(ctx, member); err != nil {
		t.Fatalf("create member: %v", err)
	}
	project := &model.Project{Name: "relay-api", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project, &model.ProjectMember{
		UserID: admin.ID, Role: model.ProjectRoleAdmin,
	}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := dao.NewProjectRepository().AddMember(ctx, &model.ProjectMember{
		ProjectID: project.ID, UserID: member.ID, Role: model.ProjectRoleMember,
	}); err != nil {
		t.Fatalf("add member: %v", err)
	}
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "uuid-relay-1", ProjectID: project.ID, Hostname: "relay-node-1",
		IP: "10.0.0.21", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now}
	agent2 := &model.Agent{AgentUUID: "uuid-relay-2", ProjectID: project.ID, Hostname: "relay-node-2",
		IP: "10.0.0.22", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now}
	repo := dao.NewAgentRepository()
	if err := repo.Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	if err := repo.Create(ctx, agent2); err != nil {
		t.Fatalf("create agent2: %v", err)
	}

	services.Init()

	h := server.New()
	h.Use(func(cctx context.Context, c *app.RequestContext) {
		user := admin
		if string(c.GetHeader("X-Test-As")) == "member" {
			user = member
		}
		c.Next(authsvc.WithUser(cctx, user))
	})
	RegisterRelay(h)
	return &relayEnv{h: h, admin: admin, member: member, project: project, agent: agent, agent2: agent2}
}

func relayPerform(t *testing.T, h *server.Hertz, method, path, body string, headers ...ut.Header) (int, int, string, map[string]any) {
	t.Helper()
	var b *ut.Body
	if body != "" {
		b = &ut.Body{Body: strings.NewReader(body), Len: len(body)}
	}
	hs := append([]ut.Header{{Key: "Content-Type", Value: "application/json"}}, headers...)
	rec := ut.PerformRequest(h.Engine, method, path, b, hs...)
	var envelope struct {
		Code    int            `json:"code"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &envelope)
	if envelope.Data == nil {
		envelope.Data = map[string]any{}
	}
	return rec.Code, envelope.Code, envelope.Message, envelope.Data
}

func TestRelayNodeFlowLimitsAndManifest(t *testing.T) {
	env := newRelayEnv(t)
	base := "/api/v1/projects/" + itoa(env.project.ID) + "/relay/nodes"
	createBody := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"flow-node","node_id":"/flow/a"}`
	status, code, msg, data := relayPerform(t, env.h, http.MethodPost, base, createBody)
	if status != 200 || code != 0 {
		t.Fatalf("create status=%d code=%d msg=%s", status, code, msg)
	}
	node, _ := data["node"].(map[string]any)
	id := uint64(node["id"].(float64))
	limits, _ := node["limits"].(map[string]any)
	if limits == nil || limits["bandwidth_mbps"] != 0.0 || limits["idle_timeout_ms"] != 0.0 {
		t.Fatalf("flow limits defaults = %+v, want 0/0", limits)
	}
	nodePath := "/api/v1/relay/nodes/" + itoa(id)
	status, code, _, data = relayPerform(t, env.h, http.MethodGet, nodePath+"/yaml", "")
	if status != 200 || code != 0 {
		t.Fatalf("yaml status=%d code=%d", status, code)
	}
	plainYAML, _ := data["yaml"].(string)
	if strings.Contains(plainYAML, "bandwidth_mbps") || strings.Contains(plainYAML, "idle_timeout_ms") {
		t.Fatalf("zero flow limits should be omitted from default manifest:\n%s", plainYAML)
	}
	bad := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"flow-node","node_id":"/flow/a","limits":{"bandwidth_mbps":-1}}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPut, nodePath, bad); code == 0 || !strings.Contains(msg, "non-negative") {
		t.Fatalf("negative bandwidth accepted: code=%d msg=%s", code, msg)
	}
	badIdle := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"flow-node","node_id":"/flow/a","limits":{"idle_timeout_ms":-5}}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPut, nodePath, badIdle); code == 0 || !strings.Contains(msg, "non-negative") {
		t.Fatalf("negative idle timeout accepted: code=%d msg=%s", code, msg)
	}
	valid := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"flow-node","node_id":"/flow/a","enabled":true,` +
		`"ingress":[{"listen":"127.0.0.1:18090","target":"/flow/a/b","service":"http"}],` +
		`"limits":{"max_streams":512,"hop_limit":8,"open_timeout_ms":3000,"bandwidth_mbps":2.5,"idle_timeout_ms":1500}}`
	status, code, msg, data = relayPerform(t, env.h, http.MethodPut, nodePath, valid)
	if status != 200 || code != 0 {
		t.Fatalf("update flow limits status=%d code=%d msg=%s", status, code, msg)
	}
	node, _ = data["node"].(map[string]any)
	limits, _ = node["limits"].(map[string]any)
	if limits == nil || limits["bandwidth_mbps"] != 2.5 || limits["idle_timeout_ms"].(float64) != 1500 {
		t.Fatalf("updated flow limits = %+v", limits)
	}
	status, code, _, data = relayPerform(t, env.h, http.MethodGet, nodePath+"/yaml", "")
	if status != 200 || code != 0 {
		t.Fatalf("yaml flow status=%d code=%d", status, code)
	}
	yamlText, _ := data["yaml"].(string)
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(yamlText), &doc); err != nil {
		t.Fatalf("yaml invalid: %v\n%s", err, yamlText)
	}
	relayDoc, _ := doc["relay"].(map[string]any)
	limitsDoc, _ := relayDoc["limits"].(map[string]any)
	if limitsDoc == nil || limitsDoc["bandwidth_mbps"] != 2.5 || limitsDoc["idle_timeout_ms"] != 1500 {
		t.Fatalf("manifest limits = %+v\n%s", limitsDoc, yamlText)
	}
}

func TestRelayNodeHAConfigAndManifest(t *testing.T) {
	env := newRelayEnv(t)
	base := "/api/v1/projects/" + itoa(env.project.ID) + "/relay/nodes"
	createBody := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"ha-node","node_id":"/ha/a/b"}`
	status, code, msg, data := relayPerform(t, env.h, http.MethodPost, base, createBody)
	if status != 200 || code != 0 {
		t.Fatalf("create status=%d code=%d msg=%s", status, code, msg)
	}
	node, _ := data["node"].(map[string]any)
	id := uint64(node["id"].(float64))
	ha, _ := node["ha"].(map[string]any)
	if ha == nil || ha["enabled"] != false || ha["failback"] != false {
		t.Fatalf("ha defaults = %+v, want enabled=false failback=false", ha)
	}
	nodePath := "/api/v1/relay/nodes/" + itoa(id)
	status, code, _, data = relayPerform(t, env.h, http.MethodGet, nodePath+"/yaml", "")
	if status != 200 || code != 0 {
		t.Fatalf("yaml status=%d code=%d", status, code)
	}
	plainYAML, _ := data["yaml"].(string)
	if strings.Contains(plainYAML, "ha:") {
		t.Fatalf("ha disabled manifest should omit ha section:\n%s", plainYAML)
	}

	dupLinks := `"links":[{"peer_id":"/ha/a","addr":"127.0.0.1:1","dial":"self","priority":0},` +
		`{"peer_id":"/ha/a","addr":"127.0.0.1:2","dial":"self","priority":1}]`
	disabledDup := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"ha-node","node_id":"/ha/a/b","enabled":true,` + dupLinks + `}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPut, nodePath, disabledDup); code == 0 || !strings.Contains(msg, "duplicate peer_id") {
		t.Fatalf("duplicate peer without HA accepted: code=%d msg=%s", code, msg)
	}

	samePriority := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"ha-node","node_id":"/ha/a/b","enabled":true,` +
		`"ha":{"enabled":true,"failback":false},"links":[` +
		`{"peer_id":"/ha/a","addr":"127.0.0.1:1","dial":"self","priority":0},` +
		`{"peer_id":"/ha/a","addr":"127.0.0.1:2","dial":"self","priority":0}]}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPut, nodePath, samePriority); code == 0 || !strings.Contains(msg, "same priority") {
		t.Fatalf("same priority duplicate accepted: code=%d msg=%s", code, msg)
	}
	descDup := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"ha-node","node_id":"/ha/a/b","enabled":true,` +
		`"ha":{"enabled":true},"links":[` +
		`{"peer_id":"/ha/a/b/c","addr":"127.0.0.1:1","dial":"self","priority":0},` +
		`{"peer_id":"/ha/a/b/c","addr":"127.0.0.1:2","dial":"self","priority":1}]}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPut, nodePath, descDup); code == 0 || !strings.Contains(msg, "upstream parent") {
		t.Fatalf("descendant duplicate accepted: code=%d msg=%s", code, msg)
	}

	valid := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"ha-node","node_id":"/ha/a/b","enabled":true,` +
		`"ha":{"enabled":true,"failback":true},"links":[` +
		`{"peer_id":"/ha/a","addr":"127.0.0.1:1","dial":"self","priority":0},` +
		`{"peer_id":"/ha/a","addr":"127.0.0.1:2","dial":"self","priority":1}],` +
		`"ingress":[{"listen":"127.0.0.1:18090","target":"/ha/a/b/c","service":"http"}]}`
	status, code, msg, data = relayPerform(t, env.h, http.MethodPut, nodePath, valid)
	if status != 200 || code != 0 {
		t.Fatalf("update HA status=%d code=%d msg=%s", status, code, msg)
	}
	node, _ = data["node"].(map[string]any)
	ha, _ = node["ha"].(map[string]any)
	if ha == nil || ha["enabled"] != true || ha["failback"] != true {
		t.Fatalf("updated ha = %+v", ha)
	}
	links, _ := node["links"].([]any)
	if len(links) != 2 || links[1].(map[string]any)["priority"].(float64) != 1 {
		t.Fatalf("updated links = %+v", node["links"])
	}
	status, code, _, data = relayPerform(t, env.h, http.MethodGet, nodePath+"/yaml", "")
	if status != 200 || code != 0 {
		t.Fatalf("yaml HA status=%d code=%d", status, code)
	}
	yamlText, _ := data["yaml"].(string)
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(yamlText), &doc); err != nil {
		t.Fatalf("yaml invalid: %v\n%s", err, yamlText)
	}
	relayDoc, _ := doc["relay"].(map[string]any)
	haDoc, _ := relayDoc["ha"].(map[string]any)
	if haDoc == nil || haDoc["enabled"] != true || haDoc["failback"] != true {
		t.Fatalf("manifest ha = %+v\n%s", haDoc, yamlText)
	}
	linkDocs, _ := relayDoc["links"].([]any)
	if len(linkDocs) != 2 || linkDocs[1].(map[string]any)["priority"] != 1 {
		t.Fatalf("manifest links = %+v\n%s", linkDocs, yamlText)
	}

	// 关闭 ha 且恢复单链路：清单不再渲染 ha 段。
	off := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"ha-node","node_id":"/ha/a/b","enabled":true,` +
		`"ha":{"enabled":false,"failback":true},"links":[{"peer_id":"/ha/a","addr":"127.0.0.1:1","dial":"self"}],` +
		`"ingress":[{"listen":"127.0.0.1:18090","target":"/ha/a/b/c","service":"http"}]}`
	status, code, msg, data = relayPerform(t, env.h, http.MethodPut, nodePath, off)
	if status != 200 || code != 0 {
		t.Fatalf("disable HA status=%d code=%d msg=%s", status, code, msg)
	}
	node, _ = data["node"].(map[string]any)
	ha, _ = node["ha"].(map[string]any)
	if ha == nil || ha["enabled"] != false || ha["failback"] != false {
		t.Fatalf("disabled ha view = %+v, want failback cleared", ha)
	}
	status, code, _, data = relayPerform(t, env.h, http.MethodGet, nodePath+"/yaml", "")
	if status != 200 || code != 0 {
		t.Fatalf("yaml off status=%d code=%d", status, code)
	}
	plainYAML, _ = data["yaml"].(string)
	if strings.Contains(plainYAML, "ha:") {
		t.Fatalf("HA disabled manifest should omit ha section:\n%s", plainYAML)
	}
}

func TestRelayNodeE2EConfigAndManifest(t *testing.T) {
	env := newRelayEnv(t)
	base := "/api/v1/projects/" + itoa(env.project.ID) + "/relay/nodes"
	createBody := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"e2e-node","node_id":"/e2e/a"}`
	status, code, msg, data := relayPerform(t, env.h, http.MethodPost, base, createBody)
	if status != 200 || code != 0 {
		t.Fatalf("create status=%d code=%d msg=%s", status, code, msg)
	}
	node, _ := data["node"].(map[string]any)
	id := uint64(node["id"].(float64))
	e2e, _ := node["e2e"].(map[string]any)
	if e2e == nil || e2e["enabled"] != false {
		t.Fatalf("e2e defaults = %+v, want enabled=false", e2e)
	}
	nodePath := "/api/v1/relay/nodes/" + itoa(id)
	status, code, _, data = relayPerform(t, env.h, http.MethodGet, nodePath+"/yaml", "")
	if status != 200 || code != 0 {
		t.Fatalf("yaml status=%d code=%d", status, code)
	}
	plainYAML, _ := data["yaml"].(string)
	if strings.Contains(plainYAML, "e2e:") {
		t.Fatalf("e2e disabled manifest should omit e2e section:\n%s", plainYAML)
	}
	if strings.Contains(plainYAML, "\n    e2e: true") {
		t.Fatalf("e2e disabled manifest should omit entry e2e fields:\n%s", plainYAML)
	}

	// 条目开启 e2e 但总开关关闭 → 明确拒绝。
	disabledWithEntry := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"e2e-node","node_id":"/e2e/a","enabled":true,` +
		`"ingress":[{"listen":"127.0.0.1:18090","target":"/e2e/a/b","service":"http","e2e":true}]}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPut, nodePath, disabledWithEntry); code == 0 || !strings.Contains(msg, "e2e.enabled=true") {
		t.Fatalf("entry e2e without e2e.enabled accepted: code=%d msg=%s", code, msg)
	}
	disabledExpose := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"e2e-node","node_id":"/e2e/a","enabled":true,` +
		`"expose":[{"name":"http","addr":"127.0.0.1:18081","e2e":true}]}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPut, nodePath, disabledExpose); code == 0 || !strings.Contains(msg, "e2e.enabled=true") {
		t.Fatalf("expose e2e without e2e.enabled accepted: code=%d msg=%s", code, msg)
	}
	// 开启但证书/服务名缺失 → 拒绝。
	missingTLS := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"e2e-node","node_id":"/e2e/a","e2e":{"enabled":true}}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPut, nodePath, missingTLS); code == 0 || !strings.Contains(msg, "e2e.tls") {
		t.Fatalf("e2e missing tls accepted: code=%d msg=%s", code, msg)
	}
	missingName := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"e2e-node","node_id":"/e2e/a","e2e":{"enabled":true,` +
		`"tls":{"ca_file":"/etc/relay-tls/ca.crt","cert_file":"/etc/relay-tls/a.crt","key_file":"/etc/relay-tls/a.key"}}}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPut, nodePath, missingName); code == 0 || !strings.Contains(msg, "server_name") {
		t.Fatalf("e2e missing server_name accepted: code=%d msg=%s", code, msg)
	}

	// 合法配置：持久化、视图回读与清单渲染。
	validBody := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"e2e-node","node_id":"/e2e/a","enabled":true,` +
		`"listen":"0.0.0.0:19443",` +
		`"ingress":[{"listen":"0.0.0.0:18090","target":"/e2e/a/b","service":"http","e2e":true}],` +
		`"tls":{"ca_file":"/etc/relay-tls/ca.crt","cert_file":"/etc/relay-tls/a.crt","key_file":"/etc/relay-tls/a.key"},` +
		`"e2e":{"enabled":true,"tls":{"ca_file":"/etc/relay-tls/ca.crt","cert_file":"/etc/relay-tls/a.crt","key_file":"/etc/relay-tls/a.key","server_name":"relay-d"}}}`
	status, code, msg, data = relayPerform(t, env.h, http.MethodPut, nodePath, validBody)
	if status != 200 || code != 0 {
		t.Fatalf("update e2e status=%d code=%d msg=%s", status, code, msg)
	}
	node, _ = data["node"].(map[string]any)
	e2e, _ = node["e2e"].(map[string]any)
	if e2e == nil || e2e["enabled"] != true {
		t.Fatalf("updated e2e = %+v", e2e)
	}
	e2eTLS, _ := e2e["tls"].(map[string]any)
	if e2eTLS == nil || e2eTLS["server_name"] != "relay-d" || e2eTLS["cert_file"] != "/etc/relay-tls/a.crt" {
		t.Fatalf("updated e2e.tls = %+v", e2eTLS)
	}
	ingress, _ := node["ingress"].([]any)
	if len(ingress) != 1 || ingress[0].(map[string]any)["e2e"] != true {
		t.Fatalf("updated ingress e2e = %+v", node["ingress"])
	}
	status, code, _, data = relayPerform(t, env.h, http.MethodGet, nodePath+"/yaml", "")
	if status != 200 || code != 0 {
		t.Fatalf("yaml e2e status=%d code=%d", status, code)
	}
	yamlText, _ := data["yaml"].(string)
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(yamlText), &doc); err != nil {
		t.Fatalf("yaml invalid: %v\n%s", err, yamlText)
	}
	relayDoc, _ := doc["relay"].(map[string]any)
	e2eDoc, _ := relayDoc["e2e"].(map[string]any)
	if e2eDoc == nil || e2eDoc["enabled"] != true {
		t.Fatalf("manifest e2e section missing: %+v\n%s", relayDoc, yamlText)
	}
	e2eTLSDoc, _ := e2eDoc["tls"].(map[string]any)
	if e2eTLSDoc == nil || e2eTLSDoc["server_name"] != "relay-d" || e2eTLSDoc["ca_file"] != "/etc/relay-tls/ca.crt" {
		t.Fatalf("manifest e2e tls = %+v\n%s", e2eTLSDoc, yamlText)
	}
	ingressDoc, _ := relayDoc["ingress"].([]any)
	if len(ingressDoc) != 1 || ingressDoc[0].(map[string]any)["e2e"] != true {
		t.Fatalf("manifest ingress e2e = %+v\n%s", ingressDoc, yamlText)
	}

	// 关闭 e2e 后清单恢复无 e2e 段（默认关零残留）。
	offBody := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"e2e-node","node_id":"/e2e/a","enabled":true,` +
		`"ingress":[{"listen":"0.0.0.0:18090","target":"/e2e/a/b","service":"http"}],` +
		`"tls":{"ca_file":"/etc/relay-tls/ca.crt","cert_file":"/etc/relay-tls/a.crt","key_file":"/etc/relay-tls/a.key"}}`
	status, code, msg, _ = relayPerform(t, env.h, http.MethodPut, nodePath, offBody)
	if status != 200 || code != 0 {
		t.Fatalf("disable e2e status=%d code=%d msg=%s", status, code, msg)
	}
	status, code, _, data = relayPerform(t, env.h, http.MethodGet, nodePath+"/yaml", "")
	if status != 200 || code != 0 {
		t.Fatalf("yaml off status=%d code=%d", status, code)
	}
	plainYAML, _ = data["yaml"].(string)
	if strings.Contains(plainYAML, "e2e:") {
		t.Fatalf("e2e disabled again manifest should omit e2e section:\n%s", plainYAML)
	}
}

func TestRelayNodeCRUDAndApply(t *testing.T) {
	env := newRelayEnv(t)
	base := "/api/v1/projects/" + itoa(env.project.ID) + "/relay/nodes"

	// 1) 创建草稿（enabled 缺省 false，允许空 links/expose/ingress）。
	createBody := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"入口中继","node_id":"/dc1/relay-a"}`
	status, code, msg, data := relayPerform(t, env.h, http.MethodPost, base, createBody)
	if status != 200 || code != 0 {
		t.Fatalf("create status=%d code=%d msg=%s", status, code, msg)
	}
	node, _ := data["node"].(map[string]any)
	if node == nil {
		t.Fatalf("create data missing node: %+v", data)
	}
	id := uint64(node["id"].(float64))
	if node["enabled"] != false {
		t.Fatalf("default enabled = %v, want false", node["enabled"])
	}
	limits, _ := node["limits"].(map[string]any)
	if limits["max_streams"].(float64) != 1024 || limits["hop_limit"].(float64) != 16 ||
		limits["open_timeout_ms"].(float64) != 5000 {
		t.Fatalf("limits defaults = %+v", limits)
	}
	if node["agent_hostname"] != "relay-node-1" {
		t.Fatalf("agent_hostname = %v", node["agent_hostname"])
	}
	plugin, _ := node["plugin"].(map[string]any)
	if plugin["reported"] != false {
		t.Fatalf("plugin state default = %+v", plugin)
	}
	telemetry, _ := node["telemetry"].(map[string]any)
	if telemetry == nil || telemetry["enabled"] != false || telemetry["push_interval"] != "60s" {
		t.Fatalf("telemetry defaults = %+v, want enabled=false push_interval=60s", telemetry)
	}

	// 2) 列表 + 详情。
	status, code, _, data = relayPerform(t, env.h, http.MethodGet, base, "")
	if status != 200 || code != 0 {
		t.Fatalf("list status=%d code=%d", status, code)
	}
	if got, _ := data["list"].([]any); len(got) != 1 {
		t.Fatalf("list len = %d", len(got))
	}
	nodePath := "/api/v1/relay/nodes/" + itoa(id)
	status, code, _, data = relayPerform(t, env.h, http.MethodGet, nodePath, "")
	if status != 200 || code != 0 || data["node"] == nil {
		t.Fatalf("get status=%d code=%d data=%+v", status, code, data)
	}

	// 3) 校验：启用但无任何能力被拒绝；链接 peer 非祖先/后代被拒绝；TLS 半配被拒绝。
	badEnable := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"入口中继","node_id":"/dc1/relay-a","enabled":true}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPut, nodePath, badEnable); code == 0 || !strings.Contains(msg, "at least one") {
		t.Fatalf("enabled without capability accepted: code=%d msg=%s", code, msg)
	}
	badLink := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"入口中继","node_id":"/dc1/relay-a","enabled":true,` +
		`"links":[{"peer_id":"/other/x","addr":"127.0.0.1:9443","dial":"self"}]}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPut, nodePath, badLink); code == 0 || !strings.Contains(msg, "ancestor or descendant") {
		t.Fatalf("unrelated link accepted: code=%d msg=%s", code, msg)
	}
	badTLS := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"入口中继","node_id":"/dc1/relay-a","tls":{"ca_file":"/ca.pem"}}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPut, nodePath, badTLS); code == 0 || !strings.Contains(msg, "tls") {
		t.Fatalf("partial tls accepted: code=%d msg=%s", code, msg)
	}
	badTelemetry := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"入口中继","node_id":"/dc1/relay-a","telemetry":{"enabled":true,"push_interval":"not-a-duration"}}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPut, nodePath, badTelemetry); code == 0 || !strings.Contains(msg, "telemetry.push_interval") {
		t.Fatalf("invalid telemetry interval accepted: code=%d msg=%s", code, msg)
	}

	// 4) 合法更新：开启 + 上游链路 + 端点暴露 + 限额。
	updateBody := `{
	  "agent_id":` + itoa(env.agent.ID) + `,
	  "name":"入口中继","node_id":"/dc1/relay-a","enabled":true,
	  "listen":"0.0.0.0:9443",
	  "links":[{"peer_id":"/dc1/relay-a/child","addr":"10.0.0.22:9443","dial":""}],
	  "expose":[{"name":"http","addr":"127.0.0.1:18081","allow_from":["/dc1"]}],
	  "ingress":[{"listen":"127.0.0.1:18090","target":"/dc1/relay-a/child","service":"http"}],
	  "limits":{"max_streams":256,"hop_limit":8,"open_timeout_ms":3000},
	  "tls":{"ca_file":"/etc/relay/ca.crt","cert_file":"/etc/relay/a.crt","key_file":"/etc/relay/a.key"},
	  "telemetry":{"enabled":true,"push_interval":"30s"}
	}`
	status, code, msg, data = relayPerform(t, env.h, http.MethodPut, nodePath, updateBody)
	if status != 200 || code != 0 {
		t.Fatalf("update status=%d code=%d msg=%s", status, code, msg)
	}
	node, _ = data["node"].(map[string]any)
	if node["enabled"] != true || node["listen"] != "0.0.0.0:9443" {
		t.Fatalf("updated node = %+v", node)
	}
	links, _ := node["links"].([]any)
	if len(links) != 1 || links[0].(map[string]any)["dial"] != "self" {
		t.Fatalf("links normalized wrong: %+v", node["links"])
	}
	telemetry, _ = node["telemetry"].(map[string]any)
	if telemetry == nil || telemetry["enabled"] != true || telemetry["push_interval"] != "30s" {
		t.Fatalf("updated telemetry = %+v, want enabled=true push_interval=30s", telemetry)
	}

	// 5) YAML 预览：与下发内容同源，包含顶层 enable 与 relay 段。
	status, code, _, data = relayPerform(t, env.h, http.MethodGet, nodePath+"/yaml", "")
	if status != 200 || code != 0 {
		t.Fatalf("yaml status=%d code=%d", status, code)
	}
	yamlText, _ := data["yaml"].(string)
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(yamlText), &doc); err != nil {
		t.Fatalf("yaml invalid: %v\n%s", err, yamlText)
	}
	if doc["name"] != "relay" || doc["enable"] != true || doc["mode"] != "daemon" {
		t.Fatalf("manifest header = %+v\n%s", doc, yamlText)
	}
	relayDoc, _ := doc["relay"].(map[string]any)
	if relayDoc["enabled"] != true || relayDoc["node_id"] != "/dc1/relay-a" {
		t.Fatalf("manifest relay section = %+v", relayDoc)
	}
	if len(relayDoc["links"].([]any)) != 1 || len(relayDoc["expose"].([]any)) != 1 ||
		len(relayDoc["ingress"].([]any)) != 1 {
		t.Fatalf("manifest sections missing: %+v", relayDoc)
	}
	if !strings.Contains(yamlText, "cert_file: /etc/relay/a.crt") {
		t.Fatalf("tls fields missing from manifest:\n%s", yamlText)
	}
	telemetryDoc, _ := relayDoc["telemetry"].(map[string]any)
	if telemetryDoc == nil || telemetryDoc["enabled"] != true || telemetryDoc["push_interval"] != "30s" {
		t.Fatalf("telemetry missing/wrong in manifest relay section: %+v\n%s", telemetryDoc, yamlText)
	}

	// 6) Apply：创建 plugin_action configure 运维任务，载荷携带完整清单。
	status, code, msg, data = relayPerform(t, env.h, http.MethodPost, nodePath+"/apply", "")
	if status != 200 || code != 0 {
		t.Fatalf("apply status=%d code=%d msg=%s", status, code, msg)
	}
	task, _ := data["task"].(map[string]any)
	if task == nil || task["action"] != "plugin_action" {
		t.Fatalf("apply task = %+v", data["task"])
	}
	payload, _ := task["payload"].(map[string]any)
	if payload["plugin"] != "relay" || payload["action"] != "configure" {
		t.Fatalf("apply payload = %+v", payload)
	}
	cfgText, _ := payload["config"].(string)
	if !strings.Contains(cfgText, "node_id: /dc1/relay-a") || !strings.Contains(cfgText, "enable: true") {
		t.Fatalf("apply config = %s", cfgText)
	}
	if !strings.Contains(cfgText, "telemetry:") || !strings.Contains(cfgText, "enabled: true") ||
		!strings.Contains(cfgText, "push_interval: 30s") {
		t.Fatalf("apply config missing telemetry: %s", cfgText)
	}
	node, _ = data["node"].(map[string]any)
	if node["last_apply_task_id"].(float64) != task["id"].(float64) || node["last_applied_at"] == nil {
		t.Fatalf("node apply state not recorded: %+v", node)
	}
	taskID := uint64(task["id"].(float64))
	if _, err := dao.NewOpsTaskRepository().GetTask(context.Background(), taskID); err != nil {
		t.Fatalf("ops task not persisted: %v", err)
	}

	// 7) 冲突：同 node_id / 同 agent 绑定被拒绝。
	dupNode := `{"agent_id":` + itoa(env.agent2.ID) + `,"name":"副本","node_id":"/dc1/relay-a"}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPost, base, dupNode); code == 0 || !strings.Contains(msg, "already used") {
		t.Fatalf("duplicate node_id accepted: code=%d msg=%s", code, msg)
	}
	dupAgent := `{"agent_id":` + itoa(env.agent.ID) + `,"name":"副本","node_id":"/dc1/relay-b"}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPost, base, dupAgent); code == 0 || !strings.Contains(msg, "already has a relay node") {
		t.Fatalf("duplicate agent accepted: code=%d msg=%s", code, msg)
	}

	// 8) 权限：普通项目成员写被拒（403/业务错误），读可见。
	memberHdr := ut.Header{Key: "X-Test-As", Value: "member"}
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPost, base, `{"agent_id":`+itoa(env.agent2.ID)+`,"name":"x","node_id":"/dc1/x"}`, memberHdr); code == 0 || !strings.Contains(msg, "admin") {
		t.Fatalf("member create accepted: code=%d msg=%s", code, msg)
	}
	if status, code, _, _ := relayPerform(t, env.h, http.MethodGet, base, "", memberHdr); status != 200 || code != 0 {
		t.Fatalf("member list status=%d code=%d", status, code)
	}

	// 9) 删除。
	status, code, _, _ = relayPerform(t, env.h, http.MethodDelete, nodePath, "")
	if status != 200 || code != 0 {
		t.Fatalf("delete status=%d code=%d", status, code)
	}
	if _, code, _, data := relayPerform(t, env.h, http.MethodGet, base, ""); code != 0 {
		t.Fatalf("list after delete code=%d", code)
	} else if got, _ := data["list"].([]any); len(got) != 0 {
		t.Fatalf("list after delete len=%d", len(got))
	}
}

func TestRelayNodeRejectsCrossProjectAndBadPrefix(t *testing.T) {
	env := newRelayEnv(t)
	base := "/api/v1/projects/" + itoa(env.project.ID) + "/relay/nodes"

	// 另一个项目的 agent 不允许绑定。
	otherProject := &model.Project{Name: "relay-other", OwnerID: env.admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(context.Background(), otherProject,
		&model.ProjectMember{UserID: env.admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create other project: %v", err)
	}
	now := time.Now().UTC()
	foreign := &model.Agent{AgentUUID: "uuid-relay-foreign", ProjectID: otherProject.ID,
		Hostname: "foreign", IP: "10.9.9.9", Status: model.AgentStatusAllowed,
		AgentInstalled: true, RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(context.Background(), foreign); err != nil {
		t.Fatalf("create foreign agent: %v", err)
	}
	body := `{"agent_id":` + itoa(foreign.ID) + `,"name":"x","node_id":"/dc1/x"}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPost, base, body); code == 0 || !strings.Contains(msg, "does not belong") {
		t.Fatalf("cross-project agent accepted: code=%d msg=%s", code, msg)
	}

	// 非法 node_id 前缀。
	body = `{"agent_id":` + itoa(env.agent.ID) + `,"name":"x","node_id":"dc1/x"}`
	if _, code, msg, _ := relayPerform(t, env.h, http.MethodPost, base, body); code == 0 || !strings.Contains(msg, "node_id") {
		t.Fatalf("bad prefix accepted: code=%d msg=%s", code, msg)
	}
}
