package middleware

import (
	"context"
	"net/http"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/network"
	"github.com/cloudwego/hertz/pkg/protocol"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestAuditRecordsRemoteAddrAndOperator manage-service#64 期望 2/5 的固化：
//   - 期望 2：审计行 RemoteAddr 恒为 TCP 对端地址 host（与 IP 的可信裁决
//     值并排留档），ForwardedFor 原样记录客户端自报头——即使头被伪造也不
//     丢失证据；
//   - 期望 5：favorites 等控制台写操作的审计行操作人必有值（Username/
//     UserID 来自 RequireAuth 注入的登录用户——现网 favorites 行 user_name
//     为空是列表响应只有 username 键、按 user_name 读取的展示缺口，落库侧
//     本就有值；列表别名在 parity 层补齐并有对应测试）。本用例固化落库侧
//     语义，防止回归。
func TestAuditRecordsRemoteAddrAndOperator(t *testing.T) {
	// 可信网段空 = 不信任任何代理：来源恒取 TCP 对端地址。
	h, token := newAuditIPTestEnv(t, nil)
	clientIPFunc := app.ClientIPWithOption(app.ClientIPOptions{
		RemoteIPHeaders: []string{"X-Forwarded-For", "X-Real-IP"},
		TrustedCIDRs:    nil,
	})

	// perform 驱动引擎：手动注入 ctx 级可信解析函数（ut 不经
	// allocateContext，引擎级 SetClientIPFunc 不会自动挂到 ctx）。
	perform := func(xff string, conn network.Conn) *model.AuditLog {
		before := auditRowCount()
		ctx := h.Engine.NewContext()
		var r protocol.Request
		r.SetRequestURI("/api/v1/favorites")
		r.Header.SetMethod(http.MethodPost)
		r.Header.Set("Authorization", "Bearer "+token)
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		r.CopyTo(&ctx.Request)
		ctx.SetClientIPFunc(clientIPFunc)
		if conn != nil {
			ctx.SetConn(conn)
		}
		h.Engine.ServeHTTP(context.Background(), ctx)
		rows := waitForAuditRows(t, before+1)
		// 审计列表 id DESC（最新在前）：正序扫描取本请求刚落的行。
		for _, row := range rows {
			if row.Path == "/api/v1/favorites" {
				return row
			}
		}
		t.Fatalf("audit row not found (xff=%q)", xff)
		return nil
	}

	// 无连接（ut 零值对端 0.0.0.0）+ 伪造 XFF：remote_addr/ip 均为对端
	// 地址，伪造头只进 forwarded_for 原样留档，操作人=admin。
	row := perform("203.0.113.9", nil)
	if row.RemoteAddr != "0.0.0.0" {
		t.Errorf("remote_addr = %q, want 0.0.0.0（ut 无连接的对端零值）", row.RemoteAddr)
	}
	if row.IP != "0.0.0.0" {
		t.Errorf("ip = %q, want 0.0.0.0（不可信来源恒取对端）", row.IP)
	}
	if row.ForwardedFor != "203.0.113.9" {
		t.Errorf("forwarded_for = %q, want 原样 203.0.113.9", row.ForwardedFor)
	}
	if row.UserID == 0 || row.Username != "admin" {
		t.Errorf("operator = %d/%q, want admin identity（期望5：写操作操作人必落库）",
			row.UserID, row.Username)
	}
	if row.Action != model.AuditActionWrite {
		t.Errorf("action = %q, want write", row.Action)
	}

	// 伪造 TCP 对端（10.60.1.5）：remote_addr 恒为链路对端 host，
	// 可信网段为空 ⇒ ip 也不采信转发链头。
	row = perform("198.51.100.7", fakeAddrConn{})
	if row.RemoteAddr != "10.60.1.5" {
		t.Errorf("remote_addr = %q, want 10.60.1.5（TCP 对端）", row.RemoteAddr)
	}
	if row.IP == "198.51.100.7" {
		t.Errorf("ip = %q 被伪造头改写（可信网段空）", row.IP)
	}
}
