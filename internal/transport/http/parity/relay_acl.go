package parity

import (
	"context"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"

	relayapp "github.com/tuxbuddy/manage-service/internal/app/relay"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

func listRelayACL(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rules, err := S().Relay.ListACL(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{
		"list":          rules,
		"acl_enabled":   S().Relay.ACLEnabled(),
		"audit_enabled": S().Relay.AuditEnabled(),
	})
}

func createRelayACL(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req relayapp.ACLRuleInput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rule, err := S().Relay.CreateACL(ctx, user, projectID, req)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"rule": rule})
}

func updateRelayACL(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req relayapp.ACLRuleInput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rule, err := S().Relay.UpdateACL(ctx, user, id, req)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"rule": rule})
}

func deleteRelayACL(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := S().Relay.DeleteACL(ctx, user, id); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func listRelayOpenAudit(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	page, pageSize := queryInt(c, "page", 1), queryInt(c, "page_size", 50)
	filter := relayapp.OpenAuditFilter{
		NodeID:  strings.TrimSpace(string(c.Query("node_id"))),
		Result:  strings.TrimSpace(string(c.Query("result"))),
		TraceID: strings.TrimSpace(string(c.Query("trace_id"))),
		Target:  strings.TrimSpace(string(c.Query("target"))),
		Service: strings.TrimSpace(string(c.Query("service"))),
		Page:    page, PageSize: pageSize,
	}
	if raw := strings.TrimSpace(string(c.Query("from"))); raw != "" {
		t, perr := time.Parse(time.RFC3339, raw)
		if perr != nil {
			resp.Fail(ctx, c, apperrors.BadRequest("from must be RFC3339"))
			return
		}
		filter.From = &t
	}
	if raw := strings.TrimSpace(string(c.Query("to"))); raw != "" {
		t, perr := time.Parse(time.RFC3339, raw)
		if perr != nil {
			resp.Fail(ctx, c, apperrors.BadRequest("to must be RFC3339"))
			return
		}
		filter.To = &t
	}
	list, total, err := S().Relay.ListOpenAudit(ctx, user, projectID, filter)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{
		"list": list, "total": total, "page": page, "page_size": pageSize,
		"audit_enabled": S().Relay.AuditEnabled(),
	})
}
