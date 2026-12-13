package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/app/aisvc"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// setup 内存库 + 管理员 + 可选假上游（返回最近请求体指针）。
func setup(t *testing.T, upstreamURL string) (*Service, *model.User, *string) {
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
		AI: conf.AIConfig{
			AttachmentDir: t.TempDir(), MaxAttachmentBytes: 1 << 20,
			MaxAttachmentsPerMessage: 5, AttachmentTextBytes: 64 << 10, AttachmentTTLHours: 24,
		},
	}
	if upstreamURL != "" {
		conf.GlobalConfig.AIService = conf.AIServiceConfig{BaseURL: upstreamURL, TimeoutSec: 5}
	}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	admin := &model.User{Username: "root", PasswordHash: "x", DisplayName: "root",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	return NewService(), admin, nil
}

// startUpstream v2 SSE 假上游：捕获请求体，回放固定事件序列。
func startUpstream(t *testing.T, sessionID, text string) (*httptest.Server, *string) {
	t.Helper()
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := make([]byte, 1<<20)
		n, _ := readBody(r, raw)
		lastBody = string(raw[:n])
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: data\ndata: {\"session_id\": \"" + sessionID + "\"}\n\n"))
		_, _ = w.Write([]byte("event: text\ndata: {\"delta\": " + quote(text) + "}\n\n"))
		_, _ = w.Write([]byte("event: done\ndata: {\"finish_reason\": \"stop\"}\n\n"))
	}))
	t.Cleanup(srv.Close)
	return srv, &lastBody
}

func readBody(r *http.Request, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := r.Body.Read(buf[total:])
		total += n
		if err != nil {
			return total, nil
		}
	}
	return total, nil
}

func quote(s string) string {
	out, _ := json.Marshal(s)
	return string(out)
}

// seedLegacySession 直插迁移前本地会话（只读存量模拟）。
func seedLegacySession(t *testing.T, ctx context.Context, userID uint64, title string) *model.AISession {
	t.Helper()
	session := &model.AISession{UserID: userID, Title: title,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := dao.NewAIRepository().CreateSession(ctx, session); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	return session
}

func TestProxyChatTranslatesEventsAndReplaysHistory(t *testing.T) {
	upstream, body := startUpstream(t, "aisvc-9", "hello world")
	svc, admin, _ := setup(t, upstream.URL)
	ctx := context.Background()
	session := seedLegacySession(t, ctx, admin.ID, "legacy")
	if err := dao.NewAIRepository().AppendMessage(ctx, &model.AIMessage{
		SessionID: session.ID, Role: "user", Content: "previous question",
		CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	type event struct {
		name string
		data map[string]string
	}
	var events []event
	err := svc.ProxyChat(ctx, "user-jwt", admin, ChatInput{
		SessionID: session.ID, Message: "hi",
	}, func(name string, payload any) error {
		events = append(events, event{name: name, data: payload.(map[string]string)})
		return nil
	})
	if err != nil {
		t.Fatalf("proxy chat: %v", err)
	}
	if len(events) != 2 || events[0].name != "session" ||
		events[0].data["session_id"] != "aisvc-9" {
		t.Fatalf("events = %+v", events)
	}
	if events[1].name != "" || events[1].data["delta"] != "hello world" {
		t.Fatalf("delta event = %+v", events[1])
	}
	// 本地历史以只读方式拼进上下文，不再产生本地写入。
	if !strings.Contains(*body, "previous question") {
		t.Fatalf("history not forwarded: %s", *body)
	}
	if _, messages, err := svc.GetSessionLocal(ctx, admin, session.ID); err != nil || len(messages) != 1 {
		t.Fatalf("local messages mutated: %+v err %v", messages, err)
	}
}

func TestProxyChatGuards(t *testing.T) {
	upstream, _ := startUpstream(t, "s", "x")
	svc, admin, _ := setup(t, upstream.URL)
	ctx := context.Background()
	if err := svc.ProxyChat(ctx, "", admin, ChatInput{Message: "  "},
		func(string, any) error { return nil }); err == nil {
		t.Fatal("empty message accepted")
	}
	// 未配置上游 → 明确的未配置语义（与迁移前 AI_BASE_URL 空一致）。
	plain, admin2, _ := setup(t, "")
	svc2, admin2c := plain, admin2
	_ = admin2c
	if err := svc2.ProxyChat(ctx, "", admin2, ChatInput{Message: "hi"},
		func(string, any) error { return nil }); err == nil {
		t.Fatal("expected not-configured error")
	}
	_ = admin
}

func TestForwardListSessionsMapsRemoteShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"sessions":[` +
			`{"session_id":"ab-1","title":"first","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-02T00:00:00Z"},` +
			`{"session_id":"42","summary":"numeric","created_at":"2026-01-03T00:00:00Z"}]}}`))
	}))
	defer srv.Close()
	svc, admin, _ := setup(t, srv.URL)
	data, err := svc.ForwardListSessions(context.Background(), "jwt", 30, 0)
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	mapped := MapRemoteSessions(data)
	if len(mapped) != 2 {
		t.Fatalf("mapped = %+v", mapped)
	}
	if mapped[0]["id"] != uint64(0) || mapped[0]["session_id"] != "ab-1" ||
		mapped[0]["title"] != "first" {
		t.Fatalf("row0 = %+v", mapped[0])
	}
	if mapped[1]["id"] != uint64(42) {
		t.Fatalf("numeric id should be preserved: %+v", mapped[1])
	}
	_ = admin
}

func TestLocalLegacySessionFallback(t *testing.T) {
	upstream, _ := startUpstream(t, "s", "x")
	svc, admin, _ := setup(t, upstream.URL)
	ctx := context.Background()
	session := seedLegacySession(t, ctx, admin.ID, "存量会话")
	_ = dao.NewAIRepository().AppendMessage(ctx, &model.AIMessage{
		SessionID: session.ID, Role: "assistant", Content: "legacy answer",
		CreatedAt: time.Now().UTC()})

	// 本地数字 id 优先走只读存量（迁移前行为），而非上游。
	sessionView, messages, err := svc.GetSessionLocal(ctx, admin, session.ID)
	if err != nil || sessionView.ID != session.ID || len(messages) != 1 {
		t.Fatalf("local get = %+v err %v", sessionView, err)
	}
	summary, err := svc.SummaryLocal(ctx, admin, session.ID)
	if err != nil || summary["message_count"] != 1 || summary["last_message"] != "legacy answer" {
		t.Fatalf("summary = %+v err %v", summary, err)
	}
	rows, err := svc.ListSessionsLocal(ctx, admin)
	if err != nil || len(rows) != 1 || rows[0].Title != "存量会话" {
		t.Fatalf("local list = %+v err %v", rows, err)
	}
	found, err := svc.SearchSessionsLocal(ctx, admin, "存量")
	if err != nil || len(found) != 1 {
		t.Fatalf("local search = %+v err %v", found, err)
	}
	// 本地删除：会话行与附件目录一并清理（迁移前语义）。
	if err := svc.DeleteSessionLocal(ctx, admin, session.ID); err != nil {
		t.Fatalf("local delete: %v", err)
	}
	rows, _ = svc.ListSessionsLocal(ctx, admin)
	if len(rows) != 0 {
		t.Fatalf("session not deleted: %+v", rows)
	}
}

func TestRepositoryAnalysisRecordsExternalSession(t *testing.T) {
	upstream, _ := startUpstream(t, "aisvc-repo", "分析结论")
	svc, admin, _ := setup(t, upstream.URL)
	ctx := context.Background()
	// 最小项目 + 仓库行（ListRepositoryAnalyses 有项目/仓库可见性校验）。
	project := &model.Project{Name: "demo", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	repo := &model.Repository{ProjectID: project.ID, Name: "ai-repo", PackageFormat: "rpm",
		Arch: "x86_64", MirrorPath: "/ai-repo", CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC()}
	if err := db.GetDB().Create(repo).Error; err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	record := &model.RepositoryAIAnalysis{
		RepositoryID: repo.ID, ProjectID: project.ID, UserID: admin.ID,
		SessionID: 0, ExternalSessionID: "aisvc-repo",
		Question: "q", Answer: "分析结论", CreatedAt: time.Now().UTC(),
	}
	if err := svc.analyses.Create(ctx, record); err != nil {
		t.Fatalf("seed analysis: %v", err)
	}
	rows, err := svc.ListRepositoryAnalyses(ctx, admin, repo.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v err %v", rows, err)
	}
	if rows[0].ExternalSessionID != "aisvc-repo" || rows[0].SessionID != 0 {
		t.Fatalf("external correlation missing: %+v", rows[0])
	}
	updated, err := svc.FeedbackRepositoryAnalysis(ctx, admin, record.ID, "有用", 5)
	if err != nil || updated.Rating != 5 || updated.Feedback != "有用" {
		t.Fatalf("feedback = %+v err %v", updated, err)
	}
}

func TestAttachmentLifecycleKeptLocal(t *testing.T) {
	upstream, _ := startUpstream(t, "s", "x")
	svc, admin, _ := setup(t, upstream.URL)
	ctx := context.Background()
	session := seedLegacySession(t, ctx, admin.ID, "attach")
	attachment, err := svc.UploadAttachment(ctx, admin, session.ID, "a.log",
		"text/plain", int64(len("data")), strings.NewReader("data"))
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	rows, err := svc.ListAttachments(ctx, admin, session.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("list = %+v err %v", rows, err)
	}
	// 跨会话附件拒绝（归属校验保留）。
	other := seedLegacySession(t, ctx, admin.ID, "other")
	if _, err := svc.UploadAttachment(ctx, admin, other.ID+1, "x.log",
		"text/plain", 1, strings.NewReader("x")); err == nil {
		t.Fatal("upload to unknown session accepted")
	}
	if err := svc.DeleteAttachment(ctx, admin, attachment.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
}

func TestAISVCClientSmoke(t *testing.T) {
	// 与 aisvc 包的联动冒烟：Default() 读取全局配置（防构造回归）。
	client := aisvc.Default()
	if client == nil {
		t.Fatal("nil client")
	}
}
