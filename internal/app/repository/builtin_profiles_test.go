package repository

import (
	"context"
	"encoding/json"
	"testing"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 内置上游模板是 CVE 修复面与多发行版软件源的公共底座：
// 种子必须幂等、列表必须带出 project 0 的内置行、内置行必须只读。
func TestSeedBuiltinUpstreamProfilesIdempotent(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	created, err := SeedBuiltinUpstreamProfiles(ctx)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if created != len(builtinUpstreamProfiles) {
		t.Fatalf("first seed created %d, want %d", created, len(builtinUpstreamProfiles))
	}
	again, err := SeedBuiltinUpstreamProfiles(ctx)
	if err != nil {
		t.Fatalf("re-seed: %v", err)
	}
	if again != 0 {
		t.Fatalf("second seed created %d, want 0", again)
	}

	// 每个内置模板的 supported_* 必须是合法 JSON 数组（前端直接消费，null 会炸）。
	rows, err := dao.NewUpstreamProfileRepository().List(ctx, env.projectID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	seenBuiltin := 0
	for _, row := range rows {
		if !row.Builtin {
			continue
		}
		seenBuiltin++
		if row.ProjectID != 0 {
			t.Fatalf("builtin profile %s project = %d, want 0", row.Name, row.ProjectID)
		}
		for key, raw := range map[string]string{
			"supported_versions":      row.SupportedVersions,
			"supported_architectures": row.SupportedArchitectures,
		} {
			var values []string
			if err := json.Unmarshal([]byte(raw), &values); err != nil {
				t.Fatalf("profile %s %s = %q: %v", row.Name, key, raw, err)
			}
		}
		if row.URLTemplate == "" {
			t.Fatalf("builtin profile %s has empty url_template", row.Name)
		}
		// deb 模板（Ubuntu/Debian）不使用 {architecture} 占位；rpm 模板必须带。
		hasArchToken := containsSubstring(row.URLTemplate, "{architecture}")
		if row.PackageFormat == model.PackageFormatDEB && hasArchToken {
			t.Fatalf("deb profile %s should not embed {architecture}", row.Name)
		}
		if row.PackageFormat == model.PackageFormatRPM && !hasArchToken {
			t.Fatalf("rpm profile %s missing {architecture}", row.Name)
		}
	}
	if seenBuiltin != len(builtinUpstreamProfiles) {
		t.Fatalf("list returned %d builtin rows, want %d", seenBuiltin, len(builtinUpstreamProfiles))
	}

	// 项目自有模板与内置模板共存：project 列表包含两者且内置在前。
	if _, err := env.repoSvc.CreateUpstreamProfile(ctx, env.alice, env.projectID, ProfileInput{
		Name: "项目自有源", SystemProduct: "OpenCloudOS", URLTemplate: "https://repo.example/{version}/os/",
		Enabled: true,
	}); err != nil {
		t.Fatalf("create project profile: %v", err)
	}
	rows, err = dao.NewUpstreamProfileRepository().List(ctx, env.projectID)
	if err != nil {
		t.Fatalf("list after create: %v", err)
	}
	if rows[0].ProjectID != 0 || !rows[0].Builtin {
		t.Fatalf("first row = project %d builtin %v, want builtin first", rows[0].ProjectID, rows[0].Builtin)
	}
	if rows[len(rows)-1].Name != "项目自有源" {
		t.Fatalf("last row = %s, want project profile last", rows[len(rows)-1].Name)
	}
}

func TestBuiltinProfileReadOnly(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	if _, err := SeedBuiltinUpstreamProfiles(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	repo := dao.NewUpstreamProfileRepository()
	builtin, err := repo.FindByProjectAndName(ctx, 0, builtinUpstreamProfiles[0].Name)
	if err != nil {
		t.Fatalf("find builtin: %v", err)
	}

	// 更新/删除内置模板必须被拒绝（明确 Forbidden，而不是 project 0 的 NotFound 噪音）。
	_, err = env.repoSvc.UpdateUpstreamProfile(ctx, env.alice, builtin.ID, ProfileInput{
		Name: builtin.Name, URLTemplate: "https://evil.example/{version}/", Enabled: true,
	})
	assertBizCode(t, err, apperrors.CodeForbidden)
	if err := env.repoSvc.DeleteUpstreamProfile(ctx, env.alice, builtin.ID); err == nil {
		t.Fatal("delete builtin profile should fail")
	}

	// 项目自有模板不受影响，supported_* 随输入持久化。
	profile, err := env.repoSvc.CreateUpstreamProfile(ctx, env.alice, env.projectID, ProfileInput{
		Name: "自有源", SystemProduct: "Rocky Linux", URLTemplate: "https://repo.example/{version}/BaseOS/{architecture}/os/",
		PackageFormat:     model.PackageFormatRPM,
		SupportedVersions: []string{"9"}, SupportedArchitectures: []string{"x86_64"},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("create profile: %v", err)
	}
	if profile.Builtin {
		t.Fatal("user-created profile must not be builtin")
	}
	updated, err := env.repoSvc.UpdateUpstreamProfile(ctx, env.alice, profile.ID, ProfileInput{
		Name: "自有源", URLTemplate: "https://repo2.example/{version}/os/",
		SupportedVersions: []string{"9", "10"}, Enabled: true,
	})
	if err != nil {
		t.Fatalf("update profile: %v", err)
	}
	var versions []string
	if err := json.Unmarshal([]byte(updated.SupportedVersions), &versions); err != nil {
		t.Fatalf("supported_versions = %q: %v", updated.SupportedVersions, err)
	}
	if len(versions) != 2 {
		t.Fatalf("supported_versions = %v, want 9/10", versions)
	}
}

// 预检的发行版族必须覆盖 agent inventory 实际会报的 rpm 系（rocky/almalinux/kylin）。
func TestPreviewPackageInstallFamilyCoverage(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	repo, err := env.repoSvc.Create(ctx, env.alice, env.projectID, rpmInput())
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	agents := dao.NewAgentRepository()
	makeAgent := func(name, family string) uint64 {
		agent := &model.Agent{AgentUUID: "uuid-" + name, ProjectID: env.projectID,
			Hostname: name, OSFamily: family, Status: model.AgentStatusAllowed}
		if err := agents.Create(ctx, agent); err != nil {
			t.Fatalf("create agent %s: %v", name, err)
		}
		return agent.ID
	}
	rockyID := makeAgent("rocky", "rocky")
	kylinID := makeAgent("kylin", "kylin")
	debID := makeAgent("deb", "ubuntu")

	preview, err := env.repoSvc.PreviewPackageInstall(ctx, env.alice, repo.ID,
		[]uint64{rockyID, kylinID}, []string{"curl"}, "install")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if !preview.Compatible || len(preview.Warnings) != 0 {
		t.Fatalf("rocky/kylin should be compatible, got warnings %v", preview.Warnings)
	}

	preview, err = env.repoSvc.PreviewPackageInstall(ctx, env.alice, repo.ID,
		[]uint64{debID}, []string{"curl"}, "install")
	if err != nil {
		t.Fatalf("preview deb: %v", err)
	}
	// 族不匹配只产警告不阻断（与既有行为一致），ubuntu 对 rpm 仓必须出提示。
	if len(preview.Warnings) == 0 {
		t.Fatal("ubuntu agent against rpm repo should warn")
	}
}

func containsSubstring(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
