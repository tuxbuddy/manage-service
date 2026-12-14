// auth_password_flow_test.go issue #70：改密/禁用/删除联动吊销 Cookie 会话的
// 全链路（真实 gen/parity handler，外部测试包 middleware_test 避免 import cycle）。
//
// 复现 issue 场景：登录同时拿 Cookie + Bearer → 改密 → 修复前旧 Cookie 仍 200，
// 修复后旧 Cookie 与旧 Bearer 一起 401；并防回归「禁用 / 删除用户后旧 Cookie
// 必须失效」。
package middleware_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/protocol/consts"

	genauth "github.com/tuxbuddy/manage-service/gen/http/handler/auth"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
	parityhttp "github.com/tuxbuddy/manage-service/internal/transport/http/parity"
)

// TestPasswordChangeRevokesCookieAndBearer issue #70 判据 1/4 的 HTTP 语义：
// 改密后旧 Cookie 401、旧 Bearer 401（吊销语义不变）；禁用 / 删除用户后
// 旧 Cookie 同样立即失效。
func TestPasswordChangeRevokesCookieAndBearer(t *testing.T) {
	auth := newFlowTestEnv(t, enabledFlowCookieConf())

	h := server.New()
	h.Use(authmw.RequireAuth(auth, func(c *app.RequestContext) bool {
		path := string(c.Path())
		return path == "/api/v1/auth/login" || path == "/api/v1/auth/logout"
	}))
	h.POST("/api/v1/auth/login", genauth.Login)
	h.GET("/api/v1/auth/me", genauth.Me)
	h.POST("/api/v1/users", genauth.CreateUser)
	h.POST("/api/v1/auth/password", parityhttp.ChangePassword)
	h.PATCH("/api/v1/users/:user_id", parityhttp.UpdateUser)
	h.DELETE("/api/v1/users/:user_id", parityhttp.DeleteUser)

	do := func(method, path, body string, headers ...ut.Header) *ut.ResponseRecorder {
		t.Helper()
		hs := append([]ut.Header{{Key: "Content-Type", Value: "application/json"}}, headers...)
		if body == "" {
			return ut.PerformRequest(h.Engine, method, path, nil, hs...)
		}
		return ut.PerformRequest(h.Engine, method, path,
			&ut.Body{Body: strings.NewReader(body), Len: len(body)}, hs...)
	}
	me := func(headers ...ut.Header) *ut.ResponseRecorder {
		t.Helper()
		return ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/auth/me", nil, headers...)
	}
	bearerHdr := func(token string) ut.Header {
		return ut.Header{Key: "Authorization", Value: "Bearer " + token}
	}
	cookieHdr := func(sid string) ut.Header {
		return ut.Header{Key: "Cookie", Value: "manage_session=" + sid}
	}
	login := func(username, password string) (bearer, sid string) {
		t.Helper()
		rec := do(http.MethodPost, "/api/v1/auth/login",
			`{"username":"`+username+`","password":"`+password+`"}`)
		if rec.Code != consts.StatusOK {
			t.Fatalf("login %s = %d, body %s", username, rec.Code, rec.Body.String())
		}
		return extractBearer(t, rec.Body.String()),
			findFlowCookie(t, parseFlowSetCookies(t, rec), "manage_session").Value
	}
	createUser := func(username, password string, operator string) uint64 {
		t.Helper()
		rec := do(http.MethodPost, "/api/v1/users",
			`{"username":"`+username+`","password":"`+password+`"}`, bearerHdr(operator))
		if rec.Code != consts.StatusOK {
			t.Fatalf("create %s = %d, body %s", username, rec.Code, rec.Body.String())
		}
		var envelope struct {
			Data struct {
				User struct {
					ID uint64 `json:"id"`
				} `json:"user"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || envelope.Data.User.ID == 0 {
			t.Fatalf("create %s response = %s, want user.id", username, rec.Body.String())
		}
		return envelope.Data.User.ID
	}

	// 登录：Cookie 与 Bearer 双通道均可用。
	bearer, sid := login("admin", "admin-test-pass")
	if rec := me(cookieHdr(sid)); rec.Code != consts.StatusOK {
		t.Fatalf("me with cookie = %d, want 200", rec.Code)
	}
	if rec := me(bearerHdr(bearer)); rec.Code != consts.StatusOK {
		t.Fatalf("me with bearer = %d, want 200", rec.Code)
	}

	// 改密（issue 复现步骤）：200。
	rec := do(http.MethodPost, "/api/v1/auth/password",
		`{"old_password":"admin-test-pass","new_password":"admin-new-pass"}`,
		bearerHdr(bearer))
	if rec.Code != consts.StatusOK {
		t.Fatalf("change password = %d, body %s", rec.Code, rec.Body.String())
	}

	// 旧 Cookie 必须 401（修复前这里是 200——issue #70 的核心缺陷）。
	if rec := me(cookieHdr(sid)); rec.Code != consts.StatusUnauthorized {
		t.Fatalf("old cookie after password change = %d, want 401; body %s",
			rec.Code, rec.Body.String())
	}
	// 旧 Bearer 依旧 401（#32 已有语义不回退）。
	if rec := me(bearerHdr(bearer)); rec.Code != consts.StatusUnauthorized {
		t.Fatalf("old bearer after password change = %d, want 401", rec.Code)
	}

	// 新密码重新登录：新会话可用（改密不把自己锁死）。
	bearer2, sid2 := login("admin", "admin-new-pass")
	if rec := me(cookieHdr(sid2)); rec.Code != consts.StatusOK {
		t.Fatalf("new cookie = %d, want 200", rec.Code)
	}

	// 防回归 1：禁用用户后旧 Cookie 立即失效（issue 判据 4）。
	bobID := createUser("bob", "bob-pass", bearer2)
	_, bobSid := login("bob", "bob-pass")
	if rec := me(cookieHdr(bobSid)); rec.Code != consts.StatusOK {
		t.Fatalf("bob cookie before disable = %d, want 200", rec.Code)
	}
	rec = do(http.MethodPatch, "/api/v1/users/"+strconv.FormatUint(bobID, 10), `{"status":0}`,
		bearerHdr(bearer2))
	if rec.Code != consts.StatusOK {
		t.Fatalf("disable bob = %d, body %s", rec.Code, rec.Body.String())
	}
	if rec := me(cookieHdr(bobSid)); rec.Code != consts.StatusUnauthorized {
		t.Fatalf("old cookie after disable = %d, want 401", rec.Code)
	}

	// 防回归 2：删除用户后旧 Cookie 立即失效。
	carolID := createUser("carol", "carol-pass", bearer2)
	_, carolSid := login("carol", "carol-pass")
	if rec := me(cookieHdr(carolSid)); rec.Code != consts.StatusOK {
		t.Fatalf("carol cookie before delete = %d, want 200", rec.Code)
	}
	rec = do(http.MethodDelete, "/api/v1/users/"+strconv.FormatUint(carolID, 10), "", bearerHdr(bearer2))
	if rec.Code != consts.StatusOK {
		t.Fatalf("delete carol = %d, body %s", rec.Code, rec.Body.String())
	}
	if rec := me(cookieHdr(carolSid)); rec.Code != consts.StatusUnauthorized {
		t.Fatalf("old cookie after delete = %d, want 401", rec.Code)
	}
}
