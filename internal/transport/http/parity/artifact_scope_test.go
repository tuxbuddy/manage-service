// artifact_scope_test.go issue #75 handler 层：列表 / 详情 / 直连下载的
// 跨部门数据范围——项目 A 的物料不得出现在项目 B 的列表里，跨项目下载 403。
package parity

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/protocol/consts"

	mw "github.com/oekit/middleware"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/app/services"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
)

type artifactScopeEnv struct {
	h        *server.Hertz
	deptA    uint64
	artA     uint64
	tokenBob string
	tokenAdm string
}

// newArtifactScopeEnv 内存库 + 两个部门（bob 只在 B）+ 部门 A 的一件物料 +
// 与生产同栈的鉴权引擎（RequireAuth → RegisterArtifact）。
func newArtifactScopeEnv(t *testing.T) *artifactScopeEnv {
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
		Auth: conf.AuthConfig{JWTSecret: "artifact-scope-test", TokenTTLHours: 1,
			AdminInitialPassword: "admin-test-pass"},
		Artifact: conf.ArtifactConfig{Root: t.TempDir(), MaxBytes: 1 << 20,
			ChunkBytes: 1 << 16, RetentionHours: 168, UploadGraceHours: 24},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })
	authsvc.ResetDefaultForTest()
	t.Cleanup(authsvc.ResetDefaultForTest)

	ctx := context.Background()
	auth := authsvc.NewService()
	if _, err := auth.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	users := dao.NewUserRepository()
	admin, err := users.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	if _, err := auth.CreateUser(ctx, admin, authsvc.CreateUserInput{
		Username: "bob", Password: "bob-pass", DisplayName: "bob",
	}); err != nil {
		t.Fatalf("create bob: %v", err)
	}
	bob, err := users.GetByUsername(ctx, "bob")
	if err != nil {
		t.Fatalf("load bob: %v", err)
	}

	projects := dao.NewProjectRepository()
	deptA := &model.Project{Name: "dept-a", OwnerID: admin.ID}
	deptB := &model.Project{Name: "dept-b", OwnerID: admin.ID}
	if err := projects.CreateWithMember(ctx, deptA, &model.ProjectMember{
		UserID: admin.ID, Role: model.ProjectRoleAdmin,
	}); err != nil {
		t.Fatalf("create dept-a: %v", err)
	}
	if err := projects.CreateWithMember(ctx, deptB, &model.ProjectMember{
		UserID: bob.ID, Role: model.ProjectRoleMember,
	}); err != nil {
		t.Fatalf("create dept-b: %v", err)
	}

	services.Init()
	payload := "dept-a-payload"
	artA, err := services.Get().Artifact.Save(ctx, admin, deptA.ID,
		"dept-a-pkg", "a.bin", "application/octet-stream",
		strings.NewReader(payload), int64(len(payload)))
	if err != nil {
		t.Fatalf("save artifact: %v", err)
	}

	_, tokenBob, err := auth.Login(ctx, "bob", "bob-pass")
	if err != nil {
		t.Fatalf("login bob: %v", err)
	}
	_, tokenAdm, err := auth.Login(ctx, "admin", "admin-test-pass")
	if err != nil {
		t.Fatalf("login admin: %v", err)
	}

	h := server.New(server.WithHandleMethodNotAllowed(true))
	h.Use(mw.MinimalMiddleware()...)
	h.Use(authmw.RequireAuth(auth, nil))
	RegisterArtifact(h)
	authmw.RegisterFallbackHandlers(h)

	return &artifactScopeEnv{
		h: h, deptA: deptA.ID, artA: artA.ID,
		tokenBob: tokenBob, tokenAdm: tokenAdm,
	}
}

// artEnvelope 错误信封（只取断言需要的字段）。
type artEnvelope struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func doArt(t *testing.T, env *artifactScopeEnv, method, path, token string) (int, []byte) {
	t.Helper()
	w := ut.PerformRequest(env.h.Engine, method, path, nil,
		ut.Header{Key: "Authorization", Value: "Bearer " + token})
	return w.Result().StatusCode(), w.Result().Body()
}

func decodeArtEnvelope(t *testing.T, body []byte) artEnvelope {
	t.Helper()
	var env artEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("非 JSON 信封: %v body=%s", err, body)
	}
	return env
}

// TestArtifactScopeHTTP 跨部门 HTTP 语义（issue #75 期望 1/2/3）。
func TestArtifactScopeHTTP(t *testing.T) {
	env := newArtifactScopeEnv(t)
	artPath := "/api/v1/artifacts/" + strconv.FormatUint(env.artA, 10)
	downloadPath := artPath + "/download"

	// 1) bob（部门 B）列表：不得出现部门 A 的物料。
	status, body := doArt(t, env, "GET", "/api/v1/artifacts?page=1&page_size=50", env.tokenBob)
	if status != consts.StatusOK {
		t.Fatalf("bob list status = %d (body=%s)", status, body)
	}
	var listResp struct {
		Data struct {
			List []struct {
				Id uint64 `json:"id"`
			} `json:"list"`
			Total int64 `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &listResp); err != nil {
		t.Fatalf("parse list: %v body=%s", err, body)
	}
	if listResp.Data.Total != 0 {
		t.Fatalf("bob must see empty list, got total=%d body=%s", listResp.Data.Total, body)
	}

	// 2) bob 显式 project_id=A：403 no permission for project。
	status, body = doArt(t, env, "GET",
		"/api/v1/artifacts?project_id="+strconv.FormatUint(env.deptA, 10), env.tokenBob)
	if status != consts.StatusForbidden {
		t.Fatalf("bob project list status = %d, want 403 (body=%s)", status, body)
	}
	if e := decodeArtEnvelope(t, body); e.Code != apperrors.CodeForbidden {
		t.Fatalf("bob project list code = %d, want 1003", e.Code)
	}

	// 3) 跨项目详情 / 直连下载：404 不泄露存在性（id 自增可遍历，
	//    issue #79 期望 2；过滤了列表也挡不住直连）。
	for _, tc := range []struct{ name, path string }{
		{"detail", artPath},
		{"download", downloadPath},
	} {
		status, body = doArt(t, env, "GET", tc.path, env.tokenBob)
		if status != consts.StatusNotFound {
			t.Fatalf("bob %s status = %d, want 404 (body=%s)", tc.name, status, body)
		}
		if e := decodeArtEnvelope(t, body); e.Code != apperrors.CodeNotFound {
			t.Fatalf("bob %s code = %d, want 1004", tc.name, e.Code)
		}
	}

	// 4) 部门成员（admin 在 A）：详情 200、下载 200 且带附件头。
	status, _ = doArt(t, env, "GET", artPath, env.tokenAdm)
	if status != consts.StatusOK {
		t.Fatalf("admin detail status = %d, want 200", status)
	}
	w := ut.PerformRequest(env.h.Engine, "GET", downloadPath, nil,
		ut.Header{Key: "Authorization", Value: "Bearer " + env.tokenAdm})
	if w.Result().StatusCode() != consts.StatusOK {
		t.Fatalf("admin download status = %d, want 200", w.Result().StatusCode())
	}
	if cd := string(w.Result().Header.Peek("Content-Disposition")); cd == "" {
		t.Fatal("admin download missing Content-Disposition")
	}

	// 5) 上传三件套 init 写权限（issue #79 期望 1 / 判据 1）：
	//    普通用户无 project_id（复现第 1 步）→ 403；指定他人项目 → 403；
	//    项目管理员（超管代）→ 200。
	beginBody := `{"filename":"pwn.sh","size":24}`
	begin := func(token, body string) (int, []byte) {
		t.Helper()
		w := ut.PerformRequest(env.h.Engine, "POST", "/api/v1/artifacts/uploads",
			&ut.Body{Body: strings.NewReader(body), Len: len(body)},
			ut.Header{Key: "Authorization", Value: "Bearer " + token},
			ut.Header{Key: "Content-Type", Value: "application/json"})
		return w.Result().StatusCode(), w.Result().Body()
	}
	status, body = begin(env.tokenBob, beginBody)
	if status != consts.StatusForbidden {
		t.Fatalf("global upload by normal user status = %d, want 403 (body=%s)", status, body)
	}
	if e := decodeArtEnvelope(t, body); e.Code != apperrors.CodeForbidden {
		t.Fatalf("global upload code = %d, want 1003", e.Code)
	}
	status, body = begin(env.tokenBob, `{"filename":"pwn.sh","size":24,"project_id":`+strconv.FormatUint(env.deptA, 10)+`}`)
	if status != consts.StatusForbidden {
		t.Fatalf("non-member init status = %d, want 403 (body=%s)", status, body)
	}
	status, body = begin(env.tokenAdm, `{"filename":"ok.sh","size":24,"project_id":`+strconv.FormatUint(env.deptA, 10)+`}`)
	if status != consts.StatusOK {
		t.Fatalf("admin init status = %d, want 200 (body=%s)", status, body)
	}
}
