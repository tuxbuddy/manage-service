package resource

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestResourceMembershipLifecycle(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()
	ingestK8sReport(t, agent.ID, sampleK8sReport())
	user := &model.User{Username: "reader", PasswordHash: "x", Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, user); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s", r.Method)
		}
		_, _ = fmt.Fprintf(w, `{"items":[{"id":"shared","project_id":0},{"id":"assigned","project_id":%d},{"id":"orphan"},{"id":"unknown","project_id":null},{"id":"outside","project_id":50000}]}`, project.ID)
	}))
	defer srv.Close()
	svc.registry = NewRegistry()
	for _, p := range []Provider{NewAgentsProvider(), NewK8sProvider(), NewCMDBProvider(srv.URL, "", time.Second)} {
		svc.registry.MustRegister(p)
	}
	// The aggregate checks rows again even if a provider returns out-of-scope results.
	svc.registry.MustRegister(&fakeProvider{name: "extra", source: "extra", kinds: []string{KindLinuxHost}, rows: []*Resource{{ID: "other", Kind: KindLinuxHost, ProjectID: 50000}}})
	check := func(who *model.User, member bool) {
		t.Helper()
		count := 1
		if member {
			count = 6
		}
		rows, total, _, _, err := svc.ListResources(ctx, who, 1, 50, "", "")
		if err != nil || len(rows) != count || total != int64(count) {
			t.Fatalf("user %d: got %d/%d, expected %d, %v", who.ID, len(rows), total, count, err)
		}
		for _, row := range rows {
			if row.ID != "cmdb-shared" && (!member || row.ProjectID != project.ID) {
				t.Fatalf("unexpected item %s for %d", row.ID, who.ID)
			}
		}
		for _, id := range []string{"cmdb-shared", agent.AgentUUID, "node-uid-9", "cmdb-assigned", "cmdb-unknown", "cmdb-orphan", "cmdb-outside", "other"} {
			got, err := svc.Resolve(ctx, who, id)
			want := id == "cmdb-shared" || (member && (id == agent.AgentUUID || id == "node-uid-9" || id == "cmdb-assigned"))
			if want {
				if err != nil || got == nil || got.ID != id {
					t.Fatalf("resolve %s: %v %v", id, got, err)
				}
			} else if got != nil || apperrors.GetErrorCode(err) != apperrors.CodeNotFound {
				t.Fatalf("expected not found %s: %v %v", id, got, err)
			}
		}
	}
	check(admin, true)
	check(user, false)
	repo := dao.NewProjectRepository()
	if err := repo.AddMember(ctx, &model.ProjectMember{ProjectID: project.ID, UserID: user.ID, Role: model.ProjectRoleMember}); err != nil {
		t.Fatal(err)
	}
	check(user, true)
	if n, err := repo.RemoveMember(ctx, project.ID, user.ID); err != nil || n != 1 {
		t.Fatalf("remove: %d %v", n, err)
	}
	check(user, false)
	if _, err := svc.Resolve(ctx, nil, "cmdb-shared"); apperrors.GetErrorCode(err) != apperrors.CodeUnauthorized {
		t.Fatalf("unauthenticated request: %v", err)
	}
}

func TestExplicitEmptyProviderScope(t *testing.T) {
	_, _, _, agent := setup(t)
	ctx := context.Background()
	ingestK8sReport(t, agent.ID, sampleK8sReport())
	for _, tc := range []struct {
		provider Provider
		id       string
	}{{NewAgentsProvider(), agent.AgentUUID}, {NewK8sProvider(), "node-uid-9"}} {
		empty := Scope{ProjectIDs: []uint64{}}
		if rows, err := tc.provider.List(ctx, empty); err != nil || len(rows) != 0 {
			t.Fatalf("%s list empty: %d %v", tc.provider.Name(), len(rows), err)
		}
		if row, err := tc.provider.Get(ctx, empty, tc.id); err != nil || row != nil {
			t.Fatalf("%s get empty: %v %v", tc.provider.Name(), row, err)
		}
		if row, err := tc.provider.Get(ctx, Scope{}, tc.id); err != nil || row == nil {
			t.Fatalf("%s internal: %v %v", tc.provider.Name(), row, err)
		}
	}
}
