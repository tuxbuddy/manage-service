// ai_test.go 旧 /api/v1/ai 入口的 handler 层回归（issue #61）：
// 未配置 AI_SERVICE_BASE_URL 时写操作型接口（创建会话）必须显式失败
// （503 + 非 code:0），不再返回 id=0 的假成功；已配置路径保持占位视图语义。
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

	aiapp "github.com/tuxbuddy/manage-service/internal/app/ai"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newAIEnv 构造带登录用户注入的旧 AI 入口环境；baseURL 为空 = 未配置。
func newAIEnv(t *testing.T, baseURL string) *server.Hertz {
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
		Auth:      conf.AuthConfig{JWTSecret: "ai-handler-test", TokenTTLHours: 1, AdminInitialPassword: "x-pass"},
		AIService: conf.AIServiceConfig{BaseURL: baseURL, TimeoutSec: 5},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })
	// 单例按配置重建（Default 持有构造期读取的上游地址）。
	aiapp.ResetDefaultForTest()
	t.Cleanup(aiapp.ResetDefaultForTest)

	user := &model.User{ID: 7, Username: "ai-user", DisplayName: "ai-user",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	h := server.New()
	h.Use(func(ctx context.Context, c *app.RequestContext) {
		// 复刻 RequireAuth 的用户注入（本文件只测业务分支，不测鉴权栈）。
		c.Next(authsvc.WithUser(ctx, user))
	})
	RegisterAI(h)
	return h
}

func aiPerform(t *testing.T, h *server.Hertz, method, path, body string) (int, map[string]any) {
	t.Helper()
	var b *ut.Body
	if body != "" {
		b = &ut.Body{Body: strings.NewReader(body), Len: len(body)}
	}
	headers := []ut.Header{{Key: "Content-Type", Value: "application/json"}}
	rec := ut.PerformRequest(h.Engine, method, path, b, headers...)
	var envelope map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &envelope)
	return rec.Code, envelope
}

// TestCreateAISessionNotConfiguredFails 未配置时创建会话必须报错：
// HTTP 503、信封 code != 0、消息指明配置项——不再是 code:0 + id=0 假成功。
func TestCreateAISessionNotConfiguredFails(t *testing.T) {
	h := newAIEnv(t, "")
	status, body := aiPerform(t, h, http.MethodPost, "/api/v1/ai/sessions",
		`{"project_id":1,"title":"verify-会话2"}`)
	if status != 503 {
		t.Fatalf("status = %d, want 503 (body=%v)", status, body)
	}
	code, _ := body["code"].(float64)
	if int(code) == 0 {
		t.Fatalf("code = 0, want non-zero error envelope: %v", body)
	}
	message, _ := body["message"].(string)
	if !strings.Contains(message, "AI is not configured") ||
		!strings.Contains(message, "AI_SERVICE_BASE_URL") {
		t.Fatalf("message = %q, want AI_SERVICE_BASE_URL hint", message)
	}
	if data, ok := body["data"]; ok && data != nil {
		t.Fatalf("error response must not carry session data: %v", body)
	}
}

// TestCreateAISessionConfiguredKeepsPlaceholder 已配置路径语义不变：
// 200 + code:0 + 占位会话视图（真实会话由首次 /chat 隐式创建）。
func TestCreateAISessionConfiguredKeepsPlaceholder(t *testing.T) {
	h := newAIEnv(t, "http://127.0.0.1:18000")
	status, body := aiPerform(t, h, http.MethodPost, "/api/v1/ai/sessions",
		`{"project_id":1,"title":"configured-session"}`)
	if status != 200 {
		t.Fatalf("status = %d, want 200 (body=%v)", status, body)
	}
	code, _ := body["code"].(float64)
	if int(code) != 0 {
		t.Fatalf("code = %v, want 0: %v", code, body)
	}
	data, _ := body["data"].(map[string]any)
	session, _ := data["session"].(map[string]any)
	if session == nil {
		t.Fatalf("session missing: %v", body)
	}
	if id, _ := session["id"].(float64); int(id) != 0 {
		t.Fatalf("placeholder id = %v, want 0", session["id"])
	}
	if title, _ := session["title"].(string); title != "configured-session" {
		t.Fatalf("title = %v", session["title"])
	}
}
