package parity

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	alertapp "github.com/tuxbuddy/manage-service/internal/app/alert"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func registerIncidents(h *server.Hertz) {
	g := h.Group("/api/v1/projects/:project_id")
	g.GET("/telemetry-status", projectDuty(func(ctx context.Context, c *app.RequestContext, u *model.User, p uint64) (any, error) {
		return S().Alert.TelemetryStatus(ctx, u, p)
	}))
	g.GET("/alert-duty", projectDuty(func(ctx context.Context, c *app.RequestContext, u *model.User, p uint64) (any, error) {
		return S().Alert.Duty(ctx, u, p)
	}))
	g.PUT("/alert-duty", projectDuty(func(ctx context.Context, c *app.RequestContext, u *model.User, p uint64) (any, error) {
		var in model.DutyPolicy
		if err := bindJSON(c, &in); err != nil {
			return nil, err
		}
		return S().Alert.SetDuty(ctx, u, p, in)
	}))
	g.POST("/alert-silences", projectDuty(func(ctx context.Context, c *app.RequestContext, u *model.User, p uint64) (any, error) {
		var in model.AlertSilence
		if err := bindJSON(c, &in); err != nil {
			return nil, err
		}
		return S().Alert.Mute(ctx, u, p, in)
	}))
	g.DELETE("/alert-silences/:silence_id", projectDuty(func(ctx context.Context, c *app.RequestContext, u *model.User, p uint64) (any, error) {
		id, err := pathID(c, "silence_id")
		if err != nil {
			return nil, err
		}
		return struct{}{}, S().Alert.Unmute(ctx, u, p, id)
	}))
	g.GET("/alert-deliveries", projectDuty(func(ctx context.Context, c *app.RequestContext, u *model.User, p uint64) (any, error) {
		id, err := dutyQueryID(c, "incident_id")
		if err != nil {
			return nil, err
		}
		a, err := dutyQueryID(c, "alert_id")
		if err != nil {
			return nil, err
		}
		before, err := dutyQueryID(c, "before")
		if err != nil {
			return nil, err
		}
		rows, err := S().Alert.Deliveries(ctx, u, p, id, a, before)
		return map[string]any{"items": rows}, err
	}))
	g.GET("/incidents", listIncidents)
	g.GET("/incidents/:incident_id", projectDuty(func(ctx context.Context, c *app.RequestContext, u *model.User, p uint64) (any, error) {
		id, err := pathID(c, "incident_id")
		if err != nil {
			return nil, err
		}
		a, err := dutyQueryID(c, "alert_id")
		if err != nil {
			return nil, err
		}
		before, err := dutyQueryID(c, "before")
		if err != nil {
			return nil, err
		}
		return S().Alert.GetIncident(ctx, u, p, id, a, before)
	}))
	g.POST("/incidents/:incident_id/actions", projectDuty(func(ctx context.Context, c *app.RequestContext, u *model.User, p uint64) (any, error) {
		id, err := pathID(c, "incident_id")
		if err != nil {
			return nil, err
		}
		var in alertapp.DutyAction
		if err = bindJSON(c, &in); err != nil {
			return nil, err
		}
		return S().Alert.Act(ctx, u, p, id, in)
	}))
	h.POST("/api/v1/alerts/:alert_id/incident", alertDutyAction(func(ctx context.Context, c *app.RequestContext, u *model.User, id uint64) (any, error) {
		return S().Alert.Adopt(ctx, u, id)
	}))
	h.GET("/api/v1/alerts/:alert_id/investigation", alertDutyAction(func(ctx context.Context, c *app.RequestContext, u *model.User, id uint64) (any, error) {
		return S().Alert.Investigate(ctx, u, id, c.Query("window"))
	}))
}

func dutyQueryID(c *app.RequestContext, key string) (uint64, error) {
	if s := c.Query(key); s != "" {
		return strconvParseUint(s)
	}
	return 0, nil
}
func projectDuty(fn func(context.Context, *app.RequestContext, *model.User, uint64) (any, error)) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		u, ok := requireUser(ctx, c)
		if !ok {
			return
		}
		id, err := pathID(c, "project_id")
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		data, err := fn(ctx, c, u, id)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		resp.Success(c, data)
	}
}
func alertDutyAction(fn func(context.Context, *app.RequestContext, *model.User, uint64) (any, error)) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		u, ok := requireUser(ctx, c)
		if !ok {
			return
		}
		id, err := pathID(c, "alert_id")
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		data, err := fn(ctx, c, u, id)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		resp.Success(c, data)
	}
}
func listIncidents(ctx context.Context, c *app.RequestContext) {
	u, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	p, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	page, size := queryPaging(c, 20, 100)
	rows, total, err := S().Alert.ListIncidents(ctx, u, p, c.Query("status"), page, size)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, rows, total, page, size)
}
