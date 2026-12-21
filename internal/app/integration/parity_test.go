package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
	aiapp "github.com/tuxbuddy/manage-service/internal/app/ai"
	artifactsvc "github.com/tuxbuddy/manage-service/internal/app/artifact"
	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	instancesvc "github.com/tuxbuddy/manage-service/internal/app/instance"
	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	repoapp "github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	parityhttp "github.com/tuxbuddy/manage-service/internal/transport/http/parity"
)

type env struct {
	admin   *model.User
	project *model.Project
	agent   *model.Agent
}

func setup(t *testing.T) *env {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	// parity handler 服务装载（每用例新实例，绑定本用例内存库）
	parityhttp.InitServices()
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Auth:     conf.AuthConfig{JWTSecret: "test", TokenTTLHours: 1, AdminInitialPassword: "test-pass"},
		Artifact: conf.ArtifactConfig{Root: t.TempDir(), MaxBytes: 1 << 20, ChunkBytes: 4},
		Repository: conf.RepositoryConfig{PublishRoot: t.TempDir(), MaxPackageBytes: 1 << 20,
			DownloadWorkers: 1},
		Command: conf.CommandConfig{DefaultTimeoutSec: 30, MaxTimeoutSec: 300, MaxOutputBytes: 1024,
			PendingTTLMinutes: 60},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	admin := &model.User{Username: "root", PasswordHash: "x", DisplayName: "root",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	project := &model.Project{Name: "demo", OwnerID: admin.ID}
	member := &model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project, member); err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "uuid-1", ProjectID: project.ID, Hostname: "node-1",
		IP: "10.0.0.1", MAC: "aa:bb:cc:dd:ee:01", Status: model.AgentStatusAllowed,
		AgentInstalled: true, RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	return &env{admin: admin, project: project, agent: agent}
}

func TestInstanceClusterInventoryAndOverview(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := instancesvc.NewService()
	cluster, err := svc.CreateCluster(ctx, e.admin, e.project.ID, "c1", "demo")
	if err != nil {
		t.Fatalf("create cluster: %v", err)
	}
	clusters, err := svc.ListClusters(ctx, e.admin, e.project.ID)
	if err != nil || len(clusters) != 1 {
		t.Fatalf("clusters = %+v err %v", clusters, err)
	}
	manual, err := agentsvc.NewService().CreateManual(ctx, e.admin, agentsvc.ManualInput{
		ProjectID: e.project.ID, ClusterID: cluster.ID, Hostname: "manual-1", IP: "10.0.0.2",
		MAC: "aa:bb:cc:dd:ee:02", ServerSubType: "physical",
	})
	if err != nil || manual.AgentInstalled {
		t.Fatalf("manual import = %+v err %v", manual, err)
	}
	if err := svc.ReplaceInventory(ctx, e.agent.ID, instancesvc.InventoryPayload{
		OSKernel: "6.6", CPUCount: 8, MemoryKB: 1024, DiskKB: 2048,
		Packages:   []instancesvc.InventoryPackage{{Name: "nginx", Version: "1.24", Arch: "x86_64", Source: "rpm"}},
		SystemArgs: []instancesvc.InventorySystemArg{{Name: "quiet", Value: ""}},
		Plugins: []instancesvc.InventoryPlugin{{
			Name: "sysinfo-collector", Version: "1.0", Status: "running", Enabled: true,
			Cron: "0 */5 * * * *", Running: true, Description: "collect system info",
		}},
	}); err != nil {
		t.Fatalf("inventory: %v", err)
	}
	inventory, err := svc.GetInventory(ctx, e.admin, e.agent.ID)
	if err != nil || len(inventory.Packages) != 1 || len(inventory.SystemArgs) != 1 ||
		len(inventory.Plugins) != 1 || !inventory.Plugins[0].Enabled || !inventory.Plugins[0].Running {
		t.Fatalf("inventory view = %+v err %v", inventory, err)
	}
	projectPlugins, err := svc.ListProjectPlugins(ctx, e.admin, e.project.ID)
	if err != nil || len(projectPlugins) != 1 || projectPlugins[0].Hostname != e.agent.Hostname ||
		projectPlugins[0].Cron != "0 */5 * * * *" {
		t.Fatalf("project plugins = %+v err %v", projectPlugins, err)
	}
	overview, err := svc.Overview(ctx, e.admin, e.project.ID)
	if err != nil || overview.MachineCount != 2 || overview.ClusterCount != 1 {
		t.Fatalf("overview = %+v err %v", overview, err)
	}
	if err := svc.DeleteCluster(ctx, e.admin, cluster.ID); err == nil {
		t.Fatal("deleted cluster with agent")
	}
}

func TestOpsTaskLifecycle(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := opssvc.NewService()
	task, err := svc.Create(ctx, e.admin, e.project.ID, "restart", []uint64{e.agent.ID},
		json.RawMessage(`{"reason":"test"}`))
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	tasks, err := svc.Pull(ctx, e.agent.ID, 5)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("pull = %+v err %v", tasks, err)
	}
	if err := svc.Report(ctx, e.agent.ID, tasks[0].TargetID, "success", "ok",
		json.RawMessage(`{"restart":true}`)); err != nil {
		t.Fatalf("report: %v", err)
	}
	got, err := svc.Get(ctx, e.admin, task.ID)
	if err != nil || got.Status != model.OpsTaskSuccess {
		t.Fatalf("task = %+v err %v", got, err)
	}
	// issue #6：target 视图暴露稳定资源标识（agent uuid）。
	if len(got.Targets) != 1 || got.Targets[0].ResourceID != e.agent.AgentUUID {
		t.Fatalf("target resource_id = %+v want %q", got.Targets, e.agent.AgentUUID)
	}
	if _, err := svc.Retry(ctx, e.admin, task.ID); err == nil {
		t.Fatal("retry succeeded with no failed targets")
	}
	pluginTask, err := svc.Create(ctx, e.admin, e.project.ID, model.OpsActionPlugin,
		[]uint64{e.agent.ID}, json.RawMessage(`{"plugin":"sysinfo-collector","action":"list"}`))
	if err != nil || pluginTask.Action != model.OpsActionPlugin {
		t.Fatalf("plugin task = %+v err %v", pluginTask, err)
	}
	agentTasks, err := svc.Pull(ctx, e.agent.ID, 5)
	if err != nil || len(agentTasks) != 1 || agentTasks[0].Action != model.OpsActionPlugin {
		t.Fatalf("plugin pull = %+v err %v", agentTasks, err)
	}
	if err := svc.Report(ctx, e.agent.ID, agentTasks[0].TargetID, "success", "ok",
		json.RawMessage(`{"plugins":[{"name":"sysinfo-collector","version":"1.0","status":"running","enabled":true,"cron":"0 */5 * * * *","running":true}]}`)); err != nil {
		t.Fatalf("report plugin snapshot: %v", err)
	}
	inventory, err := instancesvc.NewService().GetInventory(ctx, e.admin, e.agent.ID)
	if err != nil || len(inventory.Plugins) != 1 || !inventory.Plugins[0].Enabled ||
		inventory.Plugins[0].Cron != "0 */5 * * * *" {
		t.Fatalf("plugin snapshot not persisted: %+v err %v", inventory, err)
	}
}

func TestArtifactCASAndChunkedUpload(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := artifactsvc.NewService()
	artifact, err := svc.Save(ctx, e.admin, 0, "script", "run.sh", "text/plain",
		bytes.NewReader([]byte("echo hi\n")), int64(len("echo hi\n")))
	if err != nil || artifact.Size != 8 {
		t.Fatalf("save = %+v err %v", artifact, err)
	}
	upload, err := svc.BeginUpload(ctx, e.admin, 0, "chunked", "blob.bin", 10, 4)
	if err != nil {
		t.Fatalf("begin upload: %v", err)
	}
	for index, chunk := range [][]byte{[]byte("0123"), []byte("4567"), []byte("89")} {
		if _, err := svc.PutChunk(ctx, e.admin, upload.ID, index, chunk); err != nil {
			t.Fatalf("put chunk %d: %v", index, err)
		}
	}
	assembled, err := svc.CompleteUpload(ctx, e.admin, upload.ID, "assembled")
	if err != nil || assembled.Size != 10 {
		t.Fatalf("complete = %+v err %v", assembled, err)
	}
	if err := svc.Delete(ctx, artifact.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
}

func TestMetricsIngestQueryAndNames(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := metricsvc.NewService()
	if err := svc.Ingest(ctx, e.agent.ID, []metricsvc.Sample{
		{Metric: "cpu_usage", Value: 12.5, TS: time.Now().Unix()},
		{Metric: "mem_usage", Value: 40, TS: time.Now().Unix()},
	}); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	rows, err := svc.Query(ctx, e.admin, metricsvc.Query{ProjectID: e.project.ID, AgentID: e.agent.ID,
		Metric: "cpu_usage"})
	if err != nil || len(rows) != 1 || rows[0].Value != 12.5 {
		t.Fatalf("query = %+v err %v", rows, err)
	}
	names, err := svc.Names(ctx, e.admin, e.project.ID)
	if err != nil || len(names) != 2 {
		t.Fatalf("names = %+v err %v", names, err)
	}
	latest, err := svc.Latest(ctx, e.admin, e.agent.ID)
	if err != nil || len(latest) != 2 {
		t.Fatalf("latest = %+v err %v", latest, err)
	}
}

func TestAuditAndPermissions(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := auditsvc.NewService()
	svc.Record(ctx, auditsvc.Entry{UserID: e.admin.ID, Username: e.admin.Username,
		Action: model.AuditActionWrite, Method: "POST", Path: "/api/v1/test", Status: 200})
	rows, total, err := svc.List(ctx, e.admin, auditsvc.Filter{Page: 1, PageSize: 20})
	if err != nil || total != 1 || len(rows) != 1 {
		t.Fatalf("audit list = %+v/%d err %v", rows, total, err)
	}
	menus, err := svc.Menus(ctx, e.admin)
	if err != nil || len(menus) == 0 {
		t.Fatalf("menus = %+v err %v", menus, err)
	}
	allowed, err := svc.HasPermission(ctx, e.admin, "/manage/users")
	if err != nil || !allowed {
		t.Fatalf("permission = %v err %v", allowed, err)
	}
}

func TestRepositoryExtras(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := repoapp.NewService()
	repo, err := svc.Create(ctx, e.admin, e.project.ID, repoapp.CreateInput{
		Name: "repo", PackageFormat: "rpm", Arch: "x86_64", MirrorPath: "/repo",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	source, err := svc.CreateSource(ctx, e.admin, repo.ID, "upstream", "https://example.com/repo")
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	name := "renamed"
	updated, err := svc.UpdateSource(ctx, e.admin, repo.ID, source.ID, repoapp.SourceUpdate{Name: &name})
	if err != nil || updated.Name != "renamed" {
		t.Fatalf("update source = %+v err %v", updated, err)
	}
	schedule, err := svc.UpsertSchedule(ctx, e.admin, repo.ID, 3600, true)
	if err != nil || schedule.IntervalSec != 3600 {
		t.Fatalf("schedule = %+v err %v", schedule, err)
	}
	paused, err := svc.SetScheduleEnabled(ctx, e.admin, repo.ID, false)
	if err != nil || paused.Enabled {
		t.Fatalf("pause = %+v err %v", paused, err)
	}
	if err := svc.DeleteSource(ctx, e.admin, repo.ID, source.ID); err != nil {
		t.Fatalf("delete source: %v", err)
	}
	if err := svc.Delete(ctx, e.admin, repo.ID); err != nil {
		t.Fatalf("delete repo: %v", err)
	}
}

func TestRepositoryPackageChunkedUploadAndPublish(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := repoapp.NewService()
	repo, err := svc.Create(ctx, e.admin, e.project.ID, repoapp.CreateInput{
		Name: "upload-repo", PackageFormat: "rpm", Arch: "x86_64", MirrorPath: "/upload",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	payload := []byte("fake-rpm-payload-0123456789")
	upload, err := svc.BeginPackageUpload(ctx, e.admin, repo.ID, repoapp.PackageUploadInput{
		Filename: "nginx-1.24.0-1.el9.x86_64.rpm", Size: int64(len(payload)), ChunkSize: 8,
	})
	if err != nil {
		t.Fatalf("begin upload: %v", err)
	}
	for index, start := 0, 0; start < len(payload); index, start = index+1, start+8 {
		end := start + 8
		if end > len(payload) {
			end = len(payload)
		}
		if _, err := svc.PutPackageChunk(ctx, e.admin, repo.ID, upload.ID, index, payload[start:end]); err != nil {
			t.Fatalf("chunk %d: %v", index, err)
		}
	}
	pkg, err := svc.CompletePackageUpload(ctx, e.admin, repo.ID, upload.ID)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if pkg.Origin != "upload" || pkg.Name != "nginx" || pkg.Version != "1.24.0" || pkg.Release != "1.el9" {
		t.Fatalf("package = %+v", pkg)
	}
	task, err := svc.Publish(ctx, e.admin, repo.ID)
	if err != nil || task.Status != model.TaskStatusSuccess {
		t.Fatalf("publish = %+v err %v", task, err)
	}
}

func TestLegacyChatProxiesToAIService(t *testing.T) {
	e := setup(t)
	// issue #4：旧 /api/v1/ai/chat 转发 ai-service——本地历史（只读）+ 附件
	// 文本拼装 messages，SSE 事件翻译回旧契约（session/message/error）。
	upstream, body := startFakeAIService(t, "hello world")
	useAIService(t, upstream.URL)

	svc := aiapp.NewService()
	ctx := context.Background()
	// 迁移前本地会话 + 历史（只读存量）。
	session := &model.AISession{UserID: e.admin.ID, ProjectID: e.project.ID, Title: "test",
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := dao.NewAIRepository().CreateSession(ctx, session); err != nil {
		t.Fatalf("seed legacy session: %v", err)
	}
	if err := dao.NewAIRepository().AppendMessage(ctx, &model.AIMessage{
		SessionID: session.ID, Role: "user", Content: "earlier question",
		CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	type sseEvent struct {
		event string
		data  map[string]string
	}
	var events []sseEvent
	if err := svc.ProxyChat(ctx, "", e.admin, aiapp.ChatInput{
		SessionID: session.ID, Message: "hi",
	}, func(event string, payload any) error {
		data, _ := payload.(map[string]string)
		events = append(events, sseEvent{event: event, data: data})
		return nil
	}); err != nil {
		t.Fatalf("chat: %v", err)
	}
	if len(events) < 2 {
		t.Fatalf("events = %+v", events)
	}
	if events[0].event != "session" || events[0].data["session_id"] != fakeAISessionID {
		t.Fatalf("first event = %+v", events[0])
	}
	deltas := ""
	for _, ev := range events[1:] {
		deltas += ev.data["delta"]
	}
	if deltas != "hello world" {
		t.Fatalf("deltas = %q", deltas)
	}
	// 本地历史只读：本地消息不因转发而新增。
	_, messages, err := svc.GetSessionLocal(ctx, e.admin, session.ID)
	if err != nil || len(messages) != 1 {
		t.Fatalf("local messages should stay read-only: %+v err %v", messages, err)
	}
	// 上下文带上了本地历史。
	if !strings.Contains(*body, "earlier question") || !strings.Contains(*body, "\"hi\"") {
		t.Fatalf("history not forwarded: %s", *body)
	}
}

func TestAIAttachments(t *testing.T) {
	e := setup(t)
	// issue #4：附件本地兼容存储保留（用户数据不迁移不删除）；
	// 转发对话时附件文本注入 messages（与迁移前注入上游 payload 等效）。
	upstream, body := startFakeAIService(t, "ok")
	useAIService(t, upstream.URL)
	attachmentDir := t.TempDir()
	old := conf.GlobalConfig.AI
	conf.GlobalConfig.AI = conf.AIConfig{
		AttachmentDir: attachmentDir, MaxAttachmentBytes: 1024, MaxAttachmentsPerMessage: 2,
		AttachmentTextBytes: 512,
	}
	t.Cleanup(func() { conf.GlobalConfig.AI = old })

	svc := aiapp.NewService()
	ctx := context.Background()
	session := &model.AISession{UserID: e.admin.ID, ProjectID: e.project.ID, Title: "attach",
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := dao.NewAIRepository().CreateSession(ctx, session); err != nil {
		t.Fatalf("seed legacy session: %v", err)
	}
	attachment, err := svc.UploadAttachment(ctx, e.admin, session.ID, "/var/log/app.log",
		"text/plain", int64(len("nginx upstream timeout\n")), strings.NewReader("nginx upstream timeout\n"))
	if err != nil {
		t.Fatalf("upload attachment: %v", err)
	}
	if attachment.Filename != "app.log" || attachment.SHA256 == "" || attachment.Size == 0 {
		t.Fatalf("attachment = %+v", attachment)
	}
	row, err := svc.GetAttachment(ctx, e.admin, attachment.ID)
	if err != nil {
		t.Fatalf("get attachment: %v", err)
	}
	if _, err := os.Stat(row.StoragePath); err != nil {
		t.Fatalf("attachment file missing: %v", err)
	}
	if _, err := svc.UploadAttachment(ctx, e.admin, session.ID, "big.log", "text/plain", 2048,
		strings.NewReader(strings.Repeat("x", 2048))); err == nil {
		t.Fatal("oversized attachment accepted")
	}
	if err := svc.ProxyChat(ctx, "", e.admin, aiapp.ChatInput{
		SessionID: session.ID, Message: "analyze", AttachmentIDs: []uint64{attachment.ID},
	}, func(string, any) error { return nil }); err != nil {
		t.Fatalf("chat with attachment: %v", err)
	}
	if !strings.Contains(*body, "nginx upstream timeout") || !strings.Contains(*body, "app.log") {
		t.Fatalf("attachment content not injected: %s", *body)
	}
	if err := svc.DeleteAttachment(ctx, e.admin, attachment.ID); err != nil {
		t.Fatalf("delete attachment: %v", err)
	}
	if _, err := os.Stat(row.StoragePath); !os.IsNotExist(err) {
		t.Fatalf("attachment file still exists: %v", err)
	}
}

func TestRepositoryStorageNodeAndPreflight(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := repoapp.NewService()
	repo, err := svc.Create(ctx, e.admin, e.project.ID, repoapp.CreateInput{
		Name: "node-repo", PackageFormat: "rpm", Arch: "x86_64", MirrorPath: "/node-repo",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	root := t.TempDir()
	node, err := svc.CreateStorageNode(ctx, e.admin, e.project.ID, repoapp.StorageNodeInput{
		Name: "local-node", Kind: "local", RootPath: root,
	})
	if err != nil {
		t.Fatalf("create node: %v", err)
	}
	probed, err := svc.ProbeStorageNode(ctx, e.admin, node.ID)
	if err != nil || probed.Status != "success" {
		t.Fatalf("probe = %+v err %v", probed, err)
	}
	record, err := svc.Preflight(ctx, e.admin, repo.ID, node.ID)
	if err != nil || record.Status != "success" {
		t.Fatalf("preflight = %+v err %v", record, err)
	}
	token, enrollment, err := svc.CreateEnrollment(ctx, e.admin, repo.ID, node.ID, 1)
	if err != nil || token == "" || enrollment.TokenPrefix == "" {
		t.Fatalf("enrollment = %q %+v err %v", token, enrollment, err)
	}
	if _, err := svc.CreateInstallSource(ctx, e.admin, repo.ID, "mirror", "https://example.com/repo"); err != nil {
		t.Fatalf("install source: %v", err)
	}
	if _, err := svc.CreateAllowlist(ctx, e.admin, e.project.ID, "10.0.0.*", "test"); err != nil {
		t.Fatalf("allowlist: %v", err)
	}
	// publish an empty repo so migration has a source directory to copy
	if err := os.MkdirAll(svc.StoreRoot(repo.ID), 0o755); err != nil {
		t.Fatalf("mkdir repo root: %v", err)
	}
	task, err := svc.MigrateRepository(ctx, e.admin, repo.ID, node.ID)
	if err != nil || task.Status != model.TaskStatusSuccess {
		t.Fatalf("migrate = %+v err %v", task, err)
	}
}

func TestRemoteRepositoryNodeMigration(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := repoapp.NewService()
	repo, err := svc.Create(ctx, e.admin, e.project.ID, repoapp.CreateInput{
		Name: "remote-repo", PackageFormat: "rpm", Arch: "x86_64", MirrorPath: "/remote",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	sourceFile := filepath.Join(svc.StoreRoot(repo.ID), "repodata", "repomd.xml")
	if err := os.MkdirAll(filepath.Dir(sourceFile), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(sourceFile, []byte("<repomd/>"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	node, err := svc.CreateStorageNode(ctx, e.admin, e.project.ID, repoapp.StorageNodeInput{
		Name: "remote-node", Kind: "remote", BaseURL: "http://127.0.0.1:19090",
	})
	if err != nil {
		t.Fatalf("create node: %v", err)
	}
	task, err := svc.MigrateRepository(ctx, e.admin, repo.ID, node.ID)
	if err != nil || task.Status != model.TaskStatusPending {
		t.Fatalf("migrate = %+v err %v", task, err)
	}
	claimed, err := svc.ClaimNodeTasks(ctx, node.ID, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim migrate = %+v err %v", claimed, err)
	}
	var payload repoapp.NodeTaskPayload
	if err := json.Unmarshal(claimed[0].Payload, &payload); err != nil {
		t.Fatalf("payload: %v", err)
	}
	if len(payload.Files) != 1 || payload.Files[0].Path != "repodata/repomd.xml" {
		t.Fatalf("manifest = %+v", payload.Files)
	}
	if _, err := svc.CommitNodeTask(ctx, node.ID, claimed[0].ID, "success", "ok", `{"count":1}`); err != nil {
		t.Fatalf("commit: %v", err)
	}
	path, err := svc.RepositoryFilePathForNode(ctx, node.ID, repo.ID, "repodata/repomd.xml")
	if err != nil {
		t.Fatalf("file path: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "<repomd/>" {
		t.Fatalf("file = %q err %v", data, err)
	}
}

// TestRepositoryPackageUploadRejectsSizeMismatch 回归：分片齐全但总字节数小于
// 声明大小时必须拒绝完成，不能把截断包按声明 Size 入库。
func TestRepositoryPackageUploadRejectsSizeMismatch(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := repoapp.NewService()
	repo, err := svc.Create(ctx, e.admin, e.project.ID, repoapp.CreateInput{
		Name: "size-mismatch-repo", PackageFormat: "rpm", Arch: "x86_64", MirrorPath: "/size-mismatch",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	upload, err := svc.BeginPackageUpload(ctx, e.admin, repo.ID, repoapp.PackageUploadInput{
		Filename: "nginx-1.24.0-1.el9.x86_64.rpm", Size: 10, ChunkSize: 4,
	})
	if err != nil {
		t.Fatalf("begin upload: %v", err)
	}
	for index, part := range []string{"abc", "def", "gh"} {
		if _, err := svc.PutPackageChunk(ctx, e.admin, repo.ID, upload.ID, index, []byte(part)); err != nil {
			t.Fatalf("chunk %d: %v", index, err)
		}
	}
	if _, err := svc.CompletePackageUpload(ctx, e.admin, repo.ID, upload.ID); err == nil {
		t.Fatal("complete accepted truncated package (total 8 < declared 10)")
	}
	got, err := svc.GetPackageUpload(ctx, e.admin, repo.ID, upload.ID)
	if err != nil {
		t.Fatalf("reload upload: %v", err)
	}
	if got.Status != "open" {
		t.Fatalf("upload status = %s, want open after rejected completion", got.Status)
	}
}

// TestRepositoryURLValidation 回归：CreateSource/UpdateSource/CreateInstallSource
// 统一校验绝对 http(s) URL（scheme + host），不能接受 http:// 这类空主机地址。
func TestRepositoryURLValidation(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := repoapp.NewService()
	repo, err := svc.Create(ctx, e.admin, e.project.ID, repoapp.CreateInput{
		Name: "url-validation-repo", PackageFormat: "rpm", Arch: "x86_64", MirrorPath: "/url-validation",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	source, err := svc.CreateSource(ctx, e.admin, repo.ID, "raw", "https://example.com/repo")
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	bad := "http://"
	if _, err := svc.UpdateSource(ctx, e.admin, repo.ID, source.ID, repoapp.SourceUpdate{URL: &bad}); err == nil {
		t.Fatal("UpdateSource accepted host-less URL")
	}
	if _, err := svc.CreateInstallSource(ctx, e.admin, repo.ID, "mirror", "http://"); err == nil {
		t.Fatal("CreateInstallSource accepted host-less URL")
	}
}
