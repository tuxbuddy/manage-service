package project

import (
	"testing"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestProjectDirectorySeparatesServiceAccountsFromPeople(t *testing.T) {
	env := newTestEnv(t)
	p, err := env.proj.Create(env.ctx, env.alice, "值班", "oncall", "person-owned")
	if err != nil {
		t.Fatal(err)
	}
	other, err := env.proj.Create(env.ctx, env.bob, "研发", "dev", "another owner")
	if err != nil {
		t.Fatal(err)
	}

	for _, scope := range []string{authsvc.ScopeRead, authsvc.ScopeWrite, "read,write"} {
		t.Run(scope, func(t *testing.T) {
			sa := &model.ServiceAccount{ID: env.alice.ID, Name: "ci", Scopes: scope}
			ctx := authsvc.WithServiceAccount(env.ctx, sa)
			actor, _ := authsvc.ServiceAccountPrincipal(sa)
			views, total, page, size, err := env.proj.List(ctx, actor, 1, 7, "值班")
			if err != nil || views == nil || len(views) != 0 || total != 0 || page != 1 || size != 7 {
				t.Fatalf("directory = %v %d %d %d %v", views, total, page, size, err)
			}
			for _, id := range []uint64{p.ID, other.ID} {
				_, err = env.proj.Get(ctx, actor, id)
				assertBizCode(t, err, apperrors.CodeForbidden)
				_, err = env.proj.AccessRole(ctx, actor, id)
				assertBizCode(t, err, apperrors.CodeForbidden)
				assertBizCode(t, env.proj.RequireAdmin(ctx, actor, id), apperrors.CodeForbidden)
			}
		})
	}
	t.Run("bound-directory", func(t *testing.T) {
		sa := &model.ServiceAccount{ID: env.alice.ID, Name: "inventory", Scopes: authsvc.ScopeReadAgents, ProjectID: other.ID}
		ctx := authsvc.WithServiceAccount(env.ctx, sa)
		actor, _ := authsvc.ServiceAccountPrincipal(sa)
		views, total, _, _, err := env.proj.List(ctx, actor, 1, 7, "")
		if err != nil || len(views) != 1 || total != 1 || *views[0] != (View{ID: other.ID, Name: other.Name}) {
			t.Fatalf("bound directory = %v %d %v", views, total, err)
		}
		_, err = env.proj.Get(ctx, actor, p.ID)
		assertBizCode(t, err, apperrors.CodeForbidden)
		_, err = env.proj.AccessRole(ctx, actor, other.ID)
		assertBizCode(t, err, apperrors.CodeForbidden)
	})
	t.Run("administrator", func(t *testing.T) {
		sa := &model.ServiceAccount{ID: env.alice.ID, Name: "maintenance", Scopes: authsvc.ScopeAdmin}
		ctx := authsvc.WithServiceAccount(env.ctx, sa)
		actor, _ := authsvc.ServiceAccountPrincipal(sa)
		views, total, _, _, err := env.proj.List(ctx, actor, 1, 7, "")
		if err != nil || len(views) != 2 || total != 2 {
			t.Fatalf("admin directory = %v %d %v", views, total, err)
		}
		for _, v := range views {
			if v.MyRole != GlobalRole {
				t.Fatalf("admin role = %q", v.MyRole)
			}
			if err := env.proj.RequireAdmin(ctx, actor, v.ID); err != nil {
				t.Fatal(err)
			}
		}
	})
	t.Run("person", func(t *testing.T) {
		views, total, _, _, err := env.proj.List(env.ctx, env.alice, 1, 7, "")
		if err != nil || len(views) != 1 || total != 1 || views[0].ID != p.ID || views[0].MyRole != model.ProjectRoleAdmin {
			t.Fatalf("personal directory = %v %d %v", views, total, err)
		}
	})
}
