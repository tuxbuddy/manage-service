package filemanager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func setupFileTest(t *testing.T) (*Service, *model.User, *model.Agent) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ctx := context.Background()
	admin := &model.User{Username: "root", PasswordHash: "x", DisplayName: "root",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	project := &model.Project{Name: "demo", OwnerID: admin.ID}
	if err := db.GetDB().WithContext(ctx).Create(project).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	enabled := true
	agent := &model.Agent{AgentUUID: "uuid-f1", Hostname: "node-f", IP: "10.0.0.6",
		ProjectID: project.ID, Status: model.AgentStatusAllowed, AgentInstalled: true,
		LastSeenAt: time.Now().UTC(), AgentVersion: "0.5.0",
		FileManagerEnabled: &enabled}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	return NewService(), admin, agent
}

func TestFileRequestListAndReadLifecycle(t *testing.T) {
	svc, admin, agent := setupFileTest(t)
	ctx := context.Background()

	view, err := svc.CreateRequest(ctx, admin, CreateInput{
		AgentID: agent.ID, Op: model.FileOpList, Path: "/var/log",
		Args: json.RawMessage("{\"q\":\"app\",\"limit\":50}"),
	})
	if err != nil {
		t.Fatalf("create list request: %v", err)
	}
	if view.Status != model.FileStatusPending || view.Path != "/var/log" {
		t.Fatalf("unexpected view: %+v", view)
	}
	work, err := svc.AgentWork(ctx, agent.ID, 10)
	if err != nil || len(work.Requests) != 1 || work.Requests[0].ID != view.ID ||
		work.Requests[0].Op != model.FileOpList || !strings.Contains(string(work.Requests[0].Args), "\"q\":\"app\"") {
		t.Fatalf("agent work: %+v err=%v", work, err)
	}
	work2, err := svc.AgentWork(ctx, agent.ID, 10)
	if err != nil {
		t.Fatalf("agent work 2: %v", err)
	}
	if len(work2.Requests) != 0 {
		t.Fatalf("leased request must not be redelivered within lease: %+v", work2.Requests)
	}

	result := json.RawMessage("{\"path\":\"/var/log\",\"entries\":[{\"name\":\"app.log\",\"type\":\"file\"}],\"truncated\":false}")
	if err := svc.AgentResult(ctx, agent.ID, AgentResult{RequestID: view.ID, Status: "done", Result: result}); err != nil {
		t.Fatalf("agent result: %v", err)
	}
	got, err := svc.GetRequest(ctx, admin, view.ID)
	if err != nil {
		t.Fatalf("get request: %v", err)
	}
	if got.Request.Status != model.FileStatusDone || len(got.Result) == 0 || got.Download != nil {
		t.Fatalf("unexpected result view: %+v", got)
	}

	// 终态后的重复回执幂等忽略（不覆盖 done）。
	if err := svc.AgentResult(ctx, agent.ID, AgentResult{
		RequestID: view.ID, Status: "failed", ErrorCode: "io_error",
	}); err != nil {
		t.Fatalf("duplicate result should be ignored: %v", err)
	}
	again, err := svc.GetRequest(ctx, admin, view.ID)
	if err != nil || again.Request.Status != model.FileStatusDone {
		t.Fatalf("terminal status overwritten: %+v err=%v", again, err)
	}

	// 失败路径：错误码与消息落库。
	failed, err := svc.CreateRequest(ctx, admin, CreateInput{
		AgentID: agent.ID, Op: model.FileOpRead, Path: "/etc/shadow",
	})
	if err != nil {
		t.Fatalf("create read request: %v", err)
	}
	if work, err := svc.AgentWork(ctx, agent.ID, 10); err != nil || len(work.Requests) != 1 {
		t.Fatalf("agent work for read: %+v err=%v", work, err)
	}
	if err := svc.AgentResult(ctx, agent.ID, AgentResult{
		RequestID: failed.ID, Status: "denied", ErrorCode: "denied_by_policy",
		Error: "path is denied by policy",
	}); err != nil {
		t.Fatalf("agent denied result: %v", err)
	}
	gotFailed, err := svc.GetRequest(ctx, admin, failed.ID)
	if err != nil {
		t.Fatalf("get failed request: %v", err)
	}
	if gotFailed.Request.Status != model.FileStatusDenied ||
		gotFailed.Request.ErrorCode != "denied_by_policy" || len(gotFailed.Result) != 0 {
		t.Fatalf("unexpected failed view: %+v", gotFailed.Request)
	}
}

func TestFileRequestValidationAndGates(t *testing.T) {
	svc, admin, agent := setupFileTest(t)
	ctx := context.Background()

	cases := []CreateInput{
		{AgentID: agent.ID, Op: "write", Path: "/etc/x"},
		{AgentID: agent.ID, Op: model.FileOpList, Path: "etc"},
		{AgentID: agent.ID, Op: model.FileOpRead, Path: "/etc/../etc/passwd"},
		{AgentID: agent.ID, Op: model.FileOpRead, Path: "/etc/passwd", Args: json.RawMessage("{\"offset\":-1}")},
		{AgentID: 0, Op: model.FileOpStat, Path: "/etc/os-release"},
	}
	for i, in := range cases {
		if _, err := svc.CreateRequest(ctx, admin, in); err == nil {
			t.Fatalf("case %d should be rejected: %+v", i, in)
		}
	}

	// 能力位：NULL（旧 agent / 未上报）与 false 一律不支持。
	setAgent := func(updates map[string]any) {
		t.Helper()
		if err := db.GetDB().Model(&model.Agent{}).Where("id = ?", agent.ID).Updates(updates).Error; err != nil {
			t.Fatalf("update agent: %v", err)
		}
	}
	setAgent(map[string]any{"file_manager_enabled": nil})
	if _, err := svc.CreateRequest(ctx, admin, CreateInput{AgentID: agent.ID, Op: model.FileOpList, Path: "/"}); err == nil ||
		!strings.Contains(err.Error(), "does not support file manager") {
		t.Fatalf("NULL capability should be rejected, err=%v", err)
	}
	setAgent(map[string]any{"file_manager_enabled": false})
	if _, err := svc.CreateRequest(ctx, admin, CreateInput{AgentID: agent.ID, Op: model.FileOpList, Path: "/"}); err == nil {
		t.Fatal("disabled capability should be rejected")
	}
	setAgent(map[string]any{"file_manager_enabled": true})

	// 离线节点拒绝。
	stale := time.Now().UTC().Add(-24 * time.Hour)
	setAgent(map[string]any{"last_seen_at": stale})
	if _, err := svc.CreateRequest(ctx, admin, CreateInput{AgentID: agent.ID, Op: model.FileOpList, Path: "/"}); err == nil ||
		!strings.Contains(err.Error(), "offline") {
		t.Fatalf("offline agent should be rejected, err=%v", err)
	}
	// 禁用节点拒绝。
	setAgent(map[string]any{"last_seen_at": time.Now().UTC(), "status": model.AgentStatusBlocked})
	if _, err := svc.CreateRequest(ctx, admin, CreateInput{AgentID: agent.ID, Op: model.FileOpList, Path: "/"}); err == nil {
		t.Fatal("blocked agent should be rejected")
	}
	setAgent(map[string]any{"status": model.AgentStatusAllowed})

	// 同一操作者同一节点未完成请求上限 8。
	for i := 0; i < maxActivePerOperatorAgent; i++ {
		if _, err := svc.CreateRequest(ctx, admin, CreateInput{AgentID: agent.ID, Op: model.FileOpList, Path: "/"}); err != nil {
			t.Fatalf("create request %d: %v", i, err)
		}
	}
	if _, err := svc.CreateRequest(ctx, admin, CreateInput{AgentID: agent.ID, Op: model.FileOpList, Path: "/"}); err == nil ||
		!strings.Contains(err.Error(), "too many unfinished") {
		t.Fatalf("pending limit should reject, err=%v", err)
	}

	// 项目范围：非超管需是节点所属项目成员才能创建与查看。
	bob := &model.User{Username: "bob", PasswordHash: "x", DisplayName: "Bob", Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, bob); err != nil {
		t.Fatalf("create bob: %v", err)
	}
	if _, err := svc.CreateRequest(ctx, bob, CreateInput{AgentID: agent.ID, Op: model.FileOpList, Path: "/"}); err == nil {
		t.Fatal("non-member must not create file requests")
	}
	if err := db.GetDB().WithContext(ctx).Create(&model.ProjectMember{
		ProjectID: agent.ProjectID, UserID: bob.ID, Role: "member",
	}).Error; err != nil {
		t.Fatalf("add project member: %v", err)
	}
	view, err := svc.CreateRequest(ctx, bob, CreateInput{AgentID: agent.ID, Op: model.FileOpList, Path: "/"})
	if err != nil {
		t.Fatalf("member create request: %v", err)
	}
	if _, err := svc.GetRequest(ctx, bob, view.ID); err != nil {
		t.Fatalf("member should read request in own project: %v", err)
	}
}

func TestFileDownloadChunksContentAndLimits(t *testing.T) {
	svc, admin, agent := setupFileTest(t)
	ctx := context.Background()
	data := []byte("hello download world")
	sum := sha256.Sum256(data)
	hexSum := hex.EncodeToString(sum[:])

	req, err := svc.CreateRequest(ctx, admin, CreateInput{
		AgentID: agent.ID, Op: model.FileOpDownload, Path: "/var/log/app.log",
	})
	if err != nil {
		t.Fatalf("create download request: %v", err)
	}
	if work, err := svc.AgentWork(ctx, agent.ID, 10); err != nil || len(work.Requests) != 1 {
		t.Fatalf("agent work: %+v err=%v", work, err)
	}
	// 非末块：请求保持 running，不暴露结果。
	if err := svc.AgentResult(ctx, agent.ID, AgentResult{
		RequestID: req.ID, Status: "done", Chunk: &AgentChunk{Seq: 0, Data: data[:7]},
	}); err != nil {
		t.Fatalf("chunk 0: %v", err)
	}
	mid, err := svc.GetRequest(ctx, admin, req.ID)
	if err != nil || mid.Request.Status != model.FileStatusRunning || mid.Download != nil {
		t.Fatalf("mid download view: %+v err=%v", mid, err)
	}
	// 末块：done + 分块数 / 总大小 / sha256。
	last := AgentResult{
		RequestID: req.ID, Status: "done",
		Chunk:     &AgentChunk{Seq: 1, Data: data[7:], Last: true},
		TotalSize: int64(len(data)), SHA256: hexSum,
	}
	if err := svc.AgentResult(ctx, agent.ID, last); err != nil {
		t.Fatalf("last chunk: %v", err)
	}
	got, err := svc.GetRequest(ctx, admin, req.ID)
	if err != nil {
		t.Fatalf("get download request: %v", err)
	}
	if got.Request.Status != model.FileStatusDone || got.Download == nil ||
		got.Download.ChunkCount != 2 || got.Download.TotalSize != int64(len(data)) ||
		got.Download.SHA256 != hexSum {
		t.Fatalf("unexpected download view: %+v", got)
	}
	filename, chunks, total, err := svc.Content(ctx, admin, req.ID)
	if err != nil {
		t.Fatalf("content: %v", err)
	}
	if filename != "app.log" || total != int64(len(data)) || len(chunks) != 2 {
		t.Fatalf("content meta: name=%q total=%d chunks=%d", filename, total, len(chunks))
	}
	var buf bytes.Buffer
	for _, chunk := range chunks {
		buf.Write(chunk.Data)
	}
	if !bytes.Equal(buf.Bytes(), data) {
		t.Fatalf("content bytes mismatch: %q", buf.String())
	}
	// 重复末块（迟到的重试）幂等：不报错、不改变已终态结果。
	if err := svc.AgentResult(ctx, agent.ID, last); err != nil {
		t.Fatalf("duplicate last chunk should be ignored: %v", err)
	}
	// 非下载请求没有下载内容。
	listReq, err := svc.CreateRequest(ctx, admin, CreateInput{
		AgentID: agent.ID, Op: model.FileOpList, Path: "/",
	})
	if err != nil {
		t.Fatalf("create list request: %v", err)
	}
	if _, _, _, err := svc.Content(ctx, admin, listReq.ID); err == nil {
		t.Fatal("content on non-download request should fail")
	}
	// 把 listReq 领取掉，避免与后面的下载请求同一轮下发。
	if work, err := svc.AgentWork(ctx, agent.ID, 10); err != nil ||
		len(work.Requests) != 1 || work.Requests[0].ID != listReq.ID {
		t.Fatalf("agent work for listReq: %+v err=%v", work, err)
	}

	// 服务端下载大小闸：末块 total_size 超限 → failed too_large。
	big, err := svc.CreateRequest(ctx, admin, CreateInput{
		AgentID: agent.ID, Op: model.FileOpDownload, Path: "/var/log/big.log",
	})
	if err != nil {
		t.Fatalf("create big download request: %v", err)
	}
	if work, err := svc.AgentWork(ctx, agent.ID, 10); err != nil || len(work.Requests) != 1 {
		t.Fatalf("agent work for big: %+v err=%v", work, err)
	}
	if err := svc.AgentResult(ctx, agent.ID, AgentResult{
		RequestID: big.ID, Status: "done",
		Chunk:     &AgentChunk{Seq: 0, Data: []byte("x"), Last: true},
		TotalSize: svc.downloadMax + 1, SHA256: hexSum,
	}); err != nil {
		t.Fatalf("big download result: %v", err)
	}
	gotBig, err := svc.GetRequest(ctx, admin, big.ID)
	if err != nil || gotBig.Request.Status != model.FileStatusFailed || gotBig.Request.ErrorCode != "too_large" {
		t.Fatalf("big download view: %+v err=%v", gotBig, err)
	}
}

func TestFileLeaseRedeliveryAndExpiry(t *testing.T) {
	svc, admin, agent := setupFileTest(t)
	ctx := context.Background()
	base := time.Now().UTC()
	svc.now = func() time.Time { return base }

	req, err := svc.CreateRequest(ctx, admin, CreateInput{
		AgentID: agent.ID, Op: model.FileOpStat, Path: "/etc/os-release",
	})
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	w1, err := svc.AgentWork(ctx, agent.ID, 10)
	if err != nil || len(w1.Requests) != 1 || w1.Requests[0].ID != req.ID {
		t.Fatalf("first lease: %+v err=%v", w1, err)
	}
	if w2, err := svc.AgentWork(ctx, agent.ID, 10); err != nil || len(w2.Requests) != 0 {
		t.Fatalf("lease must hold within window: %+v err=%v", w2, err)
	}
	// 租约过期：只读操作幂等，允许重投。
	svc.now = func() time.Time { return base.Add(requestLeaseDuration + time.Second) }
	w3, err := svc.AgentWork(ctx, agent.ID, 10)
	if err != nil || len(w3.Requests) != 1 || w3.Requests[0].ID != req.ID {
		t.Fatalf("expired lease should redeliver: %+v err=%v", w3, err)
	}

	// 超过 pending TTL 未完成 → expired（由后台清理调用 ExpireStale）。
	later := base.Add(10 * time.Minute)
	svc.now = func() time.Time { return later }
	if _, err := svc.repo.ExpireStale(ctx, later.Add(-svc.pendingTTL), later); err != nil {
		t.Fatalf("expire stale: %v", err)
	}
	expired, err := svc.GetRequest(ctx, admin, req.ID)
	if err != nil || expired.Request.Status != model.FileStatusExpired {
		t.Fatalf("expired view: %+v err=%v", expired, err)
	}

	// 终态请求按保留期清理（含分块）。时钟前进后同步刷新节点心跳，避免被离线门禁拒绝。
	if err := db.GetDB().Model(&model.Agent{}).Where("id = ?", agent.ID).
		Update("last_seen_at", later).Error; err != nil {
		t.Fatalf("refresh agent last_seen_at: %v", err)
	}
	done, err := svc.CreateRequest(ctx, admin, CreateInput{
		AgentID: agent.ID, Op: model.FileOpStat, Path: "/etc/os-release",
	})
	if err != nil {
		t.Fatalf("create done request: %v", err)
	}
	if work, err := svc.AgentWork(ctx, agent.ID, 10); err != nil || len(work.Requests) != 1 {
		t.Fatalf("agent work for done: %+v err=%v", work, err)
	}
	if err := svc.AgentResult(ctx, agent.ID, AgentResult{
		RequestID: done.ID, Status: "done", Result: json.RawMessage("{\"path\":\"/etc/os-release\"}"),
	}); err != nil {
		t.Fatalf("complete done request: %v", err)
	}
	purgeAt := later.Add(svc.resultRetention + time.Minute)
	removed, err := svc.repo.PurgeTerminalBefore(ctx, purgeAt.Add(-svc.resultRetention))
	if err != nil || removed == 0 {
		t.Fatalf("purge terminal requests: removed=%d err=%v", removed, err)
	}
	if _, err := svc.GetRequest(ctx, admin, done.ID); err == nil {
		t.Fatal("purged request should be gone")
	}
}
