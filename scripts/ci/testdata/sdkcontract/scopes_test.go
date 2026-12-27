package sdkcontract

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
	"github.com/tuxbuddy/manage-service/sdk/inventory"
)

func verifyScopes(t *testing.T, svc *auth.Service, admin *model.User, p *model.Project, a *model.Agent, readers []reader, keyFile, base string) {
	t.Helper()
	ctx := t.Context()
	other := &model.Project{Name: "isolated", OwnerID: admin.ID}
	must(t, dao.NewProjectRepository().Create(ctx, other))
	outside := &model.Agent{ProjectID: other.ID, AgentUUID: "isolated", Hostname: "isolated", Status: model.AgentStatusAllowed}
	must(t, dao.NewAgentRepository().Create(ctx, outside))
	must(t, dao.NewClusterRepository().Create(ctx, &model.Cluster{ID: a.ClusterID, ProjectID: p.ID, Name: "ci", Description: "hidden description", CreatedBy: admin.ID}))
	repo := &model.Repository{ProjectID: p.ID, Name: "public metadata", MirrorPath: "private-mirror", PackageFormat: model.PackageFormatDEB, Status: model.RepositoryStatusEnabled}
	must(t, dao.NewRepositoryRepository().Create(ctx, repo))
	foreign := &model.Repository{ProjectID: other.ID, Name: "other", MirrorPath: "other", PackageFormat: model.PackageFormatDEB, Status: model.RepositoryStatusEnabled}
	must(t, dao.NewRepositoryRepository().Create(ctx, foreign))
	must(t, dao.NewTaskRepository().Create(ctx, &model.RepositoryTask{RepositoryID: repo.ID, Type: model.TaskTypeRepositorySync, Status: model.TaskStatusPending, Summary: "private-text"}))
	now := time.Now()
	action := &model.CommandAction{ProjectID: p.ID, AgentID: a.ID, CommandID: 7, BatchID: "batch-scope", CommandLine: "private-body", CommandTitle: "private-title", Output: "private-output", ParamsJSON: "private-params", Status: model.CommandActionSuccess, CreatedAt: now.Add(-time.Second), FinishedAt: &now}
	external := &model.CommandAction{ProjectID: other.ID, AgentID: outside.ID, CommandID: 7, BatchID: "other", Status: model.CommandActionPending}
	must(t, dao.NewActionRepository().CreateBatch(ctx, []*model.CommandAction{action, external}))
	scopes := []string{auth.ScopeReadAgents, auth.ScopeReadRepositories, auth.ScopeCommandStatus}
	for _, scope := range scopes {
		t.Run(scope, func(t *testing.T) {
			middleware.ResetServiceAccountLimitersForTest()
			v, key, err := svc.CreateServiceAccount(ctx, admin, auth.CreateServiceAccountInput{Name: scope, Scopes: []string{scope}, ProjectID: p.ID})
			must(t, err)
			must(t, os.WriteFile(keyFile, []byte(key), 0600))
			// The same numeric user ID is an admin in another project.
			must(t, dao.NewProjectRepository().AddMember(ctx, &model.ProjectMember{ProjectID: other.ID, UserID: v.ID, Role: model.ProjectRoleAdmin}))
			check := func(err error, allow bool) {
				t.Helper()
				if allow {
					must(t, err)
					return
				}
				if !errors.Is(err, tuxbuddy.ErrForbidden) {
					t.Fatalf("wanted permission denial, got %v", err)
				}
			}
			id, otherID := int64(p.ID), int64(other.ID)
			for i, c := range readers {
				t.Logf("transport %d", i)
				_, err := c.GetAgent(ctx, id, int64(a.ID))
				check(err, scope == auth.ScopeReadAgents)
				_, err = c.GetAgent(ctx, otherID, int64(outside.ID))
				check(err, false)
				_, err = c.ListAgents(ctx, tuxbuddy.AgentQuery{ProjectID: otherID})
				check(err, false)
				page, err := c.ListAgents(ctx, tuxbuddy.AgentQuery{ProjectID: id, ClusterID: int64(a.ClusterID)})
				check(err, scope == auth.ScopeReadAgents)
				if err == nil && (page.Total != 1 || page.Items[0].ID != int64(a.ID)) {
					t.Fatal("cluster mismatch")
				}
				r, err := c.GetRepository(ctx, id, int64(repo.ID))
				check(err, scope == auth.ScopeReadRepositories)
				if err == nil && r.MirrorPath != "" {
					t.Fatal("mirror path leaked")
				}
				_, err = c.GetRepository(ctx, otherID, int64(foreign.ID))
				check(err, false)
				tasks, err := c.ListRepositoryTasks(ctx, tuxbuddy.TaskQuery{ProjectID: id, RepositoryID: int64(repo.ID)})
				check(err, scope == auth.ScopeReadRepositories)
				if err == nil && (len(tasks.Items) != 1 || tasks.Items[0].Summary != "") {
					t.Fatal("task redaction")
				}
				_, err = c.ListRepositoryTasks(ctx, tuxbuddy.TaskQuery{ProjectID: otherID, RepositoryID: int64(foreign.ID)})
				check(err, false)
				_, err = c.GetCommandAction(ctx, id, int64(action.ID))
				check(err, scope == auth.ScopeCommandStatus)
				_, err = c.GetCommandAction(ctx, otherID, int64(external.ID))
				check(err, false)
				_, err = tuxbuddy.Preflight(ctx, c.(tuxbuddy.Observer), tuxbuddy.Plan{ProjectID: id, Targets: []tuxbuddy.Target{{AgentID: int64(a.ID)}}})
				check(err, false)
			}
			fetch := func(ctx context.Context, path string) ([]byte, error) {
				req, err := http.NewRequestWithContext(ctx, "GET", base+path, nil)
				must(t, err)
				req.Header.Set("X-API-Key", key)
				res, err := http.DefaultClient.Do(req)
				must(t, err)
				defer res.Body.Close()
				body, err := io.ReadAll(io.LimitReader(res.Body, inventory.MaxResponseBytes+1))
				must(t, err)
				if res.StatusCode == http.StatusForbidden {
					return nil, tuxbuddy.ErrForbidden
				}
				if res.StatusCode != 200 {
					return nil, fmt.Errorf("HTTP %d", res.StatusCode)
				}
				if strings.Contains(string(body), "private-") || strings.Contains(string(body), "hidden description") {
					t.Fatal("private data in HTTP response")
				}
				return body, nil
			}
			_, err = fetch(ctx, fmt.Sprintf("/api/v1/command-actions/%d", action.ID))
			check(err, false)
			_, err = fetch(ctx, fmt.Sprintf("/api/v1/command-actions/%d?metadata_only=true", action.ID))
			check(err, scope == auth.ScopeCommandStatus)
			_, err = fetch(ctx, fmt.Sprintf("/api/v1/projects/%d/clusters", other.ID))
			check(err, false)
			projects, err := inventory.Projects(ctx, fetch)
			check(err, scope == auth.ScopeReadAgents)
			if scope == auth.ScopeReadAgents {
				if len(projects) != 1 || projects[0].ID != p.ID || projects[0].Name != p.Name {
					t.Fatal("directory exposed other projects")
				}
				clusters, err := inventory.Clusters(ctx, fetch, p.ID)
				must(t, err)
				if len(clusters) != 1 || clusters[0].ID != a.ClusterID || clusters[0].Name != "ci" {
					t.Fatal("cluster directory mismatch")
				}
				src := inventory.Agents[inventory.Identity]{Fetch: fetch, Identify: func(v inventory.Identity) inventory.Identity { return v }}
				items, err := src.All(ctx, inventory.Query{})
				must(t, err)
				if len(items) != 2 {
					t.Fatal("unfiltered read escaped project")
				}
				for _, v := range items {
					if uint64(v.ProjectID) != p.ID {
						t.Fatal("cross-project agent")
					}
				}
			}
		})
	}
}
