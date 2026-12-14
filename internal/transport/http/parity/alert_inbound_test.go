// alert_inbound_test.go 外部告警入站端点（issue #38 判据 1/2）的 handler 层
// 回归：共享令牌鉴权（缺省禁用 / 错误令牌 / 正确令牌）、AM 格式推送入库、
// 同 fingerprint 重复推送不重复建实例、Prometheus 推送形态。
package parity

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/app/services"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newInboundEnv 内存库 + 管理员/项目/节点种子 + 入站令牌已配置的 Hertz 实例
// （复刻生产 RequireAuth skip：入站端点不走 JWT，由 handler 校验共享令牌）。
func newInboundEnv(t *testing.T, token string) (*server.Hertz, uint64, uint64) {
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
		Auth: conf.AuthConfig{JWTSecret: "inbound-test", TokenTTLHours: 1,
			AdminInitialPassword: "inbound-pass"},
		Alert: conf.AlertConfig{InboundToken: token},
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
	project := &model.Project{Name: "inbound-api", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	agent := &model.Agent{AgentUUID: "uuid-inbound-1", ProjectID: project.ID,
		Hostname: "node-inbound", IP: "10.0.0.11",
		Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: time.Now().UTC(), LastSeenAt: time.Now().UTC()}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	services.Init()

	h := server.New()
	RegisterAlerts(h)
	return h, project.ID, agent.ID
}

// inboundPost 发送入站请求并解析信封。
func inboundPost(t *testing.T, h *server.Hertz, path, token, body string) (int, map[string]any) {
	t.Helper()
	var b *ut.Body
	if body != "" {
		b = &ut.Body{Body: strings.NewReader(body), Len: len(body)}
	}
	headers := []ut.Header{{Key: "Content-Type", Value: "application/json"}}
	if token != "" {
		headers = append(headers, ut.Header{Key: "X-Inbound-Token", Value: token})
	}
	rec := ut.PerformRequest(h.Engine, http.MethodPost, path, b, headers...)
	var envelope struct {
		Code    int            `json:"code"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &envelope)
	if envelope.Data == nil {
		envelope.Data = map[string]any{}
	}
	envelope.Data["_message"] = envelope.Message
	return rec.Code, envelope.Data
}

// TestAlertInboundTokenAuth 判据：令牌缺省 = 端点禁用（404）；错误/缺失
// 令牌 = 401；正确令牌放行。
func TestAlertInboundTokenAuth(t *testing.T) {
	amBody := `{"alerts":[{"status":"firing","labels":{"alertname":"X"}}]}`

	// 未配置令牌：端点禁用。
	h, _, _ := newInboundEnv(t, "")
	if code, _ := inboundPost(t, h, "/api/v1/integrations/alertmanager", "s3cret", amBody); code != 404 {
		t.Fatalf("disabled endpoint code = %d, want 404", code)
	}

	// 配置了令牌：错误 / 缺失 → 401；正确 → 200。
	h2, _, _ := newInboundEnv(t, "s3cret")
	if code, _ := inboundPost(t, h2, "/api/v1/integrations/alertmanager", "wrong", amBody); code != 401 {
		t.Fatalf("wrong token code = %d, want 401", code)
	}
	if code, _ := inboundPost(t, h2, "/api/v1/integrations/alertmanager", "", amBody); code != 401 {
		t.Fatalf("missing token code = %d, want 401", code)
	}
	if code, _ := inboundPost(t, h2, "/api/v1/integrations/alertmanager", "s3cret", amBody); code != 200 {
		t.Fatalf("valid token code = %d, want 200", code)
	}
}

// TestAlertInboundAMPushIdempotent 判据 1/2：AM 格式推送 → 可查告警实例；
// 同 fingerprint 重复推送不重复建实例；resolved 收敛。
func TestAlertInboundAMPushIdempotent(t *testing.T) {
	h, projectID, agentID := newInboundEnv(t, "s3cret")
	body := `{
	  "status": "firing",
	  "alerts": [{
	    "status": "firing",
	    "fingerprint": "am-fp-1",
	    "labels": {
	      "alertname": "DiskSmartDegraded",
	      "severity": "critical",
	      "project_id": "` + strconv.FormatUint(projectID, 10) + `",
	      "agent_id": "` + strconv.FormatUint(agentID, 10) + `"
	    },
	    "annotations": {"summary": "SMART 劣化", "value": "6"},
	    "startsAt": "2026-12-14T00:00:00Z",
	    "generatorURL": "http://prom/graph"
	  }]
	}`
	code, data := inboundPost(t, h, "/api/v1/integrations/alertmanager", "s3cret", body)
	if code != 200 {
		t.Fatalf("push code=%d data=%v", code, data)
	}
	if v, _ := data["created"].(float64); v != 1 {
		t.Fatalf("created = %v, want 1", data)
	}

	// 判据 1：实例可查（项目维度列表面）。
	rows, total, err := dao.NewAlertRepository().ListInstances(context.Background(),
		projectID, "", 0, 20, 0)
	if err != nil || total != 1 {
		t.Fatalf("instances total=%d err=%v", total, err)
	}
	row := rows[0]
	if row.Source != model.AlertSourceExternal || row.Fingerprint != "am-fp-1" {
		t.Fatalf("source=%q fingerprint=%q", row.Source, row.Fingerprint)
	}
	if row.Kind != "DiskSmartDegraded" || row.Severity != "critical" {
		t.Fatalf("kind=%q severity=%q", row.Kind, row.Severity)
	}

	// 判据 2：同 fingerprint 重复推送 → updated，不建第二行。
	code, data = inboundPost(t, h, "/api/v1/integrations/alertmanager", "s3cret", body)
	if code != 200 {
		t.Fatalf("dup push code=%d data=%v", code, data)
	}
	if v, _ := data["updated"].(float64); v != 1 {
		t.Fatalf("updated = %v, want 1", data)
	}
	if _, total, _ := dao.NewAlertRepository().ListInstances(context.Background(),
		projectID, "", 0, 20, 0); total != 1 {
		t.Fatalf("instances total = %d, want 1", total)
	}

	// resolved → 收敛开口告警。
	resolved := `{"alerts":[{"status":"resolved","fingerprint":"am-fp-1",
	  "labels":{"alertname":"DiskSmartDegraded",
	    "project_id":"` + strconv.FormatUint(projectID, 10) + `"}}]}`
	code, data = inboundPost(t, h, "/api/v1/integrations/alertmanager", "s3cret", resolved)
	if code != 200 {
		t.Fatalf("resolved push code=%d data=%v", code, data)
	}
	if v, _ := data["resolved"].(float64); v != 1 {
		t.Fatalf("resolved = %v, want 1", data)
	}
	rows, _, _ = dao.NewAlertRepository().ListInstances(context.Background(),
		projectID, model.AlertStateResolved, 0, 20, 0)
	if len(rows) != 1 || rows[0].ResolvedAt == nil {
		t.Fatalf("resolved instances = %d", len(rows))
	}
}

// TestAlertInboundPrometheusPush Prometheus 推送形态：无 fingerprint（由
// labels 计算）+ 无 status（缺省 firing）。
func TestAlertInboundPrometheusPush(t *testing.T) {
	h, projectID, _ := newInboundEnv(t, "s3cret")
	body := `{"alerts":[{
	  "labels": {"alertname": "PromHighLatency", "severity": "warning",
	    "project_id": "` + strconv.FormatUint(projectID, 10) + `"},
	  "annotations": {"summary": "P99 超阈"},
	  "startsAt": "2026-12-14T00:00:00Z"
	}]}`
	code, data := inboundPost(t, h, "/api/v1/integrations/prometheus", "s3cret", body)
	if code != 200 {
		t.Fatalf("push code=%d data=%v", code, data)
	}
	if v, _ := data["created"].(float64); v != 1 {
		t.Fatalf("created = %v, want 1", data)
	}
	rows, total, err := dao.NewAlertRepository().ListInstances(context.Background(),
		projectID, "", 0, 20, 0)
	if err != nil || total != 1 {
		t.Fatalf("total=%d err=%v", total, err)
	}
	if rows[0].Fingerprint == "" || rows[0].Source != model.AlertSourceExternal {
		t.Fatalf("fingerprint=%q source=%q", rows[0].Fingerprint, rows[0].Source)
	}
	// 同 labels 重复推送 → 指纹一致，不重复建实例。
	code, _ = inboundPost(t, h, "/api/v1/integrations/prometheus", "s3cret", body)
	if code != 200 {
		t.Fatalf("dup code=%d", code)
	}
	if _, total, _ := dao.NewAlertRepository().ListInstances(context.Background(),
		projectID, "", 0, 20, 0); total != 1 {
		t.Fatalf("instances total = %d, want 1", total)
	}
}

// TestAlertInboundRejectsMalformed 畸形请求：非 JSON / 空 alerts → 400。
func TestAlertInboundRejectsMalformed(t *testing.T) {
	h, _, _ := newInboundEnv(t, "s3cret")
	if code, _ := inboundPost(t, h, "/api/v1/integrations/alertmanager",
		"s3cret", "not-json"); code != 400 {
		t.Fatalf("malformed code = %d, want 400", code)
	}
	if code, _ := inboundPost(t, h, "/api/v1/integrations/alertmanager",
		"s3cret", `{"alerts":[]}`); code != 400 {
		t.Fatalf("empty alerts code = %d, want 400", code)
	}
}
