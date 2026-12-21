// events_test.go 出站事件面（issue #18）的 handler 层回归：
// 订阅 CRUD（secret 一次性）、SSE 收流、类型与项目作用域过滤。
package parity

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/network/standard"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	eventapp "github.com/tuxbuddy/manage-service/internal/app/event"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
)

// newEventsEnv 内存库 + 超管 + 两个项目（项目 1 有成员用户）+ 生产同构
// 鉴权栈 + 事件路由。engine 从一开始就绑定随机端口监听（SSE 是流式长连接，
// 进程内 ut recorder 会等流结束——必须走真网络）。
// 返回（engine, 监听器, 超管 token, 成员 token, 项目1 ID）。
func newEventsEnv(t *testing.T) (*server.Hertz, net.Listener, string, string, uint64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret: "events-test", TokenTTLHours: 1, AdminInitialPassword: "ev-pass",
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })
	authsvc.ResetDefaultForTest()
	t.Cleanup(authsvc.ResetDefaultForTest)

	auth := authsvc.NewService()
	if _, err := auth.EnsureAdmin(context.Background()); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	_, adminToken, err := auth.Login(context.Background(), "admin", "ev-pass")
	if err != nil {
		t.Fatalf("login admin: %v", err)
	}
	admin, err := dao.NewUserRepository().GetByUsername(context.Background(), "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}

	projects := dao.NewProjectRepository()
	p1 := &model.Project{Name: "evt-p1", OwnerID: admin.ID}
	if err := projects.CreateWithMember(context.Background(), p1,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create p1: %v", err)
	}
	p2 := &model.Project{Name: "evt-p2", OwnerID: admin.ID}
	if err := projects.CreateWithMember(context.Background(), p2,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create p2: %v", err)
	}
	// 成员用户：只在项目 1 内。
	if _, err := auth.CreateUser(context.Background(), admin, authsvc.CreateUserInput{
		Username: "ev-member", Password: "member-pass",
	}); err != nil {
		t.Fatalf("create member: %v", err)
	}
	member, err := dao.NewUserRepository().GetByUsername(context.Background(), "ev-member")
	if err != nil {
		t.Fatalf("load member: %v", err)
	}
	if err := projects.AddMember(context.Background(), &model.ProjectMember{
		ProjectID: p1.ID, UserID: member.ID, Role: model.ProjectRoleMember,
	}); err != nil {
		t.Fatalf("add member: %v", err)
	}
	_, memberToken, err := auth.Login(context.Background(), "ev-member", "member-pass")
	if err != nil {
		t.Fatalf("login member: %v", err)
	}

	// WithListener + standard transporter：自定义监听器绕开 netpoll 绑定
	// （hertz WithListener 文档要求的标准库传输形态）。
	h := server.New(server.WithListener(ln), server.WithTransport(standard.NewTransporter))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = h.Shutdown(ctx)
	})
	h.Use(authmw.RequireAuth(auth, nil))
	RegisterEvents(h)
	return h, ln, adminToken, memberToken, p1.ID
}

// startEventsServer 启动 engine（Spin 阻塞在后台 goroutine）并等待端口就绪。
func startEventsServer(t *testing.T, h *server.Hertz, ln net.Listener) string {
	t.Helper()
	go h.Spin()
	addr := ln.Addr().String()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		conn, dialErr := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			return "http://" + addr
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("server not ready")
	return ""
}

// sseClient 打开 SSE 连接并把响应行泵进 channel（读协程随 body 关闭退出）。
type sseClient struct {
	lines chan string
	body  io.ReadCloser
}

func openSSE(t *testing.T, baseURL, token, query string) *sseClient {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1/events/stream"+query, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := (&http.Client{Timeout: 0}).Do(req)
	if err != nil {
		t.Fatalf("sse connect: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sse status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("content-type = %q", ct)
	}
	c := &sseClient{lines: make(chan string, 64), body: resp.Body}
	go func() {
		defer close(c.lines)
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			c.lines <- scanner.Text()
		}
	}()
	return c
}

// waitEvent 等待匹配 event 类型的 data 行（超时判失败）。
func (c *sseClient) waitEvent(t *testing.T, eventType string) eventapp.Event {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case line, ok := <-c.lines:
			if !ok {
				t.Fatal("SSE 流提前关闭")
			}
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var ev eventapp.Event
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
				t.Fatalf("bad data line %q: %v", line, err)
			}
			if ev.Type == eventType {
				return ev
			}
			// 非目标事件（说明没被过滤掉）继续读——由调用方断言顺序语义。
		case <-deadline:
			t.Fatalf("等待事件 %s 超时", eventType)
		}
	}
}

// nextEvent 取下一条事件（不匹配类型也返回，供「被过滤事件不应出现」断言）。
func (c *sseClient) nextEvent(t *testing.T) eventapp.Event {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case line, ok := <-c.lines:
			if !ok {
				t.Fatal("SSE 流提前关闭")
			}
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var ev eventapp.Event
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
				t.Fatalf("bad data line %q: %v", line, err)
			}
			return ev
		case <-deadline:
			t.Fatal("等待事件超时")
		}
	}
}

// TestEventSubscriptionCRUD 订阅创建（secret 一次性）→ 列表脱敏 → 删除。
func TestEventSubscriptionCRUD(t *testing.T) {
	h, _, token, _, _ := newEventsEnv(t)

	// 创建：明文 secret 只出现一次。
	code, data := saRequest(t, h, http.MethodPost, "/api/v1/event-subscriptions", token, "",
		`{"name":"fuxi","url":"https://fuxi.example.com/hooks","event_types":["agent.*","task.terminal.*"]}`)
	if code != 200 {
		t.Fatalf("create code=%d data=%v", code, data)
	}
	secret, _ := data["secret"].(string)
	if len(secret) < 40 {
		t.Fatalf("secret = %q", secret)
	}
	sub, _ := data["event_subscription"].(map[string]any)
	if sub == nil || sub["id"] == nil {
		t.Fatalf("create data = %v", data)
	}

	// 列表：secret 脱敏，明文不再出现。
	code, data = saRequest(t, h, http.MethodGet, "/api/v1/event-subscriptions", token, "", "")
	if code != 200 {
		t.Fatalf("list code=%d data=%v", code, data)
	}
	raw, _ := json.Marshal(data)
	if strings.Contains(string(raw), secret) {
		t.Fatal("列表泄露 secret 明文")
	}
	if !strings.Contains(string(raw), "…") {
		t.Fatalf("列表 secret 未脱敏: %s", raw)
	}

	// 非法 URL 拒绝（包括无 host 的 http://）。
	for _, raw := range []string{
		`{"name":"bad","url":"ftp://x"}`,
		`{"name":"bad","url":"http://"}`,
	} {
		code, _ = saRequest(t, h, http.MethodPost, "/api/v1/event-subscriptions", token, "", raw)
		if code != 400 {
			t.Fatalf("bad url %s code=%d, want 400", raw, code)
		}
	}

	// 详情：存在 200；不存在 404（不能把 gorm.ErrRecordNotFound 暴露成 500）。
	id := int(sub["id"].(float64))
	code, _ = saRequest(t, h, http.MethodGet,
		"/api/v1/event-subscriptions/"+itoaStr(id), token, "", "")
	if code != 200 {
		t.Fatalf("get code=%d, want 200", code)
	}
	code, _ = saRequest(t, h, http.MethodGet,
		"/api/v1/event-subscriptions/"+itoaStr(id+999999), token, "", "")
	if code != 404 {
		t.Fatalf("get missing code=%d, want 404", code)
	}
	// 重试不存在的投递同样应 404 而非 500。
	code, _ = saRequest(t, h, http.MethodPost,
		"/api/v1/event-deliveries/999999/retry", token, "", "")
	if code != 404 {
		t.Fatalf("retry missing delivery code=%d, want 404", code)
	}

	// 删除。
	code, _ = saRequest(t, h, http.MethodDelete,
		"/api/v1/event-subscriptions/"+itoaStr(id), token, "", "")
	if code != 200 {
		t.Fatalf("delete code=%d", code)
	}
	code, _ = saRequest(t, h, http.MethodGet, "/api/v1/event-subscriptions", token, "", "")
	if code != 200 {
		t.Fatalf("list after delete code=%d", code)
	}
}

// TestEventStreamSSEAndScope SSE 收流（判据 2）+ 类型过滤 + 项目作用域
// 过滤（判据 3：普通成员只见本项目事件，异项目事件被滤掉）。
func TestEventStreamSSEAndScope(t *testing.T) {
	h, ln, adminToken, memberToken, p1ID := newEventsEnv(t)
	baseURL := startEventsServer(t, h, ln)
	bus := eventapp.Default().Bus()

	// --- 超管 + 类型过滤：task.terminal.* 只收任务终态 ---
	adminStream := openSSE(t, baseURL, adminToken, "?type=task.terminal.*")
	defer adminStream.body.Close()

	// 先发一条会被过滤的 agent.online，再发目标事件——目标事件到达即证明
	// 过滤生效（被滤事件不会出现在流里）。
	bus.Publish(eventapp.Event{ID: "sse-filtered", Type: eventapp.TypeAgentOnline,
		ProjectID: 1, Time: time.Now().UTC()})
	bus.Publish(eventapp.Event{ID: "sse-target", Type: eventapp.TypeTerminalCommand,
		ProjectID: 1, Time: time.Now().UTC(), Data: map[string]any{"status": "success"}})
	ev := adminStream.waitEvent(t, eventapp.TypeTerminalCommand)
	if ev.ID != "sse-target" {
		t.Fatalf("event id = %s, want sse-target（agent.online 应被类型过滤）", ev.ID)
	}

	// --- 成员用户 + 项目作用域：只见项目 1 ---
	memberStream := openSSE(t, baseURL, memberToken, "")
	defer memberStream.body.Close()

	// 异项目（项目 2）事件 → 被滤；项目 1 事件 → 到达。
	bus.Publish(eventapp.Event{ID: "sse-other-project", Type: eventapp.TypeAgentOffline,
		ProjectID: p1ID + 1, Time: time.Now().UTC()})
	bus.Publish(eventapp.Event{ID: "sse-my-project", Type: eventapp.TypeAgentOffline,
		ProjectID: p1ID, Time: time.Now().UTC()})
	ev = memberStream.waitEvent(t, eventapp.TypeAgentOffline)
	if ev.ID != "sse-my-project" {
		t.Fatalf("event id = %s, want sse-my-project（异项目应被过滤）", ev.ID)
	}
	if ev.ProjectID != p1ID {
		t.Fatalf("project_id = %d, want %d", ev.ProjectID, p1ID)
	}

	// 成员指定异项目 project_id → 403（越权）。
	code, data := saRequest(t, h, http.MethodGet,
		"/api/v1/events/stream?project_id="+itoaStr(int(p1ID+1)), memberToken, "", "")
	if code != 403 {
		t.Fatalf("member cross-project stream code=%d data=%v, want 403", code, data)
	}
}

// itoaStr int → 十进制字符串。
func itoaStr(v int) string {
	if v == 0 {
		return "0"
	}
	var buf []byte
	for v > 0 {
		buf = append([]byte{byte('0' + v%10)}, buf...)
		v /= 10
	}
	return string(buf)
}
