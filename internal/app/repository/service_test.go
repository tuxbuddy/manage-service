package repository

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type testEnv struct {
	repoSvc    *Service
	projectSvc *projectsvc.Service
	admin      *model.User
	alice      *model.User
	bob        *model.User
	projectID  uint64
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Auth: conf.AuthConfig{
			JWTSecret:            "unit-test-secret",
			TokenTTLHours:        1,
			AdminInitialPassword: "admin-test-pass",
		},
		Repository: conf.RepositoryConfig{
			PublishRoot:     t.TempDir(),
			DownloadWorkers: 2,
		},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	authService := authsvc.NewService()
	if _, err := authService.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	users := dao.NewUserRepository()
	admin, err := users.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	makeUser := func(name string) *model.User {
		if _, err := authService.CreateUser(ctx, admin, authsvc.CreateUserInput{
			Username: name, Password: name + "-pass", DisplayName: name,
		}); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		user, err := users.GetByUsername(ctx, name)
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return user
	}
	alice := makeUser("alice")
	bob := makeUser("bob")

	projectSvc := projectsvc.NewService()
	project, err := projectSvc.Create(ctx, alice, "仓库测试项目", "repo-test", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	return &testEnv{
		repoSvc:    NewService(),
		projectSvc: projectSvc,
		admin:      admin,
		alice:      alice,
		bob:        bob,
		projectID:  project.ID,
	}
}

func assertBizCode(t *testing.T, err error, code int) {
	t.Helper()
	var biz *apperrors.AppError
	if !errors.As(err, &biz) {
		t.Fatalf("error = %v, want BizError %d", err, code)
	}
	if biz.BizCode != code {
		t.Fatalf("biz code = %d, want %d (%s)", biz.BizCode, code, biz.Message)
	}
}

func rpmInput() CreateInput {
	return CreateInput{
		Name:          "el9 基础软件",
		PackageFormat: model.PackageFormatRPM,
		Arch:          "x86_64",
		MirrorPath:    "/repo/el9/x86_64",
		Description:   "测试仓库",
	}
}

func TestRepositoryLifecycle(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	created, err := env.repoSvc.Create(ctx, env.alice, env.projectID, rpmInput())
	if err != nil {
		t.Fatalf("create repository: %v", err)
	}
	if created.PackageFormat != model.PackageFormatRPM || created.Status != model.RepositoryStatusEnabled || created.SourceCount != 0 {
		t.Fatalf("unexpected repository: %+v", created)
	}

	// 同一项目同一 mirror_path 冲突
	_, err = env.repoSvc.Create(ctx, env.alice, env.projectID, rpmInput())
	assertBizCode(t, err, apperrors.CodeConflict)

	// 参数校验
	bad := rpmInput()
	bad.PackageFormat = "apk"
	_, err = env.repoSvc.Create(ctx, env.alice, env.projectID, bad)
	assertBizCode(t, err, apperrors.CodeBadRequest)
	bad = rpmInput()
	bad.MirrorPath = "repo/no-slash"
	_, err = env.repoSvc.Create(ctx, env.alice, env.projectID, bad)
	assertBizCode(t, err, apperrors.CodeBadRequest)
	bad = rpmInput()
	bad.Arch = ""
	_, err = env.repoSvc.Create(ctx, env.alice, env.projectID, bad)
	assertBizCode(t, err, apperrors.CodeBadRequest)

	// 列表与格式过滤
	views, total, page, pageSize, err := env.repoSvc.List(ctx, env.alice, env.projectID, 0, 0, "", "")
	if err != nil || total != 1 || len(views) != 1 || page != 1 || pageSize != defaultPageSize {
		t.Fatalf("list = %+v total %d page %d size %d err %v", views, total, page, pageSize, err)
	}
	_, total, _, _, err = env.repoSvc.List(ctx, env.alice, env.projectID, 1, 20, model.PackageFormatDEB, "")
	if err != nil || total != 0 {
		t.Fatalf("deb filter total = %d err %v", total, err)
	}

	// 非成员不可见
	_, _, _, _, err = env.repoSvc.List(ctx, env.bob, env.projectID, 1, 20, "", "")
	assertBizCode(t, err, apperrors.CodeForbidden)
	_, err = env.repoSvc.Get(ctx, env.bob, created.ID)
	assertBizCode(t, err, apperrors.CodeForbidden)
	_, err = env.repoSvc.Create(ctx, env.bob, env.projectID, rpmInput())
	assertBizCode(t, err, apperrors.CodeForbidden)

	// 成员可读不可写
	if _, err := env.projectSvc.AddMember(ctx, env.alice, env.projectID, env.bob.ID, model.ProjectRoleMember); err != nil {
		t.Fatalf("add bob: %v", err)
	}
	if _, err := env.repoSvc.Get(ctx, env.bob, created.ID); err != nil {
		t.Fatalf("bob get: %v", err)
	}
	_, err = env.repoSvc.Create(ctx, env.bob, env.projectID, rpmInput())
	assertBizCode(t, err, apperrors.CodeForbidden)

	// 新建 deb 仓库并过滤
	deb := CreateInput{Name: "trixie main", PackageFormat: model.PackageFormatDEB, Arch: "amd64", MirrorPath: "/repo/debian/trixie"}
	if _, err := env.repoSvc.Create(ctx, env.alice, env.projectID, deb); err != nil {
		t.Fatalf("create deb repository: %v", err)
	}
	views, total, _, _, err = env.repoSvc.List(ctx, env.alice, env.projectID, 1, 20, model.PackageFormatDEB, "")
	if err != nil || total != 1 || views[0].PackageFormat != model.PackageFormatDEB {
		t.Fatalf("deb list = %+v total %d err %v", views, total, err)
	}

	// 更新状态与描述
	updated, err := env.repoSvc.Update(ctx, env.alice, created.ID, "el9 基础软件 v2", "新描述", model.RepositoryStatusDisabled)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Name != "el9 基础软件 v2" || updated.Description != "新描述" || updated.Status != model.RepositoryStatusDisabled {
		t.Fatalf("unexpected updated repository: %+v", updated)
	}
	_, err = env.repoSvc.Update(ctx, env.alice, created.ID, "", "", "gone")
	assertBizCode(t, err, apperrors.CodeBadRequest)

	// 上游源
	source, err := env.repoSvc.CreateSource(ctx, env.alice, created.ID, "阿里云 el9", "https://mirrors.aliyun.com/centos-stream/9-stream/BaseOS/x86_64/os/")
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	if source.URL == "" || !source.Enabled {
		t.Fatalf("unexpected source: %+v", source)
	}
	_, err = env.repoSvc.CreateSource(ctx, env.alice, created.ID, "bad", "ftp://example.com/repo")
	assertBizCode(t, err, apperrors.CodeBadRequest)
	sources, err := env.repoSvc.ListSources(ctx, env.bob, created.ID)
	if err != nil || len(sources) != 1 {
		t.Fatalf("sources = %+v err %v", sources, err)
	}
	got, err := env.repoSvc.Get(ctx, env.alice, created.ID)
	if err != nil || got.SourceCount != 1 {
		t.Fatalf("source count = %+v err %v", got, err)
	}
}

func TestRepositoryNotFoundAndSuperAdmin(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	_, err := env.repoSvc.Get(ctx, env.alice, 99999)
	assertBizCode(t, err, apperrors.CodeNotFound)
	_, err = env.repoSvc.Create(ctx, env.alice, 99999, rpmInput())
	assertBizCode(t, err, apperrors.CodeNotFound)

	// 超级管理员可在任何项目建仓并查看
	created, err := env.repoSvc.Create(ctx, env.admin, env.projectID, CreateInput{
		Name: "超管仓库", PackageFormat: model.PackageFormatRPM, Arch: "aarch64", MirrorPath: "/repo/el9/aarch64",
	})
	if err != nil {
		t.Fatalf("admin create: %v", err)
	}
	if _, err := env.repoSvc.Get(ctx, env.admin, created.ID); err != nil {
		t.Fatalf("admin get: %v", err)
	}
	_, total, _, _, err := env.repoSvc.List(ctx, env.admin, env.projectID, 1, 20, "", "")
	if err != nil || total != 1 {
		t.Fatalf("admin list total = %d err %v", total, err)
	}

	_, err = ParseRepositoryID("abc")
	assertBizCode(t, err, apperrors.CodeBadRequest)
	if id, err := ParseRepositoryID(" 7 "); err != nil || id != 7 {
		t.Fatalf("ParseRepositoryID(7) = %d, %v", id, err)
	}
}

func TestTriggerCheckAndTasks(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	okServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer okServer.Close()
	failServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failServer.Close()

	repo, err := env.repoSvc.Create(ctx, env.alice, env.projectID, rpmInput())
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}

	// 没有启用源：检查成功但摘要说明原因
	task, err := env.repoSvc.TriggerCheck(ctx, env.alice, repo.ID)
	if err != nil {
		t.Fatalf("trigger check (no sources): %v", err)
	}
	if task.Status != model.TaskStatusSuccess || task.Total != 0 || task.Summary != "no enabled sources" {
		t.Fatalf("unexpected empty-source task: %+v", task)
	}

	// 一个可达 + 一个 503：部分失败
	if _, err := env.repoSvc.CreateSource(ctx, env.alice, repo.ID, "good", okServer.URL+"/repo"); err != nil {
		t.Fatalf("create good source: %v", err)
	}
	if _, err := env.repoSvc.CreateSource(ctx, env.alice, repo.ID, "bad", failServer.URL+"/repo"); err != nil {
		t.Fatalf("create bad source: %v", err)
	}
	task, err = env.repoSvc.TriggerCheck(ctx, env.alice, repo.ID)
	if err != nil {
		t.Fatalf("trigger check: %v", err)
	}
	if task.Status != model.TaskStatusPartial || task.Total != 2 || task.Succeeded != 1 || task.Failed != 1 {
		t.Fatalf("unexpected partial task: %+v", task)
	}

	// 任务列表（成员可读，非成员 403）
	if _, err := env.projectSvc.AddMember(ctx, env.alice, env.projectID, env.bob.ID, model.ProjectRoleMember); err != nil {
		t.Fatalf("add bob: %v", err)
	}
	views, total, page, pageSize, err := env.repoSvc.ListTasks(ctx, env.bob, repo.ID, 0, 0)
	if err != nil || total != 2 || len(views) != 2 || page != 1 || pageSize != defaultPageSize {
		t.Fatalf("list tasks = %d total %d page %d size %d err %v", len(views), total, page, pageSize, err)
	}
	if views[0].ID < views[1].ID {
		t.Fatalf("tasks should be newest first: %d, %d", views[0].ID, views[1].ID)
	}
	_, err = env.repoSvc.TriggerCheck(ctx, env.bob, repo.ID)
	assertBizCode(t, err, apperrors.CodeForbidden)

	// detail 中应包含每个源的结果
	var stored model.RepositoryTask
	if err := db.GetDB().First(&stored, task.ID).Error; err != nil {
		t.Fatalf("load stored task: %v", err)
	}
	if !strings.Contains(stored.Detail, okServer.URL) || !strings.Contains(stored.Detail, "failed") {
		t.Fatalf("task detail missing source results: %s", stored.Detail)
	}

	// 全部可达：成功
	repo2, err := env.repoSvc.Create(ctx, env.alice, env.projectID, CreateInput{
		Name: "only-good", PackageFormat: model.PackageFormatDEB, Arch: "amd64", MirrorPath: "/repo/deb/only-good",
	})
	if err != nil {
		t.Fatalf("create repo2: %v", err)
	}
	if _, err := env.repoSvc.CreateSource(ctx, env.alice, repo2.ID, "good", okServer.URL+"/repo2"); err != nil {
		t.Fatalf("create source repo2: %v", err)
	}
	task, err = env.repoSvc.TriggerCheck(ctx, env.alice, repo2.ID)
	if err != nil || task.Status != model.TaskStatusSuccess || task.Succeeded != 1 {
		t.Fatalf("unexpected success task: %+v err %v", task, err)
	}
}

func TestTriggerSyncAndListPackages(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	bashPayload := []byte("bash-rpm-payload")
	zstdPayload := []byte("zstd-rpm-payload")
	bashSum := sha256.Sum256(bashPayload)
	zstdSum := sha256.Sum256(zstdPayload)
	bashSHA := hex.EncodeToString(bashSum[:])
	zstdSHA := hex.EncodeToString(zstdSum[:])

	primary := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<metadata xmlns="http://linux.duke.edu/metadata/common" packages="2">
  <package type="rpm">
    <name>bash</name><arch>x86_64</arch>
    <version epoch="0" ver="5.1.8" rel="6.el9"/>
    <checksum type="sha256" pkgid="YES">%s</checksum>
    <summary>Bourne Again Shell</summary>
    <size package="%d"/>
    <location href="Packages/bash-5.1.8-6.el9.x86_64.rpm"/>
  </package>
  <package type="rpm">
    <name>zstd</name><arch>aarch64</arch>
    <version epoch="0" ver="1.5.5" rel="1.el9"/>
    <checksum type="sha256">%s</checksum>
    <summary>Zstandard</summary>
    <size package="%d"/>
    <location href="Packages/zstd-1.5.5-1.el9.aarch64.rpm"/>
  </package>
</metadata>`, bashSHA, len(bashPayload), zstdSHA, len(zstdPayload))
	var gz bytes.Buffer
	writer := gzip.NewWriter(&gz)
	if _, err := writer.Write([]byte(primary)); err != nil {
		t.Fatalf("gzip primary: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	repomd := `<?xml version="1.0"?><repomd xmlns="http://linux.duke.edu/metadata/repo"><data type="primary"><location href="repodata/primary.xml.gz"/></data></repomd>`

	mux := http.NewServeMux()
	mux.HandleFunc("/repo/repodata/repomd.xml", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(repomd))
	})
	mux.HandleFunc("/repo/repodata/primary.xml.gz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(gz.Bytes())
	})
	mux.HandleFunc("/repo/Packages/bash-5.1.8-6.el9.x86_64.rpm", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bashPayload)
	})
	mux.HandleFunc("/repo/Packages/zstd-1.5.5-1.el9.aarch64.rpm", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(zstdPayload)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	repo, err := env.repoSvc.Create(ctx, env.alice, env.projectID, rpmInput())
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	if _, err := env.repoSvc.CreateSource(ctx, env.alice, repo.ID, "local-repo", srv.URL+"/repo"); err != nil {
		t.Fatalf("create source: %v", err)
	}

	task, err := env.repoSvc.TriggerSync(ctx, env.alice, repo.ID)
	if err != nil {
		t.Fatalf("trigger sync: %v", err)
	}
	if task.Type != model.TaskTypeRepositorySync || task.Status != model.TaskStatusSuccess ||
		task.Succeeded != 1 || task.Total != 1 || !strings.Contains(task.Summary, "2 packages") {
		t.Fatalf("unexpected sync task: %+v", task)
	}

	pkgs, total, page, pageSize, err := env.repoSvc.ListPackages(ctx, env.alice, repo.ID, 0, 0, "")
	if err != nil || total != 2 || len(pkgs) != 2 || page != 1 || pageSize != defaultPageSize {
		t.Fatalf("list packages = %d total %d page %d size %d err %v", len(pkgs), total, page, pageSize, err)
	}
	pkgs, total, _, _, err = env.repoSvc.ListPackages(ctx, env.alice, repo.ID, 1, 20, "zstd")
	if err != nil || total != 1 || pkgs[0].Arch != "aarch64" || pkgs[0].Checksum != zstdSHA {
		t.Fatalf("keyword packages = %+v total %d err %v", pkgs, total, err)
	}

	// 包体已镜像到发布目录，元数据已保留
	var stored model.RepositoryPackage
	if err := db.GetDB().Where("repository_id = ? AND name = ?", repo.ID, "bash").First(&stored).Error; err != nil {
		t.Fatalf("load stored package: %v", err)
	}
	if stored.MetadataPath == "" {
		t.Fatal("preserved metadata path is empty")
	}
	if _, err := os.Stat(stored.MetadataPath); err != nil {
		t.Fatalf("metadata file missing: %v", err)
	}
	payloadPath, err := env.repoSvc.store.PackagePath(repo.ID, stored.Location)
	if err != nil {
		t.Fatalf("resolve payload path: %v", err)
	}
	if data, err := os.ReadFile(payloadPath); err != nil || !bytes.Equal(data, bashPayload) {
		t.Fatalf("payload not mirrored: %v", err)
	}

	// 非成员不可读包索引；成员可读不可同步
	if _, err := env.projectSvc.AddMember(ctx, env.alice, env.projectID, env.bob.ID, model.ProjectRoleMember); err != nil {
		t.Fatalf("add bob: %v", err)
	}
	if _, _, _, _, err := env.repoSvc.ListPackages(ctx, env.bob, repo.ID, 1, 20, ""); err != nil {
		t.Fatalf("bob list packages: %v", err)
	}
	_, err = env.repoSvc.TriggerSync(ctx, env.bob, repo.ID)
	assertBizCode(t, err, apperrors.CodeForbidden)

	// primary 不是 gzip：任务失败
	muxNoGz := http.NewServeMux()
	muxNoGz.HandleFunc("/repo/repodata/repomd.xml", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<?xml version="1.0"?><repomd><data type="primary"><location href="repodata/primary.xml"/></data></repomd>`))
	})
	srvNoGz := httptest.NewServer(muxNoGz)
	defer srvNoGz.Close()
	repo2, err := env.repoSvc.Create(ctx, env.alice, env.projectID, CreateInput{
		Name: "no-gz", PackageFormat: model.PackageFormatRPM, Arch: "x86_64", MirrorPath: "/repo/no-gz",
	})
	if err != nil {
		t.Fatalf("create repo2: %v", err)
	}
	if _, err := env.repoSvc.CreateSource(ctx, env.alice, repo2.ID, "no-gz", srvNoGz.URL+"/repo"); err != nil {
		t.Fatalf("create source repo2: %v", err)
	}
	task, err = env.repoSvc.TriggerSync(ctx, env.alice, repo2.ID)
	if err != nil {
		t.Fatalf("trigger sync no-gz: %v", err)
	}
	if task.Status != model.TaskStatusFailed || task.Failed != 1 {
		t.Fatalf("unexpected no-gz task: %+v", task)
	}
}

func TestTriggerSyncDEB(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	bashPayload := []byte("bash-deb-payload")
	zstdPayload := []byte("zstd-deb-payload")
	bashSum := sha256.Sum256(bashPayload)
	zstdSum := sha256.Sum256(zstdPayload)
	bashSHA := hex.EncodeToString(bashSum[:])
	zstdSHA := hex.EncodeToString(zstdSum[:])

	release := "Suite: trixie\nCodename: trixie\nComponents: main\nArchitectures: amd64 arm64\n"
	packages := fmt.Sprintf(`Package: bash
Version: 5.2.15-2
Architecture: amd64
Filename: pool/main/b/bash/bash_5.2.15-2_amd64.deb
Size: %d
SHA256: %s
Description: GNU Bourne Again SHell
 continuation line

Package: zstd
Version: 1.5.5+dfsg2-2
Architecture: amd64
Filename: pool/main/z/zstd/zstd_1.5.5+dfsg2-2_amd64.deb
Size: %d
SHA256: %s
Description: fast compression
`, len(bashPayload), bashSHA, len(zstdPayload), zstdSHA)
	var gz bytes.Buffer
	writer := gzip.NewWriter(&gz)
	if _, err := writer.Write([]byte(packages)); err != nil {
		t.Fatalf("gzip packages: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/dists/trixie/Release", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(release))
	})
	mux.HandleFunc("/dists/trixie/main/binary-amd64/Packages.gz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(gz.Bytes())
	})
	mux.HandleFunc("/pool/main/b/bash/bash_5.2.15-2_amd64.deb", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bashPayload)
	})
	mux.HandleFunc("/pool/main/z/zstd/zstd_1.5.5+dfsg2-2_amd64.deb", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(zstdPayload)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	repo, err := env.repoSvc.Create(ctx, env.alice, env.projectID, CreateInput{
		Name: "trixie main", PackageFormat: model.PackageFormatDEB, Arch: "amd64", MirrorPath: "/repo/debian/trixie",
	})
	if err != nil {
		t.Fatalf("create deb repo: %v", err)
	}
	if _, err := env.repoSvc.CreateSource(ctx, env.alice, repo.ID, "tuna", srv.URL+"/dists/trixie"); err != nil {
		t.Fatalf("create source: %v", err)
	}

	task, err := env.repoSvc.TriggerSync(ctx, env.alice, repo.ID)
	if err != nil {
		t.Fatalf("trigger sync deb: %v", err)
	}
	if task.Status != model.TaskStatusSuccess || !strings.Contains(task.Summary, "2 packages") {
		t.Fatalf("unexpected deb sync task: %+v", task)
	}

	pkgs, total, _, _, err := env.repoSvc.ListPackages(ctx, env.alice, repo.ID, 1, 20, "zstd")
	if err != nil || total != 1 || len(pkgs) != 1 {
		t.Fatalf("deb packages = %+v total %d err %v", pkgs, total, err)
	}
	if pkgs[0].Checksum != zstdSHA || pkgs[0].Version != "1.5.5+dfsg2-2" || pkgs[0].Location != "pool/main/z/zstd/zstd_1.5.5+dfsg2-2_amd64.deb" {
		t.Fatalf("unexpected deb package: %+v", pkgs[0])
	}
	if !strings.Contains(pkgs[0].Summary, "fast compression") {
		t.Fatalf("unexpected deb summary: %q", pkgs[0].Summary)
	}

	// 架构不在 Release Architectures 中：同步失败
	badRepo, err := env.repoSvc.Create(ctx, env.alice, env.projectID, CreateInput{
		Name: "riscv", PackageFormat: model.PackageFormatDEB, Arch: "riscv64", MirrorPath: "/repo/debian/riscv",
	})
	if err != nil {
		t.Fatalf("create riscv repo: %v", err)
	}
	if _, err := env.repoSvc.CreateSource(ctx, env.alice, badRepo.ID, "tuna", srv.URL+"/dists/trixie"); err != nil {
		t.Fatalf("create riscv source: %v", err)
	}
	task, err = env.repoSvc.TriggerSync(ctx, env.alice, badRepo.ID)
	if err != nil {
		t.Fatalf("trigger sync riscv: %v", err)
	}
	if task.Status != model.TaskStatusFailed || task.Failed != 1 {
		t.Fatalf("unexpected riscv task: %+v", task)
	}
}

// wrapDBError(nil) 必须返回 nil；否则成功路径会被误报为 database error。
func TestWrapDBErrorNil(t *testing.T) {
	if err := wrapDBError(nil); err != nil {
		t.Fatalf("wrapDBError(nil) = %v", err)
	}
}

func TestRepositoryLegacySpecFields(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	in := rpmInput()
	in.MirrorPath = "/legacy/repo"
	in.SystemProduct = "opencloudos"
	in.ProductVersion = "9"
	in.RepoType = "private"
	in.GPGPolicy = "enforce"
	in.SyncMode = "append"
	in.BandwidthLimitBytes = 1048576
	in.MaxParallelDownloads = 4
	in.MetadataSigningKeyRef = "key-a"
	in.PrimaryStorageNodeID = "node-legacy-a"
	allowUpload := false
	in.AllowUpload = &allowUpload
	created, err := env.repoSvc.Create(ctx, env.alice, env.projectID, in)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.SystemProduct != "opencloudos" || created.ProductVersion != "9" ||
		created.RepoType != "private" || created.GPGPolicy != "enforce" ||
		created.SyncMode != "append" || created.BandwidthLimitBytes != 1048576 ||
		created.MaxParallelDownloads != 4 || created.MetadataSigningKeyRef != "key-a" ||
		created.AllowUpload || created.PrimaryStorageNodeID != "node-legacy-a" {
		t.Fatalf("legacy fields not persisted: %+v", created)
	}
	updated, err := env.repoSvc.UpdateFull(ctx, env.alice, created.ID, UpdateInput{
		Name: created.Name, Description: "new", Status: model.RepositoryStatusEnabled,
		SystemProduct: "opencloudos", ProductVersion: "10", RepoType: "update",
		GPGPolicy: "audit", SyncMode: "mirror", BandwidthLimitBytes: 2048,
		MaxParallelDownloads: 2, MetadataSigningKeyRef: "key-b",
		AllowUpload: &[]bool{true}[0], PrimaryStorageNodeID: "node-legacy-b",
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.ProductVersion != "10" || updated.RepoType != "update" || updated.GPGPolicy != "audit" ||
		updated.SyncMode != "mirror" || updated.BandwidthLimitBytes != 2048 ||
		updated.MaxParallelDownloads != 2 || updated.MetadataSigningKeyRef != "key-b" ||
		!updated.AllowUpload || updated.PrimaryStorageNodeID != "node-legacy-b" {
		t.Fatalf("legacy fields not updated: %+v", updated)
	}
}
