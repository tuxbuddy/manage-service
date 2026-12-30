package parity

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/oekit/pkg/stringx"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
	instancesvc "github.com/tuxbuddy/manage-service/internal/app/instance"
	"github.com/tuxbuddy/manage-service/internal/pkg/csvx"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"

	"gopkg.in/yaml.v3"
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
	g.GET("/projects/:project_id/instances/:agent_id/asset-context", assetContext)
	g.POST("/projects/:project_id/asset-context/batch", assetContext)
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
	g.GET("/projects/:project_id/cluster-kernel-stats", clusterKernelStats)
	g.GET("/projects/:project_id/business-instance-counts", businessInstanceCounts)
	g.POST("/projects/:project_id/commands/:command_id/preview", previewCommand)
	g.POST("/projects/:project_id/cluster-instance-mappings/import", importClusterInstanceMappings)
	g.GET("/projects/:project_id/cluster-instance-mappings", listClusterInstanceMappings)
	g.POST("/projects/:project_id/cluster-instance-mappings", addClusterInstanceMapping)
	g.GET("/agents/:agent_id/packages", listAgentPackages)
	g.POST("/agents/:agent_id/inventory", UploadInventory)
	g.GET("/agents/:agent_id/plugins", listAgentPlugins)
	g.GET("/projects/:project_id/plugins", listProjectPlugins)
	g.POST("/agents/:agent_id/plugins/actions", pluginAction)
}

func previewCommand(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	commandID, err := pathID(c, "command_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Params map[string]string `json:"params"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	result, err := S().Command.Preview(ctx, user, projectID, commandID, req.Params)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{
		"command_line":         result.CommandLine,
		"timeout_sec":          result.TimeoutSec,
		"host_root_compatible": result.HostRootCompatible,
		"host_root_note":       result.HostRootNote,
	})
}

func clusterKernelStats(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	clusterID, _ := strconv.ParseUint(strings.TrimSpace(c.Query("cluster_id")), 10, 64)
	rows, err := S().Instance.ClusterKernelStats(ctx, user, projectID, clusterID,
		c.Query("kernel"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func businessInstanceCounts(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var level3 []string
	if raw := strings.TrimSpace(c.Query("level3")); raw != "" {
		level3 = strings.Split(raw, ",")
	}
	rows, err := S().Instance.BusinessInstanceCounts(ctx, user, projectID,
		c.Query("level1"), c.Query("level2"), level3)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func listAgentPlugins(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := S().Instance.ListAgentPlugins(ctx, user, agentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func listProjectPlugins(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := S().Instance.ListProjectPlugins(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

var pluginActions = map[string]bool{
	"list": true, "status": true, "run": true, "stop": true, "enable": true, "disable": true,
	"install": true, "uninstall": true, "configure": true,
}

// pluginNamePattern 与 agent 侧 executePluginAction 的规则保持一致。
// 安装/卸载会把插件名拼进配置文件与二进制路径，非法名字必须在控制面拦掉，
// 否则要等 agent 执行时才失败：控制台只见一个必然 failed 的任务。
var pluginNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// maxPluginNameBytes 与 instance_plugins.name 列宽一致：更长的名字即使下发成功，
// 回传快照也存不进清单，属于注定无效的任务。
const maxPluginNameBytes = 128

// maxPluginConfigBytes 限制插件 YAML 体积：配置随任务 payload 落库，
// 不设上限时一次超大提交会把 ops_tasks 撑大。
const maxPluginConfigBytes = 64 << 10

// normalizePluginConfig 校验插件 YAML 并裁掉首尾空白。
// agent 会往这份 YAML 里写 name/exec_path/enable，因此必须是 mapping；
// 非法内容在控制面直接拒绝，避免下发后才在节点上失败。
func normalizePluginConfig(raw string) (string, error) {
	config := strings.TrimSpace(raw)
	if config == "" {
		return "", apperrors.BadRequest("config (YAML) is required")
	}
	if len(config) > maxPluginConfigBytes {
		return "", apperrors.BadRequest("config (YAML) is too large")
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(config), &doc); err != nil {
		return "", apperrors.BadRequest("config (YAML) is invalid")
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return "", apperrors.BadRequest("config (YAML) must be a mapping")
	}
	return config, nil
}

// normalizePluginFilename 只保留文件名部分。agent 侧也会 filepath.Base，
// 但控制面不应把 ../ 这类路径原样写进任务 payload（审计、日志都会留存）。
func normalizePluginFilename(plugin, filename string) string {
	name := filepath.Base(strings.TrimSpace(filename))
	if name == "" || name == "." || name == string(filepath.Separator) || name == ".." {
		name = plugin + ".bin"
	}
	if len(name) > 200 {
		out, _ := stringx.TruncBytes(name, 200)
		name = out
	}
	return name
}

// pluginAction 是新增的 agent 插件管理契约：控制面创建一个 plugin_action 运维任务，
// 由 agent 执行并把最新插件快照写回任务结果。
func pluginAction(ctx context.Context, c *app.RequestContext) {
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
		Plugin     string `json:"plugin"`
		Action     string `json:"action"`
		ArtifactID uint64 `json:"artifact_id"`
		Filename   string `json:"filename"`
		Config     string `json:"config"`
		Enable     *bool  `json:"enable"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if !pluginActions[req.Action] {
		resp.Fail(ctx, c, apperrors.BadRequest("unsupported plugin action"))
		return
	}
	req.Plugin = strings.TrimSpace(req.Plugin)
	if req.Action != "list" && req.Action != "status" && req.Plugin == "" {
		resp.Fail(ctx, c, apperrors.BadRequest("plugin is required"))
		return
	}
	if len(req.Plugin) > maxPluginNameBytes {
		resp.Fail(ctx, c, apperrors.BadRequest("plugin name is too long"))
		return
	}
	if req.Action == "install" || req.Action == "uninstall" || req.Action == "configure" {
		if !pluginNamePattern.MatchString(req.Plugin) {
			resp.Fail(ctx, c, apperrors.BadRequest("invalid plugin name"))
			return
		}
	}
	agent, err := S().Agent.GetFor(ctx, user, agentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if agent.ProjectID == 0 {
		resp.Fail(ctx, c, apperrors.BadRequest("agent is not assigned to a project"))
		return
	}
	payloadMap := map[string]any{"plugin": req.Plugin, "action": req.Action}
	if req.Action == "configure" {
		// 中继等插件配置热更新（r31）：下发 YAML 由 agent 合并进既有插件清单
		//（保留 name/exec_path，仅覆盖 enable 与自定义配置段）并重启生效。
		config, err := normalizePluginConfig(req.Config)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		payloadMap["config"] = config
	}
	if req.Action == "install" {
		if req.ArtifactID == 0 {
			resp.Fail(ctx, c, apperrors.BadRequest("artifact_id is required"))
			return
		}
		// 先做便宜的本地校验，再查物料：配置非法时不该因为物料不存在而报另一个错。
		config, err := normalizePluginConfig(req.Config)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		artifact, err := S().Artifact.Get(ctx, req.ArtifactID)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		filename := strings.TrimSpace(req.Filename)
		if filename == "" {
			filename = artifact.Filename
		}
		enable := true
		if req.Enable != nil {
			enable = *req.Enable
		}
		payloadMap["artifact_id"] = artifact.ID
		payloadMap["filename"] = normalizePluginFilename(req.Plugin, filename)
		payloadMap["sha256"] = artifact.SHA256
		payloadMap["config"] = config
		payloadMap["enable"] = enable
	}
	payload, err := json.Marshal(payloadMap)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	task, err := S().Ops.Create(ctx, user, agent.ProjectID, "plugin_action",
		[]uint64{agentID}, payload)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": task})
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
	views, err := S().Instance.ListClusters(ctx, user, projectID)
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
	view, err := S().Instance.CreateCluster(ctx, user, projectID, req.Name, req.Description)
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
	view, err := S().Instance.UpdateCluster(ctx, user, clusterID, req.Name, req.Description)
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
	if err := S().Instance.DeleteCluster(ctx, user, clusterID); err != nil {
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
	view, err := S().Instance.Overview(ctx, user, projectID)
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
	clusterID, _ := strconv.ParseUint(strings.TrimSpace(c.Query("cluster_id")), 10, 64)
	// 筛选维度彼此独立：status=准入状态，online_state=设备在线状态，
	// server_sub_type=设备类型，asset_id=固资编号，keyword=IP/主机名/MAC。
	// 统计卡点击（物理机/虚拟机/Agent 离线）就是靠后两个维度过滤的，
	// 此前前端把它们塞进 keyword，后端按主机名模糊匹配 → 永远 0 条。
	views, total, page, pageSize, err := S().Agent.ListProjectFor(ctx, user, projectID,
		queryInt(c, "page", 1), queryInt(c, "page_size", 20), agentsvc.ListFilter{
			Status:        c.Query("status"),
			Keyword:       c.Query("keyword"),
			AssetID:       c.Query("asset_id"),
			ServerSubType: c.Query("server_sub_type"),
			OnlineState:   c.Query("online_state"),
			ClusterID:     clusterID,
			OSName:        c.Query("os_name"),
			OSKernel:      c.Query("os_kernel"),
		})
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
	views, err := S().Agent.ListProjectAll(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if c.Query("format") != "csv" {
		resp.Success(c, map[string]any{"list": views})
		return
	}
	body := agentsCSV(views)
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=agents-%d.csv", projectID))
	c.SetContentType("text/csv; charset=utf-8")
	c.SetBodyString(body)
}

// agentsCSV 组装主机清单 CSV（issue #72）：每个单元格先过 csvx.Row 中和公式
// 前缀（hostname / maintainer 等为 agent 自报或批量导入的外部可控输入），
// encoding/csv 只负责分隔符转义，两层防护缺一不可。
func agentsCSV(views []*agentsvc.View) string {
	var buf bytes.Buffer
	writer := csv.NewWriter(&buf)
	_ = writer.Write(csvx.Row("id", "agent_uuid", "hostname", "ip", "mac", "asset_id", "sn",
		"os_name", "os_kernel", "arch", "server_sub_type", "project_id", "cluster_id",
		"maintainer", "maintainer_bak", "status", "online", "agent_version"))
	for _, item := range views {
		_ = writer.Write(csvx.Row(
			strconv.FormatUint(item.ID, 10), item.AgentUUID, item.Hostname, item.IP, item.MAC,
			item.AssetID, item.SN, item.OSName, item.OSKernel, item.Arch, item.ServerSubType,
			strconv.FormatUint(item.ProjectID, 10), strconv.FormatUint(item.ClusterID, 10),
			item.Maintainer, item.MaintainerBak, item.Status, item.Online, item.AgentVersion,
		))
	}
	writer.Flush()
	return buf.String()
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
	svc := S().Agent
	created := make([]any, 0, len(req.Agents))
	failures := make([]map[string]any, 0)
	for index, item := range req.Agents {
		view, err := svc.CreateManual(ctx, user, item.toInput(projectID))
		if err != nil {
			// 失败信息直接展示给用户，去掉 biz_code/http_code 前缀。
			failures = append(failures, map[string]any{"index": index, "error": apperrors.MessageOf(err)})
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
	deleted, err := S().Agent.BatchDeleteFor(ctx, user, req.AgentIDs)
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
	view, err := S().Agent.UpdateAsset(ctx, user, agentID, agentsvc.AssetUpdate{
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
	if err := S().Agent.DeleteFor(ctx, user, agentID); err != nil {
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
	view, err := S().Instance.GetInventory(ctx, user, agentID)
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
	rows, err := S().Instance.ListPackages(ctx, user, agentID, c.Query("keyword"))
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
	if err := S().Instance.ReplaceInventory(ctx, agentID, payload); err != nil {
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
	if err := S().Project.Delete(ctx, user, projectID); err != nil {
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
	names, _, err := S().Instance.Catalogs(ctx, user)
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
	_, kernels, err := S().Instance.Catalogs(ctx, user)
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
	rows, err := S().Instance.ListIPMappings(ctx, user, agentID)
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
	row, err := S().Instance.AddIPMapping(ctx, user, agentID, req.IP, req.Primary)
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
	if err := S().Instance.DeleteIPMapping(ctx, user, agentID, mappingID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

// quickSearchInstances 在当前用户可见的实例中检索。
// 默认使用 keyword 模糊查找，list 最多 20 条。exact_ip=true 时 keyword 必须为 IP。
// 此时仅返回 exact_ip、ambiguous，地址唯一时另有 match，不返回模糊列表。
func quickSearchInstances(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	var q struct {
		Keyword string `query:"keyword"`
		ExactIP bool   `query:"exact_ip"`
	}
	if err := c.BindQuery(&q); err != nil {
		resp.Fail(ctx, c, apperrors.BadRequest("invalid instance search"))
		return
	}
	if args := c.QueryArgs(); args.Has("exact_ip") {
		values := args.PeekAll("exact_ip")
		if len(values) != 1 || len(args.PeekAll("keyword")) != 1 || (string(values[0]) != "true" && string(values[0]) != "false") {
			resp.Fail(ctx, c, apperrors.BadRequest("expected one keyword and one exact_ip boolean"))
			return
		}
	}
	var result struct {
		List      *[]*agentsvc.View      `json:"list,omitempty"`
		ExactIP   bool                   `json:"exact_ip,omitempty"`
		Ambiguous *bool                  `json:"ambiguous,omitempty"`
		Match     *agentsvc.AddressMatch `json:"match,omitempty"`
	}
	if q.ExactIP {
		rows, err := S().Agent.MatchAddressFor(ctx, user, q.Keyword)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		ambiguous := len(rows) > 1
		result.ExactIP = true
		result.Ambiguous = &ambiguous
		if len(rows) == 1 {
			result.Match = &rows[0]
		}
	} else {
		rows, err := S().Instance.QuickSearch(ctx, user, q.Keyword)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		result.List = &rows
	}
	resp.Success(c, result)
}

func listClusterInstanceMappings(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	clusterID, _ := strconv.ParseUint(strings.TrimSpace(c.Query("cluster_id")), 10, 64)
	rows, err := S().Instance.ListClusterMappings(ctx, user, projectID, clusterID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func addClusterInstanceMapping(ctx context.Context, c *app.RequestContext) {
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
		ClusterID uint64                         `json:"cluster_id"`
		Instance  instancesvc.ClusterMappingItem `json:"instance"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := S().Instance.AddClusterMapping(ctx, user, projectID, req.ClusterID,
		req.Instance); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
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
	assigned, failures, err := S().Instance.ImportClusterMappings(ctx, user, projectID,
		req.ClusterID, req.Instances)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"assigned": assigned, "failures": failures})
}
