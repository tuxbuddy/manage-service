// audit_window_test.go issue #67：审计时间窗参数的 handler 层回归——
// GET /api/v1/audit/logs 与 POST /api/v1/audit/browse 共用同一套窗口校验：
// 倒置（from > to）必须 400，单端缺省 / 超大跨度按默认窗口语义放行。
package parity

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/protocol/consts"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/app/services"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
)

// newAuditWindowEnv 内存库 + 超管 token + 生产同构鉴权栈 + 审计两条路由。
func newAuditWindowEnv(t *testing.T) (*server.Hertz, string) {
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
		JWTSecret: "audit-window-test", TokenTTLHours: 1, AdminInitialPassword: "win-pass",
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })
	authsvc.ResetDefaultForTest()
	t.Cleanup(authsvc.ResetDefaultForTest)

	auth := authsvc.Default()
	if _, err := auth.EnsureAdmin(context.Background()); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	_, token, err := auth.Login(context.Background(), "admin", "win-pass")
	if err != nil {
		t.Fatalf("login admin: %v", err)
	}
	// S().Audit 需要进程内装载（与生产 bootstrap 同序：DB/Conf 就绪后 Init）。
	services.Init()

	h := server.New()
	h.Use(authmw.RequireAuth(auth, func(c *app.RequestContext) bool {
		return string(c.Path()) == "/api/v1/auth/login"
	}))
	h.GET("/api/v1/audit/logs", listAuditLogs)
	h.POST("/api/v1/audit/browse", recordBrowse)
	return h, token
}

// TestAuditWindowValidation issue #67：倒置 400、非法格式 400（回归）、
// 单端缺省与超大跨度按默认窗口说明放行（200）、browse 同套校验。
func TestAuditWindowValidation(t *testing.T) {
	h, token := newAuditWindowEnv(t)
	get := func(target string) *ut.ResponseRecorder {
		t.Helper()
		return ut.PerformRequest(h.Engine, http.MethodGet, target, nil,
			ut.Header{Key: "Authorization", Value: "Bearer " + token})
	}

	// 倒置窗口：400 + 稳定文案（issue 期望 1）。
	rec := get("/api/v1/audit/logs?page=1&page_size=2&from=1797251000&to=1797240000")
	if rec.Code != consts.StatusBadRequest {
		t.Fatalf("inverted window = %d, want 400; body %s", rec.Code, rec.Body.String())
	}
	// hertz 的 JSON 编码会把 > 转义为 \u003e（文案里是 to must be \u003e= from），
	// 所以这里锚定业务码与文案主干而不是完整句子。
	if !strings.Contains(rec.Body.String(), `"code":1001`) ||
		!strings.Contains(rec.Body.String(), `to must be`) ||
		!strings.Contains(rec.Body.String(), `from`) {
		t.Fatalf("inverted window body = %s, want 1001 + to must be >= from", rec.Body.String())
	}

	// 非法格式仍是 400（回归：顺序校验不能顶掉格式校验）。
	rec = get("/api/v1/audit/logs?from=garbage")
	if rec.Code != consts.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "from must be unix seconds or RFC3339") {
		t.Fatalf("garbage from = %d body %s, want 400 + 格式文案", rec.Code, rec.Body.String())
	}
	rec = get("/api/v1/audit/logs?to=garbage")
	if rec.Code != consts.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "to must be unix seconds or RFC3339") {
		t.Fatalf("garbage to = %d body %s, want 400 + 格式文案", rec.Code, rec.Body.String())
	}

	// 默认窗口说明：单端缺省 = 单边过滤不限另一端；超大跨度 = 不设上限
	//（早于保留窗口的数据已清理，结果自然为空）——都放行 200。
	for _, target := range []string{
		"/api/v1/audit/logs?from=0",                        // 超大跨度（1970 至今）
		"/api/v1/audit/logs?to=1797240000",                 // 只 to
		"/api/v1/audit/logs?from=1797240000",               // 只 from
		"/api/v1/audit/logs?from=1797240000&to=1797251000", // 合法窗口
	} {
		if rec := get(target); rec.Code != consts.StatusOK {
			t.Fatalf("%s = %d, want 200; body %s", target, rec.Code, rec.Body.String())
		}
	}

	// browse：同一套窗口参数一并校验（issue 期望 2）；缺省不带窗口照常留痕。
	browse := func(query string) *ut.ResponseRecorder {
		t.Helper()
		body := `{"path":"/manage/audit","module_id":"audit"}`
		return ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/audit/browse"+query,
			&ut.Body{Body: strings.NewReader(body), Len: len(body)},
			ut.Header{Key: "Content-Type", Value: "application/json"},
			ut.Header{Key: "Authorization", Value: "Bearer " + token})
	}
	rec = browse("?from=1797251000&to=1797240000")
	if rec.Code != consts.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), `"code":1001`) ||
		!strings.Contains(rec.Body.String(), `to must be`) {
		t.Fatalf("browse inverted = %d body %s, want 400", rec.Code, rec.Body.String())
	}
	if rec := browse(""); rec.Code != consts.StatusOK {
		t.Fatalf("browse without window = %d, want 200; body %s", rec.Code, rec.Body.String())
	}
}
