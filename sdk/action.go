package tuxbuddy

import (
	"context"
	"time"
)

// CommandAction deliberately excludes command text, parameters, output and
// raw errors. A successful action alone does not establish release health.
type CommandAction struct {
	ID              int64  `json:"id"`
	ProjectID       int64  `json:"project_id"`
	CommandID       int64  `json:"command_id"`
	AgentID         int64  `json:"agent_id"`
	BatchID         string `json:"batch_id"`
	Status          string `json:"status"`
	ExitCode        int32  `json:"exit_code"`
	OutputTruncated bool   `json:"output_truncated"`
	CreatedAt       int64  `json:"created_at"`
	FinishedAt      int64  `json:"finished_at"`
}

// Validate rejects unrelated, malformed or contradictory action records.
func (a CommandAction) Validate(projectID, actionID int64) error {
	if a.ID <= 0 || a.ProjectID <= 0 || a.ID != actionID || a.ProjectID != projectID || a.CommandID <= 0 || a.AgentID <= 0 ||
		a.CreatedAt <= 0 || a.FinishedAt < 0 || (a.FinishedAt != 0 && a.FinishedAt < a.CreatedAt) {
		return ErrInvalidResponse
	}
	switch a.Status {
	case "pending", "running":
		if a.FinishedAt != 0 {
			return ErrInvalidResponse
		}
	case "success":
		if a.ExitCode != 0 || a.FinishedAt == 0 {
			return ErrInvalidResponse
		}
	case "failed", "timeout", "unknown":
	default:
		return ErrInvalidResponse
	}
	return nil
}

// ActionReader can observe an existing action. It cannot create one.
type ActionReader interface {
	GetCommandAction(ctx context.Context, projectID, actionID int64) (CommandAction, error)
}

// ActionRef identifies an already issued command. Pin AgentID and CommandID
// to avoid accepting a successful record for another target or operation.
type ActionRef struct {
	ProjectID, ActionID, AgentID, CommandID int64
	BatchID                                 string
}

// WaitCommandAction polls existing records only. A terminal failure returns
// that record with ErrActionFailed. Unknown returns ErrOutcomeUnknown at once:
// side effects may already exist. A timeout never causes a command replay.
// The default interval is 1s. Pass a context deadline to control the wait,
// otherwise it is bounded to two minutes.
func WaitCommandAction(ctx context.Context, r ActionReader, ref ActionRef, interval time.Duration) (CommandAction, error) {
	if interval == 0 {
		interval = time.Second
	}
	if r == nil || ref.ProjectID <= 0 || ref.ActionID <= 0 || ref.AgentID <= 0 || ref.CommandID <= 0 || interval < 100*time.Millisecond {
		return CommandAction{}, ErrInvalidArgument
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
	}
	var first CommandAction
	for {
		if err := ctx.Err(); err != nil {
			return CommandAction{}, err
		}
		a, err := r.GetCommandAction(ctx, ref.ProjectID, ref.ActionID)
		if err != nil {
			return CommandAction{}, err
		}
		if err = ctx.Err(); err != nil {
			return CommandAction{}, err
		}
		if a.Validate(ref.ProjectID, ref.ActionID) != nil || ref.AgentID != a.AgentID || ref.CommandID != a.CommandID ||
			(ref.BatchID != "" && a.BatchID != ref.BatchID) || (first.ID != 0 && (first.BatchID != a.BatchID || first.CreatedAt != a.CreatedAt)) {
			return CommandAction{}, ErrInvalidResponse
		}
		switch a.Status {
		case "success":
			return a, nil
		case "failed", "timeout":
			return a, ErrActionFailed
		case "unknown":
			return a, ErrOutcomeUnknown
		}
		first = a
		select {
		case <-ctx.Done():
			return CommandAction{}, ctx.Err()
		case <-time.After(interval):
		}
	}
}
