package middleware

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/network"
	"github.com/cloudwego/hertz/pkg/protocol"

	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
)

// fakeAddrConn 伪造 TCP 对端地址（仅 RemoteAddr 会被链路触达；其余方法调用
// 会触发嵌入 nil 接口 panic——审计链路不触达它们）。
type fakeAddrConn struct{ network.Conn }

func (c fakeAddrConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("10.60.1.5"), Port: 5555}
}

// fakeIPAddrConn 伪造指定 IP 的 TCP 对端地址（IPv4/IPv6 通用；仅 RemoteAddr
// 会被审计链路触达，语义同 fakeAddrConn）。
type fakeIPAddrConn struct {
	network.Conn
	ip string
}

func (c fakeIPAddrConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP(c.ip), Port: 443}
}

// mustParseCIDRs 测试辅助：解析 CIDR 列表，失败即 Fatal。
func mustParseCIDRs(t *testing.T, raws ...string) []*net.IPNet {
	t.Helper()
	var out []*net.IPNet
	for _, raw := range raws {
		_, cidr, err := net.ParseCIDR(strings.TrimSpace(raw))
		if err != nil {
			t.Fatalf("parse cidr %q: %v", raw, err)
		}
		out = append(out, cidr)
	}
	return out
}

// newAuditIPTestEnv 复用审计测试环境（内存 SQLite + admin token），按生产
// 口径装配 RequireAuth + Audit 中间件与可信解析函数。
func newAuditIPTestEnv(t *testing.T, trustedCIDRs []*net.IPNet) (*server.Hertz, string) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret:            "audit-ip-test-secret",
		TokenTTLHours:        1,
		AdminInitialPassword: "admin-test-pass",
	}, Audit: conf.AuditConfig{ReadEnabled: false}}
	t.Cleanup(func() { conf.GlobalConfig = old })

	auth := authsvc.NewService()
	if _, err := auth.EnsureAdmin(context.Background()); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	_, token, err := auth.Login(context.Background(), "admin", "admin-test-pass")
	if err != nil {
		t.Fatalf("login admin: %v", err)
	}

	svc := auditsvc.NewService()
	h := server.New()
	h.SetClientIPFunc(app.ClientIPWithOption(app.ClientIPOptions{
		RemoteIPHeaders: []string{"X-Forwarded-For", "X-Real-IP"},
		TrustedCIDRs:    trustedCIDRs,
	}))
	h.Use(RequireAuth(auth, func(c *app.RequestContext) bool { return false }))
	h.Use(Audit(svc, auth))
	h.POST("/api/v1/favorites", func(ctx context.Context, c *app.RequestContext) {
		c.String(200, "ok")
	})
	return h, token
}

// TestAuditIPNotSpoofableByForwardedHeaders（manage-service#64 回归）：
// 未经可信代理的连接携带伪造 X-Forwarded-For / X-Real-IP 时，审计来源恒取
// TCP 对端地址，转发链头只原样留档（ForwardedFor），不参与来源解析；
// 来自可信代理网段的连接才采信转发链（取最右一个非可信跳）。
//
// 注：ut 不经 engine.allocateContext，引擎级 SetClientIPFunc 不会自动注入
// ctx，因此本测试手动 ctx.SetClientIPFunc 复刻生产装配。
func TestAuditIPNotSpoofableByForwardedHeaders(t *testing.T) {
	h, token := newAuditIPTestEnv(t, mustParseCIDRs(t, "10.60.0.0/16"))

	// 与生产 bootstrap 相同的可信解析函数（独立变量以便手动注入 ut ctx）。
	clientIPFunc := app.ClientIPWithOption(app.ClientIPOptions{
		RemoteIPHeaders: []string{"X-Forwarded-For", "X-Real-IP"},
		TrustedCIDRs:    mustParseCIDRs(t, "10.60.0.0/16"),
	})

	// perform 构造 RequestContext 驱动引擎：remoteAddr 为空（对端零值）或
	// 注入 fakeAddrConn（10.60.1.5 ∈ 可信网段）。
	perform := func(xff, realIP string, conn network.Conn) (ip, forwarded string) {
		// 记请求前的行数并等本请求的行落库：只等「任意 1 行」时，前一
		// 用例的行已满足条件、本用例的行仍在异步队列，找行会竞态误判。
		before := auditRowCount()
		ctx := h.Engine.NewContext()
		var r protocol.Request
		r.SetRequestURI("/api/v1/favorites")
		r.Header.SetMethod(http.MethodPost)
		r.Header.Set("Authorization", "Bearer "+token)
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		if realIP != "" {
			r.Header.Set("X-Real-IP", realIP)
		}
		r.CopyTo(&ctx.Request)
		ctx.SetClientIPFunc(clientIPFunc)
		if conn != nil {
			ctx.SetConn(conn)
		}
		h.Engine.ServeHTTP(context.Background(), ctx)
		for _, row := range waitForAuditRows(t, before+1) {
			if row.ForwardedFor == xff && xff != "" {
				return row.IP, row.ForwardedFor
			}
			if xff == "" && row.ForwardedFor == "" && row.UserAgent != "" {
				return row.IP, row.ForwardedFor
			}
		}
		t.Fatalf("audit row not found (xff=%q)", xff)
		return "", ""
	}

	// 用例一：伪造头 + 未经可信代理的对端 → 来源恒取对端地址（零值），
	// 两个伪造头都不得参与解析；转发链原样留档。
	ip, forwarded := perform("203.0.113.9", "198.51.100.7", nil)
	if ip == "203.0.113.9" || ip == "198.51.100.7" {
		t.Fatalf("audit ip = %q 被伪造头改写，want TCP 对端地址", ip)
	}
	if ip != "0.0.0.0" {
		t.Errorf("audit ip = %q, want 0.0.0.0（ut 无连接，对端为零值地址）", ip)
	}
	if forwarded != "203.0.113.9" {
		t.Errorf("audit forwarded_for = %q, want 原样留档 203.0.113.9", forwarded)
	}

	// 用例二：可信代理（对端 10.60.1.5）转发链参与解析，取最右非可信跳。
	ip, _ = perform("198.18.0.1", "", fakeAddrConn{})
	if ip != "198.18.0.1" {
		t.Errorf("trusted proxy xff=198.18.0.1 → audit ip = %q, want 198.18.0.1", ip)
	}
	// 用例三：转发链最右跳是可信代理自身 → 继续向左取第一个非可信跳。
	ip, _ = perform("198.18.0.2, 10.60.0.5", "", fakeAddrConn{})
	if ip != "198.18.0.2" {
		t.Errorf("trusted proxy chain → audit ip = %q, want 198.18.0.2", ip)
	}
}

// TestAuditIPIPv6Source（manage-service#64 IPv6 回归）：
//   - IPv6 直连（对端不在可信网段）携带伪造 X-Forwarded-For → 来源恒取对端
//     IPv6 地址，伪造头只原样留档；
//   - IPv6 可信代理转发链 → 最右可信跳被剥除，取第一个非可信 IPv6 跳（多跳）。
func TestAuditIPIPv6Source(t *testing.T) {
	trusted := mustParseCIDRs(t, "2001:db8::/32")
	h, token := newAuditIPTestEnv(t, trusted)

	// 与生产 bootstrap 相同的可信解析函数（独立变量以便手动注入 ut ctx）。
	clientIPFunc := app.ClientIPWithOption(app.ClientIPOptions{
		RemoteIPHeaders: []string{"X-Forwarded-For", "X-Real-IP"},
		TrustedCIDRs:    trusted,
	})

	perform := func(xff string, conn network.Conn) (ip, forwarded string) {
		// 等本请求的行落库（请求前基线 +1，避免前一用例行满足条件的竞态）。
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
		ctx.SetConn(conn)
		h.Engine.ServeHTTP(context.Background(), ctx)
		for _, row := range waitForAuditRows(t, before+1) {
			if row.ForwardedFor == xff {
				return row.IP, row.ForwardedFor
			}
		}
		t.Fatalf("audit row not found (xff=%q)", xff)
		return "", ""
	}

	// 用例一：IPv6 直连（fd00::7 ∉ 可信网段 2001:db8::/32）+ 伪造头 →
	// 来源恒取对端 IPv6 地址，伪造 XFF 不得改写。
	ip, forwarded := perform("203.0.113.9", fakeIPAddrConn{ip: "fd00::7"})
	if ip != "fd00::7" {
		t.Errorf("ipv6 direct audit ip = %q, want fd00::7（伪造 XFF 不得改写）", ip)
	}
	if forwarded != "203.0.113.9" {
		t.Errorf("ipv6 direct forwarded_for = %q, want 原样留档 203.0.113.9", forwarded)
	}

	// 用例二：IPv6 可信代理（2001:db8::1 ∈ 2001:db8::/32）+ 多跳链：
	// 最右跳 2001:db8::2 是可信代理 → 剥除，取第一个非可信跳 2606:4700::1111。
	ip, _ = perform("2606:4700::1111, 2001:db8::2", fakeIPAddrConn{ip: "2001:db8::1"})
	if ip != "2606:4700::1111" {
		t.Errorf("ipv6 trusted chain audit ip = %q, want 2606:4700::1111", ip)
	}
}
