package sdkcontract

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
)

type reader interface {
	tuxbuddy.AgentLister
	tuxbuddy.ActionReader
	GetAgent(context.Context, int64, int64) (tuxbuddy.Agent, error)
	GetRepository(context.Context, int64, int64) (tuxbuddy.Repository, error)
	ListRepositoryTasks(context.Context, tuxbuddy.TaskQuery) (tuxbuddy.Page[tuxbuddy.RepositoryTask], error)
}

func verifyReads(t *testing.T, clients []reader, a *model.Agent) {
	t.Helper()
	ctx := t.Context()
	offline := &model.Agent{ProjectID: a.ProjectID, AgentUUID: "agent-offline", Hostname: "agent-two", Status: model.AgentStatusAllowed}
	must(t, dao.NewAgentRepository().Create(ctx, offline))
	repo := &model.Repository{ProjectID: a.ProjectID, Name: "release", MirrorPath: "release", Arch: "amd64", PackageFormat: model.PackageFormatDEB, Status: model.RepositoryStatusEnabled}
	must(t, dao.NewRepositoryRepository().Create(ctx, repo))
	now := time.Now()
	finished := now
	syncTask := &model.RepositoryTask{RepositoryID: repo.ID, Type: model.TaskTypeRepositorySync, Status: model.TaskStatusSuccess, Summary: "ok", CreatedAt: now.Add(-time.Minute), FinishedAt: &finished}
	publish := &model.RepositoryTask{RepositoryID: repo.ID, Type: model.TaskTypeRepositoryPublish, Status: model.TaskStatusPending}
	must(t, dao.NewTaskRepository().Create(ctx, syncTask))
	must(t, dao.NewTaskRepository().Create(ctx, publish))
	action := &model.CommandAction{ProjectID: a.ProjectID, AgentID: a.ID, CommandID: 5, BatchID: "batch-1", CommandLine: "private body", CommandTitle: "private label", Output: "sensitive text", ParamsJSON: `{"tag":"hidden"}`, OutputTruncated: true, Status: model.CommandActionSuccess, CreatedAt: now.Add(-time.Second), FinishedAt: &now}
	must(t, dao.NewActionRepository().CreateBatch(ctx, []*model.CommandAction{action}))
	m, err := dao.NewActionRepository().GetMetadataByID(ctx, action.ID)
	must(t, err)
	if m.CommandLine != "" || m.ParamsJSON != "" || m.Output != "" || m.CommandTitle != "" || m.Error != "" {
		t.Fatal("unexpected command text")
	}
	projectID, agentID, repositoryID := int64(a.ProjectID), int64(a.ID), int64(repo.ID)
	var first []any
	for i, c := range clients {
		t.Logf("checking reader %d", i)
		agent, err := c.GetAgent(ctx, projectID, agentID)
		must(t, err)
		if agent.Hostname != a.Hostname || agent.OSFamily != a.OSFamily || !agent.Online || agent.IP != a.IP || !agent.AgentInstalled || agent.ClusterID != 9 {
			t.Fatal("lost inventory properties")
		}
		if _, err := c.GetAgent(ctx, projectID+1, agentID); !errors.Is(err, tuxbuddy.ErrInvalidResponse) {
			t.Fatalf("unrelated inventory: %v", err)
		}
		if _, err := c.GetAgent(ctx, projectID, 999999); !errors.Is(err, tuxbuddy.ErrNotFound) {
			t.Fatalf("missing lookup: %v", err)
		}
		q := tuxbuddy.AgentQuery{ProjectID: projectID, PageSize: 1, Keyword: "agent", Status: "allowed", OnlineOnly: true}
		page, err := c.ListAgents(ctx, q)
		must(t, err)
		if page.HasNext() || page.Total != 1 || !reflect.DeepEqual(page.Items, []tuxbuddy.Agent{agent}) {
			t.Fatal("online filter or count differs")
		}
		q.OnlineOnly = false
		var agents []tuxbuddy.Agent
		must(t, tuxbuddy.WalkAgents(ctx, c, q, func(a tuxbuddy.Agent) error { agents = append(agents, a); return nil }))
		if len(agents) != 2 || agents[0].Online || agents[0].LastSeenAt != 0 || agents[1].ID != agent.ID {
			t.Fatalf("unexpected inventory length or order: %d", len(agents))
		}
		q.ClusterID = agent.ClusterID
		byCluster, err := c.ListAgents(ctx, q)
		must(t, err)
		if byCluster.Total != 1 || !reflect.DeepEqual(byCluster.Items, []tuxbuddy.Agent{agent}) {
			t.Fatal("cluster filtering must precede pagination")
		}
		q.ClusterID = 0
		q.Status = "blocked"
		empty, err := c.ListAgents(ctx, q)
		must(t, err)
		if empty.Total != 0 || empty.Items == nil || len(empty.Items) != 0 {
			t.Fatal("unexpected empty page")
		}
		r, err := c.GetRepository(ctx, projectID, repositoryID)
		must(t, err)
		if r.Name != repo.Name || r.PackageFormat != "deb" || !r.Enabled || r.MirrorPath != repo.MirrorPath || r.LastSyncAt != now.Unix() {
			t.Fatal("repository data differs")
		}
		taskQuery := tuxbuddy.TaskQuery{ProjectID: projectID, RepositoryID: repositoryID, PageSize: 1, TaskType: model.TaskTypeRepositorySync}
		tasks, err := c.ListRepositoryTasks(ctx, taskQuery)
		must(t, err)
		if tasks.Total != 1 || len(tasks.Items) != 1 || tasks.Items[0].ID != int64(syncTask.ID) || tasks.Items[0].FinishedAt != now.Unix() {
			t.Fatal("task filtering or timestamps differ")
		}
		taskQuery.TaskType = ""
		latest, err := c.ListRepositoryTasks(ctx, taskQuery)
		must(t, err)
		if latest.Total != 2 || !latest.HasNext() || latest.Items[0].FinishedAt != 0 {
			t.Fatal("unfiltered tasks differ")
		}
		taskQuery.ProjectID++
		if _, err := c.ListRepositoryTasks(ctx, taskQuery); !errors.Is(err, tuxbuddy.ErrNotFound) {
			t.Fatalf("other project tasks: %v", err)
		}
		record, err := tuxbuddy.WaitCommandAction(ctx, c, tuxbuddy.ActionRef{ProjectID: projectID, AgentID: agentID, ActionID: int64(action.ID), CommandID: 5, BatchID: action.BatchID}, 0)
		must(t, err)
		if !record.OutputTruncated || record.Status != "success" || record.FinishedAt != now.Unix() {
			t.Fatal("action metadata differs")
		}
		got := []any{agent, agents, page, r, tasks, latest, record}
		if i == 0 {
			first = got
		} else if !reflect.DeepEqual(first, got) {
			t.Fatalf("transport %d disagrees with HTTPS representations", i)
		}
	}
}
