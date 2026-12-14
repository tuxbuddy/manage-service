// audit_list_test.go 审计列表 API 契约回归（manage-service#64 期望 2/5）：
// 响应行必须透出 remote_addr / forwarded_for 两字段（来源双留档），且操作人
// 以 user_name 别名可读——落库侧 Username 一直有值，此前列表只有 username
// 键，按 user_name 读取的消费方（操作记录页「操作人」列）恒为空。
package parity

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/app/services"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func newAuditListEnv(t *testing.T) (*server.Hertz, string) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret: "audit-list-test", TokenTTLHours: 1, AdminInitialPassword: "audit-pass",
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	auth := authsvc.NewService()
	if _, err := auth.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	token, err := func() (string, error) {
		_, tk, err := auth.Login(ctx, "admin", "audit-pass")
		return tk, err
	}()
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	services.Init()

	h := server.New()
	h.Use(func(cctx context.Context, c *app.RequestContext) {
		jwt := strings.TrimPrefix(string(c.GetHeader("Authorization")), "Bearer ")
		user, err := auth.Authenticate(cctx, jwt)
		if err != nil {
			resp.Fail(cctx, c, err)
			c.Abort()
			return
		}
		c.Next(authsvc.WithUser(cctx, user))
	})
	RegisterAudit(h)
	return h, token
}

func TestAuditListExposesSourceFieldsAndOperator(t *testing.T) {
	h, token := newAuditListEnv(t)
	// 落库一行 favorites 形态的写操作（操作人/来源双字段齐备）。
	S().Audit.Record(context.Background(), auditsvc.Entry{
		UserID: 1, Username: "admin", Action: model.AuditActionWrite,
		Method: "PUT", Path: "/api/v1/favorites", Status: 200,
		IP: "10.42.218.192", RemoteAddr: "10.60.1.5",
		ForwardedFor: "203.0.113.9, 10.60.1.5",
		ActorType:    model.ActorTypeUser, ActorID: "1",
	})

	rec := ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/audit/logs?page=1&page_size=20",
		nil, ut.Header{Key: "Authorization", Value: "Bearer " + token})
	if rec.Code != 200 {
		t.Fatalf("list status = %d body=%s", rec.Code, rec.Body.String())
	}
	var env struct {
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || len(env.Data.List) != 1 {
		t.Fatalf("list resp = %s err=%v", rec.Body.String(), err)
	}
	row := env.Data.List[0]
	if row["user_name"] != "admin" {
		t.Errorf("user_name = %v, want admin（期望5：操作人列可读）", row["user_name"])
	}
	if row["username"] != "admin" {
		t.Errorf("username = %v, want admin（原键保留，不破坏既有消费方）", row["username"])
	}
	if row["remote_addr"] != "10.60.1.5" {
		t.Errorf("remote_addr = %v, want 10.60.1.5（期望2：TCP 对端留档）", row["remote_addr"])
	}
	if row["forwarded_for"] != "203.0.113.9, 10.60.1.5" {
		t.Errorf("forwarded_for = %v, want 原样转发链", row["forwarded_for"])
	}
	if row["ip"] != "10.42.218.192" {
		t.Errorf("ip = %v, want 可信裁决后的来源", row["ip"])
	}
}
