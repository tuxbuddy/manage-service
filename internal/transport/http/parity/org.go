package parity

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	orgsvc "github.com/tuxbuddy/manage-service/internal/app/org"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

func RegisterOrg(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/projects/:project_id/business-hierarchies", listBusiness)
	g.POST("/projects/:project_id/business-hierarchies", createBusiness)
	g.PATCH("/business-hierarchies/:id", updateBusiness)
	g.DELETE("/business-hierarchies/:id", deleteBusiness)
	g.GET("/departments", listDepartments)
	g.POST("/departments", createDepartment)
	g.PATCH("/departments/:id", updateDepartment)
	g.DELETE("/departments/:id", deleteDepartment)
	g.PATCH("/projects/:project_id/profile", updateProjectProfile)
	g.GET("/projects/:project_id/profile", getProjectProfile)
}

func getProjectProfile(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := projectsvc.NewService().Get(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"project": view})
}

func updateProjectProfile(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		EnName       string `json:"en_name"`
		Organization string `json:"organization"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := projectsvc.NewService().UpdateProfile(ctx, user, projectID, req.EnName, req.Organization)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"project": view})
}

func listBusiness(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := orgsvc.NewService().ListBusiness(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func createBusiness(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req orgsvc.BusinessInput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := orgsvc.NewService().CreateBusiness(ctx, user, projectID, req)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"business": row})
}

func updateBusiness(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req orgsvc.BusinessInput
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := orgsvc.NewService().UpdateBusiness(ctx, user, id, req)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"business": row})
}

func deleteBusiness(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := orgsvc.NewService().DeleteBusiness(ctx, user, id); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func listDepartments(ctx context.Context, c *app.RequestContext) {
	rows, err := orgsvc.NewService().ListDepartments(ctx)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func createDepartment(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	var req struct {
		Name     string `json:"name"`
		ParentID uint64 `json:"parent_id"`
		Level    int    `json:"level"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := orgsvc.NewService().CreateDepartment(ctx, user, req.Name, req.ParentID, req.Level)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"department": row})
}

func updateDepartment(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Name     string `json:"name"`
		ParentID uint64 `json:"parent_id"`
		Level    int    `json:"level"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := orgsvc.NewService().UpdateDepartment(ctx, user, id, req.Name, req.ParentID, req.Level)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"department": row})
}

func deleteDepartment(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := orgsvc.NewService().DeleteDepartment(ctx, user, id); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}
