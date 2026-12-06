package parity

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"strconv"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	agentsvc "github.com/yi-nology/manage-service/internal/app/agent"
	instancesvc "github.com/yi-nology/manage-service/internal/app/instance"
	projectsvc "github.com/yi-nology/manage-service/internal/app/project"
	"github.com/yi-nology/manage-service/internal/pkg/resp"
)

// RegisterInstance 注册实例/集群/资产清单路由。
func RegisterInstance(h *server.Hertz) {
	g := h.Group("/api/v1")

	g.GET("/projects/:project_id/clusters", listClusters)
	g.DELETE("/projects/:project_id", deleteProject)
	g.GET("/catalogs/os-names", listOSNames)
	g.GET("/catalogs/kernel-releases", listKernelReleases)
	g.POST("/projects/:project_id/clusters", createCluster)
	g.PATCH("/clusters/:cluster_id", updateCluster)
	g.DELETE("/clusters/:cluster_id", deleteCluster)

	g.GET("/projects/:project_id/overview", projectOverview)
	g.GET("/projects/:project_id/instances", listProjectInstances)
	g.GET("/projects/:project_id/agents/export", exportAgents)
	g.POST("/projects/:project_id/agents/import", importAgents)
	g.POST("/projects/:project_id/agents/batch-delete", batchDeleteAgents)

	g.PATCH("/agents/:agent_id/asset", updateAgentAsset)
	g.DELETE("/agents/:agent_id", deleteAgent)
	g.GET("/agents/:agent_id/inventory", getInventory)
	g.GET("/agents/:agent_id/ips", listInstanceIPs)
	g.POST("/agents/:agent_id/ips", addInstanceIP)
	g.DELETE("/agents/:agent_id/ips/:mapping_id", deleteInstanceIP)
	g.GET("/instances/quick-search", quickSearchInstances)
	g.POST("/projects/:project_id/cluster-instance-mappings/import", importClusterInstanceMappings)
	g.GET("/agents/:agent_id/packages", listAgentPackages)
	g.POST("/agents/:agent_id/inventory", UploadInventory)
}

func listClusters(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	views, err := instancesvc.NewService().ListClusters(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": views})
}

type clusterReq struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

func createCluster(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req clusterReq
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := instancesvc.NewService().CreateCluster(ctx, user, projectID, req.Name, req.Description)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"cluster": view})
}

func updateCluster(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	clusterID, err := pathID(c, "cluster_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := instancesvc.NewService().UpdateCluster(ctx, user, clusterID, req.Name, req.Description)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"cluster": view})
}

func deleteCluster(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	clusterID, err := pathID(c, "cluster_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := instancesvc.NewService().DeleteCluster(ctx, user, clusterID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func projectOverview(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := instancesvc.NewService().Overview(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, view)
}

func listProjectInstances(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	views, total, page, pageSize, err := agentsvc.NewService().ListProjectFor(ctx, user, projectID,
		queryInt(c, "page", 1), queryInt(c, "page_size", 20), c.Query("status"), c.Query("keyword"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, views, total, page, pageSize)
}

func exportAgents(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	views, err := agentsvc.NewService().ListProjectAll(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if c.Query("format") != "csv" {
		resp.Success(c, map[string]any{"list": views})
		return
	}
	var buf bytes.Buffer
	writer := csv.NewWriter(&buf)
	_ = writer.Write([]string{"id", "agent_uuid", "hostname", "ip", "mac", "asset_id", "sn",
		"os_name", "os_kernel", "arch", "server_sub_type", "project_id", "cluster_id",
		"maintainer", "maintainer_bak", "status", "online", "agent_version"})
	for _, item := range views {
		_ = writer.Write([]string{
			strconv.FormatUint(item.ID, 10), item.AgentUUID, item.Hostname, item.IP, item.MAC,
			item.AssetID, item.SN, item.OSName, item.OSKernel, item.Arch, item.ServerSubType,
			strconv.FormatUint(item.ProjectID, 10), strconv.FormatUint(item.ClusterID, 10),
			item.Maintainer, item.MaintainerBak, item.Status, item.Online, item.AgentVersion,
		})
	}
	writer.Flush()
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=agents-%d.csv", projectID))
	c.SetContentType("text/csv; charset=utf-8")
	c.SetBodyString(buf.String())
}

type manualAgentReq struct {
	ClusterID        uint64 `json:"cluster_id"`
	Hostname         string `json:"hostname"`
	IP               string `json:"ip"`
	MAC              string `json:"mac"`
	AssetID          string `json:"asset_id"`
	SN               string `json:"sn"`
	OSName           string `json:"os_name"`
	OSFamily         string `json:"os_family"`
	OSVersionID      string `json:"os_version_id"`
	OSKernel         string `json:"os_kernel"`
	Arch             string `json:"arch"`
	ServerSubType    string `json:"server_sub_type"`
	Maintainer       string `json:"maintainer"`
	MaintainerBak    string `json:"maintainer_bak"`
	CPUCount         int    `json:"cpu_count"`
	MemoryKB         uint64 `json:"memory_kb"`
	DiskKB           uint64 `json:"disk_kb"`
	BusinessLevel1   string `json:"business_level1"`
	BusinessLevel2   string `json:"business_level2"`
	BusinessLevel3   string `json:"business_level3"`
	Department       string `json:"department"`
	OperationProduct string `json:"operation_product"`
}

func (r manualAgentReq) toInput(projectID uint64) agentsvc.ManualInput {
	return agentsvc.ManualInput{
		ProjectID: projectID, ClusterID: r.ClusterID, Hostname: r.Hostname, IP: r.IP, MAC: r.MAC,
		AssetID: r.AssetID, SN: r.SN, OSName: r.OSName, OSFamily: r.OSFamily,
		OSVersionID: r.OSVersionID, OSKernel: r.OSKernel, Arch: r.Arch,
		ServerSubType: r.ServerSubType, Maintainer: r.Maintainer, MaintainerBak: r.MaintainerBak,
		CPUCount: r.CPUCount, MemoryKB: r.MemoryKB, DiskKB: r.DiskKB,
		BusinessLevel1: r.BusinessLevel1, BusinessLevel2: r.BusinessLevel2,
		BusinessLevel3: r.BusinessLevel3, Department: r.Department,
		OperationProduct: r.OperationProduct,
	}
}

func importAgents(ctx context.Context, c *app.RequestContext) {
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
		Agents []manualAgentReq `json:"agents"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if len(req.Agents) == 0 {
		resp.BadRequest(c, "agents is required")
		return
	}
	if len(req.Agents) > 1000 {
		resp.BadRequest(c, "at most 1000 agents per import")
		return
	}
	svc := agentsvc.NewService()
	created := make([]any, 0, len(req.Agents))
	failures := make([]map[string]any, 0)
	for index, item := range req.Agents {
		view, err := svc.CreateManual(ctx, user, item.toInput(projectID))
		if err != nil {
			failures = append(failures, map[string]any{"index": index, "error": err.Error()})
			continue
		}
		created = append(created, view)
	}
	resp.Success(c, map[string]any{"created": len(created), "list": created, "failures": failures})
}

func batchDeleteAgents(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	var req struct {
		AgentIDs []uint64 `json:"agent_ids"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	deleted, err := agentsvc.NewService().BatchDeleteFor(ctx, user, req.AgentIDs)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"deleted": deleted})
}

type assetUpdateReq struct {
	Hostname         *string `json:"hostname"`
	IP               *string `json:"ip"`
	MAC              *string `json:"mac"`
	AssetID          *string `json:"asset_id"`
	SN               *string `json:"sn"`
	OSName           *string `json:"os_name"`
	OSFamily         *string `json:"os_family"`
	OSVersionID      *string `json:"os_version_id"`
	OSKernel         *string `json:"os_kernel"`
	Arch             *string `json:"arch"`
	ServerSubType    *string `json:"server_sub_type"`
	Maintainer       *string `json:"maintainer"`
	MaintainerBak    *string `json:"maintainer_bak"`
	CPUCount         *int    `json:"cpu_count"`
	MemoryKB         *uint64 `json:"memory_kb"`
	DiskKB           *uint64 `json:"disk_kb"`
	BusinessLevel1   *string `json:"business_level1"`
	BusinessLevel2   *string `json:"business_level2"`
	BusinessLevel3   *string `json:"business_level3"`
	Department       *string `json:"department"`
	OperationProduct *string `json:"operation_product"`
}

func updateAgentAsset(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req assetUpdateReq
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := agentsvc.NewService().UpdateAsset(ctx, user, agentID, agentsvc.AssetUpdate{
		Hostname: req.Hostname, IP: req.IP, MAC: req.MAC, AssetID: req.AssetID, SN: req.SN,
		OSName: req.OSName, OSFamily: req.OSFamily, OSVersionID: req.OSVersionID,
		OSKernel: req.OSKernel, Arch: req.Arch, ServerSubType: req.ServerSubType,
		Maintainer: req.Maintainer, MaintainerBak: req.MaintainerBak, CPUCount: req.CPUCount,
		MemoryKB: req.MemoryKB, DiskKB: req.DiskKB, BusinessLevel1: req.BusinessLevel1,
		BusinessLevel2: req.BusinessLevel2, BusinessLevel3: req.BusinessLevel3,
		Department: req.Department, OperationProduct: req.OperationProduct,
	})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"agent": view})
}

func deleteAgent(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := agentsvc.NewService().DeleteFor(ctx, user, agentID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func getInventory(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := instancesvc.NewService().GetInventory(ctx, user, agentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, view)
}

func listAgentPackages(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := instancesvc.NewService().ListPackages(ctx, user, agentID, c.Query("keyword"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

// UploadInventory 由 agent 通过 X-Agent-Token 上报；在 agent 专用监听器上也会注册。
func UploadInventory(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var payload instancesvc.InventoryPayload
	if err := bindJSON(c, &payload); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := instancesvc.NewService().ReplaceInventory(ctx, agentID, payload); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func deleteProject(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := projectsvc.NewService().Delete(ctx, user, projectID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func listOSNames(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	names, _, err := instancesvc.NewService().Catalogs(ctx, user)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": names})
}

func listKernelReleases(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	_, kernels, err := instancesvc.NewService().Catalogs(ctx, user)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": kernels})
}

func listInstanceIPs(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := instancesvc.NewService().ListIPMappings(ctx, user, agentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func addInstanceIP(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		IP      string `json:"ip"`
		Primary bool   `json:"is_primary"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := instancesvc.NewService().AddIPMapping(ctx, user, agentID, req.IP, req.Primary)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ip": row})
}

func deleteInstanceIP(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	mappingID, err := pathID(c, "mapping_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := instancesvc.NewService().DeleteIPMapping(ctx, user, agentID, mappingID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func quickSearchInstances(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	rows, err := instancesvc.NewService().QuickSearch(ctx, user, c.Query("keyword"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func importClusterInstanceMappings(ctx context.Context, c *app.RequestContext) {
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
		ClusterID uint64                           `json:"cluster_id"`
		Instances []instancesvc.ClusterMappingItem `json:"instances"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	assigned, failures, err := instancesvc.NewService().ImportClusterMappings(ctx, user, projectID,
		req.ClusterID, req.Instances)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"assigned": assigned, "failures": failures})
}
