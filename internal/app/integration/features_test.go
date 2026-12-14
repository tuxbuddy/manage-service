package integration

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	aiapp "github.com/tuxbuddy/manage-service/internal/app/ai"
	commandsvc "github.com/tuxbuddy/manage-service/internal/app/command"
	instancesvc "github.com/tuxbuddy/manage-service/internal/app/instance"
	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	repoapp "github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestMetricAggregationTagsAndMeta(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := metricsvc.NewService()
	now := time.Now().UTC().Truncate(time.Second)
	samples := []metricsvc.Sample{
		{Metric: "cpu_usage", Value: 10, Tags: map[string]string{"host": "a"}, TS: now.Add(-120 * time.Second).Unix()},
		{Metric: "cpu_usage", Value: 20, Tags: map[string]string{"host": "a"}, TS: now.Add(-60 * time.Second).Unix()},
		{Metric: "cpu_usage", Value: 30, Tags: map[string]string{"host": "b"}, TS: now.Unix()},
	}
	if err := svc.Ingest(ctx, e.agent.ID, samples); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	points, coverage, err := svc.Aggregate(ctx, e.admin, metricsvc.Query{
		ProjectID: e.project.ID, AgentID: e.agent.ID, Metric: "cpu_usage",
		From: now.Add(-10 * time.Minute), To: now.Add(time.Minute),
	}, 60, "avg")
	if err != nil || len(points) != 3 {
		t.Fatalf("aggregate = %+v err %v", points, err)
	}
	if points[1].Avg != 20 || points[1].Count != 1 {
		t.Fatalf("second bucket = %+v", points[1])
	}
	// 覆盖信息（issue #69）：3 个样本全部参与聚合、无截断。
	if coverage.Truncated || coverage.SampledRows != 3 {
		t.Fatalf("coverage = %+v, want sampled_rows=3 truncated=false", coverage)
	}
	values, err := svc.TagValues(ctx, e.admin, metricsvc.Query{
		ProjectID: e.project.ID, AgentID: e.agent.ID, Metric: "cpu_usage",
		From: now.Add(-10 * time.Minute), To: now.Add(time.Minute),
	}, "host")
	if err != nil || len(values) != 2 || values[0] != "a" || values[1] != "b" {
		t.Fatalf("tag values = %+v err %v", values, err)
	}
	meta, err := svc.SaveMetricDescription(ctx, e.admin, &model.MetricDescription{
		PluginName: "os_monitor", MetricsName: "cpu_usage", MetricsChName: "CPU 使用率", Unit: "%",
	})
	if err != nil || meta.ID == 0 {
		t.Fatalf("save meta: %+v err %v", meta, err)
	}
	rows, err := svc.MetricDescriptions(ctx, "cpu_usage")
	if err != nil || len(rows) != 1 || rows[0].MetricsChName != "CPU 使用率" {
		t.Fatalf("meta rows = %+v err %v", rows, err)
	}
}

func TestClusterKernelAndBusinessStats(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	gormDB := db.GetDB()
	extra := []*model.Agent{
		{AgentUUID: "kernel-a", ProjectID: e.project.ID, Hostname: "k-a", IP: "10.0.0.11",
			MAC: "aa:bb:cc:dd:ee:11", Status: model.AgentStatusAllowed, OSKernel: "6.6.1",
			BusinessLevel1: "biz", BusinessLevel2: "pay", BusinessLevel3: "svc",
			RegisteredAt: time.Now().UTC(), LastSeenAt: time.Now().UTC()},
		{AgentUUID: "kernel-b", ProjectID: e.project.ID, Hostname: "k-b", IP: "10.0.0.12",
			MAC: "aa:bb:cc:dd:ee:12", Status: model.AgentStatusAllowed, OSKernel: "6.6.1",
			BusinessLevel1: "biz", BusinessLevel2: "pay", BusinessLevel3: "svc",
			RegisteredAt: time.Now().UTC(), LastSeenAt: time.Now().UTC()},
		{AgentUUID: "kernel-c", ProjectID: e.project.ID, Hostname: "k-c", IP: "10.0.0.13",
			MAC: "aa:bb:cc:dd:ee:13", Status: model.AgentStatusAllowed, OSKernel: "5.10.0",
			BusinessLevel1: "biz", BusinessLevel2: "order", BusinessLevel3: "svc",
			RegisteredAt: time.Now().UTC(), LastSeenAt: time.Now().UTC()},
	}
	for _, agent := range extra {
		if err := gormDB.Create(agent).Error; err != nil {
			t.Fatalf("create agent: %v", err)
		}
	}
	svc := instancesvc.NewService()
	kernels, err := svc.ClusterKernelStats(ctx, e.admin, e.project.ID, 0, "")
	if err != nil {
		t.Fatalf("kernel stats: %v", err)
	}
	foundKernel := map[string]int64{}
	for _, item := range kernels {
		foundKernel[item.Kernel] = item.Count
	}
	if foundKernel["6.6.1"] != 2 || foundKernel["5.10.0"] != 1 {
		t.Fatalf("kernel stats = %+v", foundKernel)
	}
	counts, err := svc.BusinessInstanceCounts(ctx, e.admin, e.project.ID, "biz", "", nil)
	if err != nil || len(counts) != 2 {
		t.Fatalf("business counts = %+v err %v", counts, err)
	}
	found := false
	for _, item := range counts {
		if item.Level2 == "pay" && item.Count == 2 {
			found = true
		}
	}
	if !found {
		t.Fatalf("pay count missing: %+v", counts)
	}
}

func TestRepositoryAIHistoryAndFeedback(t *testing.T) {
	e := setup(t)
	// issue #4：仓库分析的 LLM 调用转发 ai-service（v2 SSE 聚合）。
	upstream, _ := startFakeAIService(t, "repo looks healthy")
	useAIService(t, upstream.URL)

	ctx := context.Background()
	repo, err := repoapp.NewService().Create(ctx, e.admin, e.project.ID, repoapp.CreateInput{
		Name: "ai-repo", PackageFormat: model.PackageFormatRPM, Arch: "x86_64",
		MirrorPath: "/ai-repo",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	svc := aiapp.NewService()
	session, answer, analysis, err := svc.AnalyzeRepository(ctx, e.admin, "", repo.ID)
	if err != nil || session == nil || answer != "repo looks healthy" || analysis == nil {
		t.Fatalf("analyze: session=%+v answer=%q analysis=%+v err %v", session, answer, analysis, err)
	}
	rows, err := svc.ListRepositoryAnalyses(ctx, e.admin, repo.ID)
	if err != nil || len(rows) != 1 || rows[0].Answer != answer {
		t.Fatalf("analyses = %+v err %v", rows, err)
	}
	// 会话/审计关联：ai-service 会话 id 落在 external_session_id。
	if rows[0].ExternalSessionID != fakeAISessionID {
		t.Fatalf("external_session_id = %q want %q", rows[0].ExternalSessionID, fakeAISessionID)
	}
	if rows[0].SessionID != 0 {
		t.Fatalf("local session_id should be 0 after convergence, got %d", rows[0].SessionID)
	}
	updated, err := svc.FeedbackRepositoryAnalysis(ctx, e.admin, analysis.ID, "helpful", 5)
	if err != nil || updated.Feedback != "helpful" || updated.Rating != 5 {
		t.Fatalf("feedback = %+v err %v", updated, err)
	}
	contextText, err := svc.RepositoryContext(ctx, e.admin, repo.ID)
	if err != nil || !strings.Contains(contextText, "ai-repo") {
		t.Fatalf("context = %q err %v", contextText, err)
	}
}

func TestAIAttachmentDocxAndSweeper(t *testing.T) {
	e := setup(t)
	// issue #4：附件文本注入随转发路径走（docx 抽文本后拼进 messages）。
	upstream, body := startFakeAIService(t, "ok")
	useAIService(t, upstream.URL)
	old := conf.GlobalConfig.AI
	conf.GlobalConfig.AI = conf.AIConfig{
		AttachmentDir: t.TempDir(), MaxAttachmentBytes: 1 << 20, MaxAttachmentsPerMessage: 5,
		AttachmentTextBytes: 64 << 10, AttachmentTTLHours: 24,
	}
	t.Cleanup(func() { conf.GlobalConfig.AI = old })
	svc := aiapp.NewService()
	ctx := context.Background()
	// 迁移前本地会话（只读存量）：dao 直插，模拟升级前创建的数据。
	session := &model.AISession{UserID: e.admin.ID, ProjectID: e.project.ID, Title: "docx",
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := dao.NewAIRepository().CreateSession(ctx, session); err != nil {
		t.Fatalf("seed legacy session: %v", err)
	}
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	file, _ := archive.Create("word/document.xml")
	_, _ = file.Write([]byte(`<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>nginx upstream timeout</w:t></w:r></w:p></w:body></w:document>`))
	_ = archive.Close()
	attachment, err := svc.UploadAttachment(ctx, e.admin, session.ID, "notes.docx",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		int64(buffer.Len()), bytes.NewReader(buffer.Bytes()))
	if err != nil {
		t.Fatalf("upload docx: %v", err)
	}
	if err := svc.ProxyChat(ctx, "", e.admin, aiapp.ChatInput{
		SessionID: session.ID, Message: "analyze", AttachmentIDs: []uint64{attachment.ID},
	}, func(string, any) error { return nil }); err != nil {
		t.Fatalf("chat: %v", err)
	}
	if !strings.Contains(*body, "nginx upstream timeout") {
		t.Fatalf("docx text not injected: %s", *body)
	}
	// 已发送附件被标记绑定，清扫不会误删用户文件。
	bound, err := svc.GetAttachment(ctx, e.admin, attachment.ID)
	if err != nil || bound.MessageID == 0 {
		t.Fatalf("sent attachment should be bound: %+v err %v", bound, err)
	}

	orphan, err := svc.UploadAttachment(ctx, e.admin, session.ID, "orphan.log", "text/plain",
		int64(len("orphan")), strings.NewReader("orphan"))
	if err != nil {
		t.Fatalf("upload orphan: %v", err)
	}
	row, err := svc.GetAttachment(ctx, e.admin, orphan.ID)
	if err != nil {
		t.Fatalf("get orphan: %v", err)
	}
	db.GetDB().Model(&model.AIAttachment{}).Where("id = ?", orphan.ID).
		Update("created_at", time.Now().Add(-48*time.Hour))
	removed, err := svc.SweepExpiredAttachments(ctx)
	if err != nil || removed != 1 {
		t.Fatalf("sweeper removed=%d err=%v", removed, err)
	}
	if _, err := os.Stat(row.StoragePath); !os.IsNotExist(err) {
		t.Fatalf("orphan file still exists: %v", err)
	}
}

func TestRepositoryUploadPauseAndDistributionExport(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := repoapp.NewService()
	repo, err := svc.Create(ctx, e.admin, e.project.ID, repoapp.CreateInput{
		Name: "upload-repo", PackageFormat: model.PackageFormatRPM, Arch: "x86_64",
		MirrorPath: "/upload-repo",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	upload, err := svc.BeginPackageUpload(ctx, e.admin, repo.ID, repoapp.PackageUploadInput{
		Filename: "demo-1.0-1.x86_64.rpm", Name: "demo", Version: "1.0", Release: "1",
		Arch: "x86_64", Size: 4, ChunkSize: 4,
	})
	if err != nil {
		t.Fatalf("begin upload: %v", err)
	}
	if _, err := svc.PutPackageChunk(ctx, e.admin, repo.ID, upload.ID, 0, []byte("data")); err != nil {
		t.Fatalf("put chunk: %v", err)
	}
	paused, err := svc.SetPackageUploadPaused(ctx, e.admin, repo.ID, upload.ID, true)
	if err != nil || paused.Status != "paused" {
		t.Fatalf("pause = %+v err %v", paused, err)
	}
	if _, err := svc.PutPackageChunk(ctx, e.admin, repo.ID, upload.ID, 0, []byte("data")); err == nil {
		t.Fatal("chunk accepted while paused")
	}
	resumed, err := svc.SetPackageUploadPaused(ctx, e.admin, repo.ID, upload.ID, false)
	if err != nil || resumed.Status != "open" {
		t.Fatalf("resume = %+v err %v", resumed, err)
	}
	rows, err := svc.ExportDistributions(ctx, e.admin, repo.ID)
	if err != nil || len(rows) != 0 {
		t.Fatalf("export distributions = %+v err %v", rows, err)
	}
}

func TestRepositoryNodeArtifact(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := repoapp.NewService()
	repo, err := svc.Create(ctx, e.admin, e.project.ID, repoapp.CreateInput{
		Name: "artifact-repo", PackageFormat: model.PackageFormatRPM, Arch: "x86_64",
		MirrorPath: "/artifact-repo",
	})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	content := []byte("node installer")
	row, err := svc.RegisterNodeArtifact(ctx, e.admin, repo.ID, 0, "installer", "1.0", "x86_64",
		"installer.run", int64(len(content)), bytes.NewReader(content))
	if err != nil || row.SHA256 == "" {
		t.Fatalf("register artifact = %+v err %v", row, err)
	}
	rows, err := svc.ListNodeArtifacts(ctx, e.admin, repo.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("list artifacts = %+v err %v", rows, err)
	}
	if _, err := os.Stat(row.StoragePath); err != nil {
		t.Fatalf("artifact file missing: %v", err)
	}
	if err := svc.DeleteNodeArtifact(ctx, e.admin, repo.ID, row.ID); err != nil {
		t.Fatalf("delete artifact: %v", err)
	}
	if _, err := os.Stat(row.StoragePath); !os.IsNotExist(err) {
		t.Fatalf("artifact file still exists: %v", err)
	}
}

func TestCommandPreview(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	repo := &model.Command{ProjectID: e.project.ID, Type: "shell", Domain: "demo", Title: "preview",
		Language: "shell", Content: "echo {name}", ParamsJSON: `[{"name":"name","type":"input","required":true}]`,
		TimeoutSec: 30, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := db.GetDB().Create(repo).Error; err != nil {
		t.Fatalf("create command: %v", err)
	}
	result, err := commandsvc.NewService().Preview(ctx, e.admin, e.project.ID, repo.ID,
		map[string]string{"name": "demo"})
	if err != nil || result.CommandLine != "echo 'demo'" || result.TimeoutSec != 30 {
		t.Fatalf("preview = %+v err %v", result, err)
	}
	// issue #60 判据 3：预览附带特权面可执行性预检。
	if !result.HostRootCompatible || result.HostRootNote == "" {
		t.Fatalf("preview host_root precheck missing: %+v", result)
	}
}
