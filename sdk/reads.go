package tuxbuddy

import (
	"context"
	"net/url"
	"strconv"
	"time"
)

func decimal(n int64) string { return strconv.FormatInt(n, 10) }

func pageParams(projectID int64, n, size int32) url.Values {
	return url.Values{"project_id": {decimal(projectID)}, "page": {decimal(int64(n))}, "page_size": {decimal(int64(size))}}
}

// Legacy protobuf views sometimes call Unix on a zero Go time.
func optionalTime(t int64) int64 {
	if t == (time.Time{}).Unix() {
		return 0
	}
	return t
}

type httpAgent struct {
	Agent
	State string `json:"online"`
}

func (w httpAgent) convert() (Agent, error) {
	if w.State != "online" && w.State != "offline" {
		return Agent{}, ErrInvalidResponse
	}
	a := w.Agent
	a.Online = w.State == "online"
	a.LastSeenAt = optionalTime(a.LastSeenAt)
	return a, nil
}

// GetAgent fetches an inventory record and checks project ownership.
func (c *Client) GetAgent(ctx context.Context, projectID, agentID int64) (Agent, error) {
	if projectID <= 0 || agentID <= 0 {
		return Agent{}, ErrInvalidArgument
	}
	var w struct {
		Agent httpAgent `json:"agent"`
	}
	if err := c.get(ctx, "GetAgent", "/api/v1/agents/"+decimal(agentID), nil, &w); err != nil {
		return Agent{}, err
	}
	a, err := w.Agent.convert()
	if err != nil || a.Validate(projectID, agentID) != nil {
		return Agent{}, ErrInvalidResponse
	}
	return a, nil
}

// ListAgents returns a page of inventory. Use WalkAgents for larger scans.
func (c *Client) ListAgents(ctx context.Context, q AgentQuery) (Page[Agent], error) {
	var zero Page[Agent]
	q, err := q.Normalize()
	if err != nil {
		return zero, err
	}
	params := pageParams(q.ProjectID, q.Page, q.PageSize)
	if q.ClusterID != 0 {
		params.Set("cluster_id", decimal(q.ClusterID))
	}
	if q.Keyword != "" {
		params.Set("keyword", q.Keyword)
	}
	if q.Status != "" {
		params.Set("status", q.Status)
	}
	if q.OnlineOnly {
		params.Set("online_only", "true")
	}
	var w struct {
		ClusterID int64       `json:"cluster_id"`
		Items     []httpAgent `json:"list"`
		Total     *int64      `json:"total"`
		Page      int32       `json:"page"`
		PageSize  int32       `json:"page_size"`
	}
	if err := c.get(ctx, "ListAgents", "/api/v1/agents", params, &w); err != nil {
		return zero, err
	}
	if w.ClusterID != q.ClusterID || w.Items == nil || w.Total == nil || len(w.Items) > int(q.PageSize) {
		return zero, ErrInvalidResponse
	}
	p := Page[Agent]{Page: w.Page, PageSize: w.PageSize, Total: *w.Total, Items: make([]Agent, len(w.Items))}
	for i, item := range w.Items {
		p.Items[i], err = item.convert()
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
func (c *Client) GetRepository(ctx context.Context, projectID, repositoryID int64) (Repository, error) {
	if projectID <= 0 || repositoryID <= 0 {
		return Repository{}, ErrInvalidArgument
	}
	var w struct {
		Repository struct {
			Repository
			Status string `json:"status"`
		} `json:"repository"`
	}
	if err := c.get(ctx, "GetRepository", "/api/v1/repositories/"+decimal(repositoryID), nil, &w); err != nil {
		return Repository{}, err
	}
	r := w.Repository.Repository
	if (w.Repository.Status != "enabled" && w.Repository.Status != "disabled") || r.Validate(projectID, repositoryID) != nil {
		return Repository{}, ErrInvalidResponse
	}
	r.Enabled = w.Repository.Status == "enabled"
	return r, nil
}

// ListRepositoryTasks requires the server to confirm the repository's project.
func (c *Client) ListRepositoryTasks(ctx context.Context, q TaskQuery) (Page[RepositoryTask], error) {
	var zero Page[RepositoryTask]
	q, err := q.Normalize()
	if err != nil {
		return zero, err
	}
	params := pageParams(q.ProjectID, q.Page, q.PageSize)
	if q.TaskType != "" {
		params.Set("task_type", q.TaskType)
	}
	var w struct {
		ProjectID int64 `json:"project_id"`
		Page[RepositoryTask]
		Count *int64 `json:"total"`
	}
	if err := c.get(ctx, "ListRepositoryTasks", "/api/v1/repositories/"+decimal(q.RepositoryID)+"/tasks", params, &w); err != nil {
		return zero, err
	}
	if w.Count == nil {
		return zero, ErrInvalidResponse
	}
	w.Total = *w.Count
	for i := range w.Items {
		w.Items[i].FinishedAt = optionalTime(w.Items[i].FinishedAt)
	}
	if err := q.ValidatePage(w.ProjectID, w.Page); err != nil {
		return zero, err
	}
	return w.Page, nil
}

// GetCommandAction fetches status metadata for one existing action.
func (c *Client) GetCommandAction(ctx context.Context, projectID, actionID int64) (CommandAction, error) {
	if projectID <= 0 || actionID <= 0 {
		return CommandAction{}, ErrInvalidArgument
	}
	var w struct {
		Action CommandAction `json:"action"`
	}
	if err := c.get(ctx, "GetCommandAction", "/api/v1/command-actions/"+decimal(actionID), url.Values{"metadata_only": {"true"}}, &w); err != nil {
		return CommandAction{}, err
	}
	if err := w.Action.Validate(projectID, actionID); err != nil {
		return CommandAction{}, err
	}
	return w.Action, nil
}
