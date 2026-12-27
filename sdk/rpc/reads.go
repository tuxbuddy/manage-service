package rpc

import (
	"context"
	"time"

	"github.com/cloudwego/kitex/client/callopt"
	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
	gen "github.com/tuxbuddy/manage-service/sdk/rpc/internal/manageapi"
)

func unix(v string) int64 {
	if v == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return -1
	}
	return t.Unix()
}

func agent(a *gen.AgentView) (tuxbuddy.Agent, error) {
	if a == nil || a.ClusterId == nil || a.AgentInstalled == nil {
		return tuxbuddy.Agent{}, tuxbuddy.ErrInvalidResponse
	}
	return tuxbuddy.Agent{Observation: tuxbuddy.Observation{ID: a.Id, ProjectID: a.ProjectId, ClusterID: *a.ClusterId,
		AgentUUID: a.AgentUuid, Arch: a.Arch, AgentVersion: a.Version, Status: a.Status, Online: a.Online,
		AgentInstalled: *a.AgentInstalled, LastSeenAt: unix(a.LastSeenAt)}, IP: a.Ip, Hostname: a.Hostname, OSFamily: a.OsFamily}, nil
}

// GetAgent fetches an inventory record and checks project ownership.
func (c *Client) GetAgent(ctx context.Context, projectID, agentID int64) (tuxbuddy.Agent, error) {
	if projectID <= 0 || agentID <= 0 {
		return tuxbuddy.Agent{}, tuxbuddy.ErrInvalidArgument
	}
	if c.projectID != 0 && c.projectID != projectID {
		return tuxbuddy.Agent{}, tuxbuddy.ErrForbidden
	}
	r, err := invoke(ctx, c, "GetAgent", func(ctx context.Context, opt callopt.Option) (*gen.GetAgentResp, error) {
		return c.raw.GetAgent(ctx, &gen.GetAgentReq{AgentId: agentID}, opt)
	})
	if err != nil {
		return tuxbuddy.Agent{}, err
	}
	a, err := agent(r.Agent)
	if err != nil || a.Validate(projectID, agentID) != nil {
		return tuxbuddy.Agent{}, tuxbuddy.ErrInvalidResponse
	}
	return a, nil
}

// ListAgents applies the project, text, admission and online filters before paging.
func (c *Client) ListAgents(ctx context.Context, q tuxbuddy.AgentQuery) (tuxbuddy.Page[tuxbuddy.Agent], error) {
	var zero tuxbuddy.Page[tuxbuddy.Agent]
	q, err := q.Normalize()
	if err != nil {
		return zero, err
	}
	if c.projectID != 0 && c.projectID != q.ProjectID {
		return zero, tuxbuddy.ErrForbidden
	}
	r, err := invoke(ctx, c, "ListAgents", func(ctx context.Context, opt callopt.Option) (*gen.ListAgentsResp, error) {
		return c.raw.ListAgents(ctx, &gen.ListAgentsReq{ProjectId: q.ProjectID, ClusterId: q.ClusterID, Page: q.Page, PageSize: q.PageSize,
			Keyword: q.Keyword, Status: q.Status, OnlineOnly: q.OnlineOnly}, opt)
	})
	if err != nil {
		return zero, err
	}
	if r.ClusterId != q.ClusterID || r.Page == nil || r.Page.Items == nil || len(r.Page.Items) > int(q.PageSize) {
		return zero, tuxbuddy.ErrInvalidResponse
	}
	p := tuxbuddy.Page[tuxbuddy.Agent]{Page: q.Page, PageSize: q.PageSize, Total: r.Page.Total, Items: make([]tuxbuddy.Agent, len(r.Page.Items))}
	for i, v := range r.Page.Items {
		p.Items[i], err = agent(v)
		if err != nil {
			return zero, err
		}
	}
	if err := q.ValidatePage(p); err != nil {
		return zero, err
	}
	return p, nil
}

// GetRepository reads the current publication metadata.
func (c *Client) GetRepository(ctx context.Context, projectID, repositoryID int64) (tuxbuddy.Repository, error) {
	if projectID <= 0 || repositoryID <= 0 {
		return tuxbuddy.Repository{}, tuxbuddy.ErrInvalidArgument
	}
	if c.projectID != 0 && c.projectID != projectID {
		return tuxbuddy.Repository{}, tuxbuddy.ErrForbidden
	}
	r, err := invoke(ctx, c, "GetRepository", func(ctx context.Context, opt callopt.Option) (*gen.GetRepositoryResp, error) {
		return c.raw.GetRepository(ctx, &gen.GetRepositoryReq{RepositoryId: repositoryID}, opt)
	})
	if err != nil {
		return tuxbuddy.Repository{}, err
	}
	v := r.Repository
	if v == nil {
		return tuxbuddy.Repository{}, tuxbuddy.ErrInvalidResponse
	}
	repo := tuxbuddy.Repository{ID: v.Id, ProjectID: v.ProjectId, Name: v.Name, MirrorPath: v.MirrorPath, PackageFormat: v.PackageFormat,
		Enabled: v.Enabled, PublishedRevision: v.PublishedRevision, PackageCount: v.PackageCount, LastSyncAt: v.GetLastSyncAt()}
	if err := repo.Validate(projectID, repositoryID); err != nil {
		return tuxbuddy.Repository{}, err
	}
	return repo, nil
}

// ListRepositoryTasks requires the server to confirm the repository's project.
func (c *Client) ListRepositoryTasks(ctx context.Context, q tuxbuddy.TaskQuery) (tuxbuddy.Page[tuxbuddy.RepositoryTask], error) {
	var zero tuxbuddy.Page[tuxbuddy.RepositoryTask]
	q, err := q.Normalize()
	if err != nil {
		return zero, err
	}
	if c.projectID != 0 && c.projectID != q.ProjectID {
		return zero, tuxbuddy.ErrForbidden
	}
	r, err := invoke(ctx, c, "ListRepositoryTasks", func(ctx context.Context, opt callopt.Option) (*gen.ListRepositoryTaskResp, error) {
		return c.raw.ListRepositoryTask(ctx, &gen.ListRepositoryTaskReq{ProjectId: &q.ProjectID, RepositoryId: q.RepositoryID,
			Page: q.Page, PageSize: q.PageSize, TaskType: q.TaskType}, opt)
	})
	if err != nil {
		return zero, err
	}
	if r.ProjectId == nil || r.Items == nil || len(r.Items) > int(q.PageSize) {
		return zero, tuxbuddy.ErrInvalidResponse
	}
	p := tuxbuddy.Page[tuxbuddy.RepositoryTask]{Page: q.Page, PageSize: q.PageSize, Total: r.Total, Items: make([]tuxbuddy.RepositoryTask, len(r.Items))}
	for i, t := range r.Items {
		if t == nil {
			return zero, tuxbuddy.ErrInvalidResponse
		}
		p.Items[i] = tuxbuddy.RepositoryTask{ID: t.Id, RepositoryID: t.RepositoryId, Type: t.TaskType, Status: t.Status, Summary: t.Detail,
			CreatedAt: unix(t.CreatedAt), FinishedAt: unix(t.FinishedAt)}
	}
	if err := q.ValidatePage(*r.ProjectId, p); err != nil {
		return zero, err
	}
	return p, nil
}

// GetCommandAction fetches status metadata without retrieving command output.
func (c *Client) GetCommandAction(ctx context.Context, projectID, actionID int64) (tuxbuddy.CommandAction, error) {
	if projectID <= 0 || actionID <= 0 {
		return tuxbuddy.CommandAction{}, tuxbuddy.ErrInvalidArgument
	}
	if c.projectID != 0 && c.projectID != projectID {
		return tuxbuddy.CommandAction{}, tuxbuddy.ErrForbidden
	}
	r, err := invoke(ctx, c, "GetCommandAction", func(ctx context.Context, opt callopt.Option) (*gen.GetCommandActionResp, error) {
		only := true
		return c.raw.GetCommandAction(ctx, &gen.GetCommandActionReq{ActionId: actionID, MetadataOnly: &only}, opt)
	})
	if err != nil {
		return tuxbuddy.CommandAction{}, err
	}
	a := r.Action
	if a == nil || a.ProjectId == nil || a.OutputTruncated == nil || a.Output != "" || a.Error != "" || a.CommandName != "" {
		return tuxbuddy.CommandAction{}, tuxbuddy.ErrInvalidResponse
	}
	out := tuxbuddy.CommandAction{ID: a.Id, ProjectID: *a.ProjectId, CommandID: a.CommandId, AgentID: a.AgentId, BatchID: a.BatchId,
		Status: a.Status, ExitCode: a.ExitCode, OutputTruncated: *a.OutputTruncated, CreatedAt: unix(a.CreatedAt), FinishedAt: unix(a.FinishedAt)}
	if err := out.Validate(projectID, actionID); err != nil {
		return tuxbuddy.CommandAction{}, err
	}
	return out, nil
}
