package legacytrpc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/oekit/pkg/encoding"
	"github.com/oekit/pkg/stringx"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// handleLegacyCompat 处理旧契约里需要额外编排/形状转换的方法。
func handleLegacyCompat(ctx context.Context, c *app.RequestContext, token, special, sub string, body map[string]any) bool {
	switch special {
	case "delete_project":
		projectID := numberValue(firstNonNil(body["project_id"], body["id"]))
		if projectID == 0 {
			writeLegacyError(c, 400002, "project id is required")
			return true
		}
		proxyAndTransform(ctx, c, token, "DELETE", fmt.Sprintf("/api/v1/projects/%d", projectID),
			nil, "", false, nil)
		return true
	case "create_repository":
		handleCreateRepository(ctx, c, token, body)
		return true
	case "update_repository":
		handleUpdateRepository(ctx, c, token, body)
		return true
	case "upload_chunk":
		handleUploadChunk(ctx, c, token, body)
		return true
	case "agent_delete_many":
		handleAgentDeleteMany(ctx, c, token, body)
		return true
	case "agent_plugins":
		handleAgentPlugins(ctx, c, token, body)
		return true
	case "agent_modify":
		handleAgentModify(ctx, c, token, body)
		return true
	case "agent_status":
		handleAgentStatus(ctx, c, token, body)
		return true
	case "clusters_by_ids":
		handleClustersByIDs(ctx, c, token, body)
		return true
	case "add_cmd":
		handleAddCmd(ctx, c, token, body)
		return true
	case "update_cmd":
		handleUpdateCmd(ctx, c, token, body)
		return true
	case "profile_write", "profile_get", "profile_list":
		handleProfileCompat(ctx, c, token, special, body)
		return true
	case "task_describe":
		handleTaskDescribe(ctx, c, token, body)
		return true
	case "task_list":
		handleTaskList(ctx, c, token, body)
		return true
	case "task_log_describe":
		handleTaskLogDescribe(ctx, c, token, body)
		return true
	case "install_describe":
		handleInstallDescribe(ctx, c, token, body)
		return true
	case "user_search":
		handleUserSearch(ctx, c, token, body)
		return true
	case "user_describe":
		handleUserDescribe(ctx, c, token, body)
		return true
	case "user_modify":
		handleUserModify(ctx, c, token, body)
		return true
	case "modify_user_password":
		handleModifyUserPassword(ctx, c, token, body)
		return true
	case "add_departments":
		handleAddDepartments(ctx, c, token, body)
		return true
	case "cmd_types":
		handleCmdTypes(ctx, c, token, body)
		return true
	case "run_mode":
		// 旧 GetRunMode 返回登录账号模式，不是部署模式；账号密码模式对应 AccountType=2。
		writeLegacyData(c, map[string]any{"mode": map[string]any{"account_type": 2, "LoginURL": ""}})
		return true
	case "create_project":
		handleCreateProject(ctx, c, token, body)
		return true
	case "batch_apply_repositories":
		handleBatchApplyRepositories(ctx, c, token, body)
		return true
	case "create_distribution":
		handleCreateDistribution(ctx, c, token, body)
		return true
	case "permission_check":
		handlePermissionCheck(ctx, c, token, body)
		return true
	case "permission_allow":
		handlePermissionAllow(ctx, c, token)
		return true
	case "favorite_list", "favorite_describe", "favorite_write", "favorite_delete_all":
		handleFavoriteCompat(ctx, c, token, special, body)
		return true
	case "browse_logs":
		handleBrowseLogs(ctx, c, token, body)
		return true
	case "overview":
		handleOverview(ctx, c, token, body)
		return true
	case "clusters_list":
		handleClustersList(ctx, c, token, body)
		return true
	case "os_names":
		handleCatalog(ctx, c, token, body, "os_names")
		return true
	case "kernel_releases":
		handleCatalog(ctx, c, token, body, "kernel_releases")
		return true
	case "repo_list":
		handleRepoListCompat(ctx, c, token, sub, body)
		return true
	case "projects_list":
		handleProjectsList(ctx, c, token, body)
		return true
	case "instances_list":
		handleInstancesList(ctx, c, token, body)
		return true
	case "business_counts":
		handleBusinessCounts(ctx, c, token, body)
		return true
	case "business_add":
		handleBusinessAdd(ctx, c, token, body)
		return true
	case "business_describe":
		handleBusinessDescribe(ctx, c, token, body)
		return true
	case "distribution_nodes":
		handleDistributionNodes(ctx, c, token, body)
		return true
	case "metrics_data":
		handleMetricsData(ctx, c, token, body)
		return true
	case "metrics_series":
		handleMetricsSeries(ctx, c, token, body)
		return true
	case "metrics_tags":
		handleMetricsTags(ctx, c, token, body)
		return true
	case "package_delete":
		handlePackageDelete(ctx, c, token, body)
		return true
	case "package_delete_preview":
		handlePackageDeletePreview(ctx, c, token, body)
		return true
	case "package_delete_confirm":
		handlePackageDeleteConfirm(ctx, c, token, body)
		return true
	case "package_install_preview":
		handlePackageInstallPreview(ctx, c, token, body)
		return true
	case "package_install_confirm":
		handlePackageInstallConfirm(ctx, c, token, body)
		return true
	case "create_storage_node":
		handleCreateStorageNode(ctx, c, token, body)
		return true
	case "storage_node_describe":
		handleStorageNodeDescribe(ctx, c, token, body)
		return true
	case "storage_node_probe":
		handleStorageNodeProbe(ctx, c, token, body)
		return true
	case "update_storage_node":
		handleUpdateStorageNode(ctx, c, token, body)
		return true
	case "register_gpg_key":
		handleRegisterGPGKey(ctx, c, token, body)
		return true
	case "node_artifact_register":
		handleNodeArtifactRegister(ctx, c, token, body)
		return true
	case "node_artifacts_list":
		handleNodeArtifactsList(ctx, c, token, body)
		return true
	case "node_artifact_download":
		handleNodeArtifactDownload(ctx, c, token, body)
		return true
	case "install_source_configure":
		handleInstallSourceConfigure(ctx, c, token, body)
		return true
	case "install_sources_list":
		handleInstallSourcesList(ctx, c, token, body)
		return true
	case "allowlist_upsert":
		handleAllowlistUpsert(ctx, c, token, body)
		return true
	case "allowlists_list":
		handleAllowlistsList(ctx, c, token, body)
		return true
	case "inventory_export":
		handleInventoryExport(ctx, c, token, body)
		return true
	case "inventory_import_preview":
		handleInventoryImportPreview(ctx, c, token, body)
		return true
	case "inventory_import_confirm":
		handleInventoryImportConfirm(ctx, c, token, body)
		return true
	case "repository_node_enroll":
		handleRepositoryNodeEnroll(ctx, c, token, body)
		return true
	}
	return false
}

func firstNonNil(values ...any) any {
	for _, value := range values {
		if value != nil && stringValue(value) != "" {
			return value
		}
	}
	return nil
}

func callLegacyAPI(ctx context.Context, token, method, path string, payload []byte) (map[string]any, error) {
	raw, _, err := fetch(ctx, token, method, path, payload)
	if err != nil {
		return nil, err
	}
	var env struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("unexpected backend response")
	}
	if env.Code != 0 {
		if env.Message == "" {
			env.Message = "backend request failed"
		}
		return nil, fmt.Errorf("%s", env.Message)
	}
	data := map[string]any{}
	if len(env.Data) > 0 {
		_ = json.Unmarshal(env.Data, &data)
	}
	return data, nil
}

func legacySlug(text string) string {
	text = strings.ToLower(strings.TrimSpace(text))
	var builder strings.Builder
	lastDash := false
	for _, char := range text {
		switch {
		case char >= 'a' && char <= 'z', char >= '0' && char <= '9':
			builder.WriteRune(char)
			lastDash = false
		case char == '-' || char == '_' || char == '.':
			builder.WriteRune(char)
			lastDash = false
		default:
			if !lastDash {
				builder.WriteRune('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(builder.String(), "-")
	if out == "" {
		return "repo"
	}
	return out
}

func handleCreateRepository(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	if projectID == 0 {
		writeLegacyError(c, 400002, "project_id is required")
		return
	}
	name := stringValue(firstNonNil(body["name"], body["repo_name"]))
	if name == "" {
		writeLegacyError(c, 400002, "repository name is required")
		return
	}
	format := strings.ToLower(stringValue(body["package_format"]))
	if format != "rpm" && format != "deb" {
		format = "rpm"
	}
	arch := stringValue(body["arch"])
	if arch == "" {
		arch = "x86_64"
	}
	mirrorPath := stringValue(body["mirror_path"])
	if mirrorPath == "" {
		parts := []string{}
		for _, key := range []string{"system_product", "product_version", "name"} {
			if value := stringValue(body[key]); value != "" {
				parts = append(parts, legacySlug(value))
			}
		}
		if len(parts) == 0 {
			parts = []string{legacySlug(name)}
		}
		mirrorPath = "/" + strings.Join(parts, "/")
	}
	payload, _ := json.Marshal(map[string]any{
		"name": name, "package_format": format, "arch": arch, "mirror_path": mirrorPath,
		"description":              stringValue(body["description"]),
		"system_product":           stringValue(body["system_product"]),
		"product_version":          stringValue(body["product_version"]),
		"type":                     legacyRepoType(body["type"]),
		"gpg_policy":               legacyGPGPolicy(body["gpg_policy"]),
		"sync_mode":                legacySyncMode(body["sync_mode"]),
		"bandwidth_limit_bytes":    numberValue(body["bandwidth_limit_bytes"]),
		"max_parallel_downloads":   numberValue(body["max_parallel_downloads"]),
		"metadata_signing_key_ref": stringValue(body["metadata_signing_key_ref"]),
		"allow_upload":             legacyBool(body["allow_upload"]),
		"primary_storage_node_id":  stringValue(body["primary_storage_node_id"]),
	})
	data, err := callLegacyAPI(ctx, token, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%d/repositories", projectID), payload)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	repo, _ := data["repository"].(map[string]any)
	if repo == nil {
		writeLegacyError(c, 500002, "unexpected backend response")
		return
	}
	repositoryID := numberValue(repo["id"])
	if include := stringSlice(body["include_packages"]); len(include) > 0 {
		_ = setLegacyRepositoryFilters(ctx, token, repositoryID, include, nil)
	}
	if exclude := stringSlice(body["exclude_packages"]); len(exclude) > 0 {
		_ = setLegacyRepositoryFilters(ctx, token, repositoryID, nil, exclude)
	}
	if upstream := stringValue(body["upstream_url"]); upstream != "" {
		sourcePayload, _ := json.Marshal(map[string]any{"name": "legacy-upstream", "url": upstream})
		if _, err := callLegacyAPI(ctx, token, http.MethodPost,
			fmt.Sprintf("/api/v1/repositories/%d/sources", repositoryID), sourcePayload); err != nil {
			repo["source_warning"] = err.Error()
		}
	}
	writeLegacyData(c, map[string]any{"repository": oldRepository(repo, body)})
}

func setLegacyRepositoryFilters(ctx context.Context, token string, repositoryID uint64,
	include, exclude []string,
) error {
	payload := map[string]any{}
	if include != nil {
		payload["include_packages"] = include
	}
	if exclude != nil {
		payload["exclude_packages"] = exclude
	}
	raw, _ := json.Marshal(payload)
	_, _, err := fetch(ctx, token, http.MethodPut,
		fmt.Sprintf("/api/v1/repositories/%d/filters", repositoryID), raw)
	return err
}

func oldRepository(repo map[string]any, legacy map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range repo {
		out[key] = value
	}
	out["id"] = stringValue(repo["id"])
	out["repository_id"] = stringValue(repo["id"])
	if out["architecture"] == nil {
		out["architecture"] = repo["arch"]
	}
	if out["type"] == nil {
		out["type"] = legacy["type"]
	}
	if out["upstream_url"] == nil {
		out["upstream_url"] = legacy["upstream_url"]
	}
	if out["system_product"] == nil {
		out["system_product"] = legacy["system_product"]
	}
	if out["product_version"] == nil {
		out["product_version"] = legacy["product_version"]
	}
	return out
}

func handleUpdateRepository(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	repositoryID := numberValue(firstNonNil(body["repository_id"], body["id"]))
	if repositoryID == 0 {
		writeLegacyError(c, 400002, "repository_id is required")
		return
	}
	payload := map[string]any{}
	for _, key := range []string{"name", "description", "status", "system_product", "product_version",
		"bandwidth_limit_bytes", "max_parallel_downloads", "metadata_signing_key_ref"} {
		if value, ok := body[key]; ok {
			payload[key] = value
		}
	}
	if value, ok := body["type"]; ok {
		payload["type"] = legacyRepoType(value)
	}
	if value, ok := body["gpg_policy"]; ok {
		payload["gpg_policy"] = legacyGPGPolicy(value)
	}
	if value, ok := body["sync_mode"]; ok {
		payload["sync_mode"] = legacySyncMode(value)
	}
	if value, ok := body["allow_upload"]; ok {
		payload["allow_upload"] = legacyBool(value)
	}
	if value, ok := body["primary_storage_node_id"]; ok {
		payload["primary_storage_node_id"] = stringValue(value)
	}
	if _, ok := payload["status"]; !ok {
		if enabled, ok := body["enabled"].(bool); ok {
			if enabled {
				payload["status"] = "enabled"
			} else {
				payload["status"] = "disabled"
			}
		}
	}
	if len(payload) == 0 {
		proxyAndTransform(ctx, c, token, "GET", fmt.Sprintf("/api/v1/repositories/%d", repositoryID),
			nil, "", false, nil)
		return
	}
	raw, _ := json.Marshal(payload)
	data, err := callLegacyAPI(ctx, token, http.MethodPatch,
		fmt.Sprintf("/api/v1/repositories/%d", repositoryID), raw)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	repo, _ := data["repository"].(map[string]any)
	writeLegacyData(c, map[string]any{"repository": oldRepository(repo, body)})
}

func handleUploadChunk(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	uploadID := numberValue(body["upload_id"])
	if uploadID == 0 {
		writeLegacyError(c, 400002, "upload_id is required")
		return
	}
	upload, err := dao.NewRepositoryUploadRepository().Get(ctx, uploadID)
	if err != nil {
		writeLegacyError(c, 404001, "upload not found")
		return
	}
	index := numberValue(body["chunk_index"])
	if index == 0 {
		offset := numberValue(body["offset"])
		chunkSize := upload.ChunkSize
		if chunkSize <= 0 {
			chunkSize = 1
		}
		index = offset / uint64(chunkSize)
	}
	data, err := legacyBytes(body["data"])
	if err != nil {
		writeLegacyError(c, 400003, "invalid chunk data")
		return
	}
	path := fmt.Sprintf("/api/v1/repositories/%d/uploads/%d/chunks/%d",
		upload.RepositoryID, uploadID, index)
	raw, _, err := fetchWithHeaders(ctx, http.MethodPut, path, data, map[string]string{
		"Authorization": "Bearer " + token, "Content-Type": "application/octet-stream",
	})
	if err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	var env struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		writeLegacyError(c, 500002, "unexpected backend response")
		return
	}
	if env.Code != 0 {
		writeLegacyError(c, 500003, env.Message)
		return
	}
	var result map[string]any
	_ = json.Unmarshal(env.Data, &result)
	writeLegacyData(c, result)
}

func legacyBytes(value any) ([]byte, error) {
	switch typed := value.(type) {
	case string:
		if typed == "" {
			return nil, nil
		}
		if raw, err := base64.StdEncoding.DecodeString(typed); err == nil {
			return raw, nil
		}
		return base64.RawStdEncoding.DecodeString(typed)
	case []any:
		out := make([]byte, 0, len(typed))
		for _, item := range typed {
			out = append(out, byte(numberValue(item)))
		}
		return out, nil
	}
	return nil, fmt.Errorf("unsupported chunk data")
}

func handleAgentDeleteMany(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	ids := uintSlice(body["agent_ids"])
	if len(ids) == 0 {
		for _, key := range []string{"asset_ids", "instance_ids"} {
			for _, item := range anySlice(body[key]) {
				if id := numberValue(item); id > 0 {
					ids = append(ids, id)
				}
			}
		}
	}
	for _, item := range anySlice(body["ips"]) {
		if row, err := dao.NewAgentRepository().GetByIP(ctx, stringValue(item)); err == nil {
			ids = append(ids, row.ID)
		}
	}
	if len(ids) == 0 {
		writeLegacyData(c, map[string]any{"deleted": 0})
		return
	}
	projectID := uint64(0)
	if row, err := dao.NewAgentRepository().GetByID(ctx, ids[0]); err == nil {
		projectID = row.ProjectID
	}
	if projectID == 0 {
		projectID = 1
	}
	payload, _ := json.Marshal(map[string]any{"agent_ids": ids})
	data, err := callLegacyAPI(ctx, token, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%d/agents/batch-delete", projectID), payload)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	writeLegacyData(c, data)
}

func handleAgentPlugins(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	agentID := lookupAgentID(ctx, body)
	if agentID == 0 {
		writeLegacyError(c, 400003, "agent_id or ip is required")
		return
	}
	proxyAndTransform(ctx, c, token, "GET", fmt.Sprintf("/api/v1/agents/%d/plugins", agentID),
		nil, "plugins", false, nil)
}

func handleAgentModify(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	agentID := lookupAgentID(ctx, body)
	if agentID == 0 {
		writeLegacyError(c, 400003, "instance_id is required")
		return
	}
	payload := map[string]any{}
	for _, key := range []string{"hostname", "ip", "sn", "asset_id", "os_name", "os_kernel",
		"server_sub_type", "maintainer", "maintainer_bak", "business", "operation_product"} {
		if value, ok := body[key]; ok && stringValue(value) != "" {
			payload[key] = value
		}
	}
	if value, ok := body["os_name_version"]; ok {
		payload["os_version_id"] = value
	}
	raw, _ := json.Marshal(payload)
	data, err := callLegacyAPI(ctx, token, http.MethodPatch,
		fmt.Sprintf("/api/v1/agents/%d/asset", agentID), raw)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	if agent, ok := data["agent"].(map[string]any); ok {
		data["instance"] = oldInstanceDetail(ctx, agent)
	}
	writeLegacyData(c, data)
}

func handleAgentStatus(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	agentID := lookupAgentID(ctx, body)
	if agentID == 0 {
		sn := stringValue(body["sn"])
		if sn != "" {
			if rows, _, err := dao.NewAgentRepository().List(ctx, 1, 20, "", sn); err == nil {
				for _, row := range rows {
					if strings.EqualFold(strings.TrimSpace(row.SN), sn) {
						agentID = row.ID
						break
					}
				}
			}
		}
	}
	if agentID == 0 {
		writeLegacyError(c, 400003, "sn or instance_id is required")
		return
	}
	status := legacyAgentStatus(body["status"])
	payload, _ := json.Marshal(map[string]any{"status": status})
	data, err := callLegacyAPI(ctx, token, http.MethodPatch,
		fmt.Sprintf("/api/v1/agents/%d/status", agentID), payload)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	writeLegacyData(c, data)
}

func legacyAgentStatus(value any) string {
	text := strings.ToLower(stringValue(value))
	text = strings.TrimPrefix(text, "instance_status_")
	switch text {
	case "allowed", "online", "normal", "1":
		return "allowed"
	case "blocked", "banned", "0":
		return "blocked"
	}
	if numberValue(value) == 1 {
		return "allowed"
	}
	if numberValue(value) == 2 {
		return "blocked"
	}
	return text
}

func handleClustersByIDs(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	wanted := map[uint64]bool{}
	for _, item := range anySlice(body["ids"]) {
		if id := numberValue(item); id > 0 {
			wanted[id] = true
		}
	}
	projects, err := visibleProjects(ctx, token)
	if err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	clusters := make([]any, 0)
	for _, project := range projects {
		projectID := numberValue(project["id"])
		if projectID == 0 {
			continue
		}
		data, err := callLegacyAPI(ctx, token, http.MethodGet,
			fmt.Sprintf("/api/v1/projects/%d/clusters", projectID), nil)
		if err != nil {
			continue
		}
		for _, item := range anySlice(data["list"]) {
			row, _ := item.(map[string]any)
			if row == nil {
				continue
			}
			id := numberValue(row["id"])
			if len(wanted) > 0 && !wanted[id] {
				continue
			}
			row["cluster_id"] = id
			row["project_id"] = projectID
			clusters = append(clusters, row)
		}
	}
	names := make([]any, 0, len(clusters))
	for _, item := range clusters {
		row, _ := item.(map[string]any)
		names = append(names, map[string]any{"id": row["id"], "name": row["name"]})
	}
	writeLegacyData(c, map[string]any{"list": clusters, "clusters": clusters, "names": names})
}

func handleBusinessCounts(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projects, err := visibleProjects(ctx, token)
	if err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	all := make([]any, 0)
	for _, project := range projects {
		projectID := numberValue(project["id"])
		if projectID == 0 {
			continue
		}
		values := url.Values{}
		if value := stringValue(body["business_level1_name"]); value != "" {
			values.Set("level1", value)
		}
		if value := stringValue(body["business_level2_name"]); value != "" {
			values.Set("level2", value)
		}
		if list := stringSlice(body["business_level3_name_list"]); len(list) > 0 {
			values.Set("level3", strings.Join(list, ","))
		}
		data, err := callLegacyAPI(ctx, token, http.MethodGet,
			fmt.Sprintf("/api/v1/projects/%d/business-instance-counts?%s", projectID, values.Encode()), nil)
		if err != nil {
			continue
		}
		for _, item := range anySlice(data["list"]) {
			row, _ := item.(map[string]any)
			if row == nil {
				continue
			}
			row["project_id"] = projectID
			row["business_level1_name"] = row["business_level1"]
			row["business_level2_name"] = row["business_level2"]
			row["business_level3_name"] = row["business_level3"]
			all = append(all, row)
		}
	}
	writeLegacyData(c, map[string]any{"list": all, "business_counts": all})
}

func handleAddCmd(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	if projectID == 0 {
		writeLegacyError(c, 400002, "project_id is required")
		return
	}
	content := stringValue(firstNonNil(body["content"], body["cmd_template"]))
	payload, _ := json.Marshal(map[string]any{
		"type": stringValue(body["type"]), "domain": stringValue(body["domain"]),
		"title": stringValue(body["title"]), "detail": stringValue(body["detail"]),
		"content": content, "params": legacyCommandParams(body["params"]),
		"timeout_sec": numberValue(firstNonNil(body["timeout_sec"], body["timeout"])),
	})
	data, err := callLegacyAPI(ctx, token, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%d/commands", projectID), payload)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	command, _ := data["command"].(map[string]any)
	writeLegacyData(c, map[string]any{"id": command["id"], "command": command})
}

func handleUpdateCmd(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	commandID := numberValue(firstNonNil(body["command_id"], body["cmd_id"], body["id"]))
	if commandID == 0 {
		writeLegacyError(c, 400002, "command id is required")
		return
	}
	content := stringValue(firstNonNil(body["content"], body["cmd_template"]))
	payload, _ := json.Marshal(map[string]any{
		"title": stringValue(body["title"]), "detail": stringValue(body["detail"]),
		"content": content, "params": legacyCommandParams(body["params"]),
		"timeout_sec": numberValue(firstNonNil(body["timeout_sec"], body["timeout"])),
	})
	data, err := callLegacyAPI(ctx, token, http.MethodPatch,
		fmt.Sprintf("/api/v1/commands/%d", commandID), payload)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	command, _ := data["command"].(map[string]any)
	writeLegacyData(c, map[string]any{"id": commandID, "command": command})
}

func legacyCommandParams(value any) []map[string]any {
	out := make([]map[string]any, 0)
	for _, item := range anySlice(value) {
		row, _ := item.(map[string]any)
		if row == nil {
			continue
		}
		required := false
		switch typed := row["required"].(type) {
		case bool:
			required = typed
		}
		if _, ok := row["required"]; !ok {
			if need, ok := row["need"].(bool); ok {
				required = need
			}
		}
		options := stringSlice(firstNonNil(row["options"], row["values"]))
		out = append(out, map[string]any{
			"name": stringValue(row["name"]), "type": stringValue(row["type"]),
			"required": required, "default": stringValue(row["default"]),
			"describe": stringValue(row["describe"]), "options": options,
		})
	}
	return out
}

func handleProfileCompat(ctx context.Context, c *app.RequestContext, token, special string, body map[string]any) {
	rt := route{Method: http.MethodPost, Path: "/api/v1/projects/{project_id}/upstream-profiles"}
	switch special {
	case "profile_write":
		if profileID := stringValue(firstNonNil(body["profile_id"], body["upstream_profile_id"])); profileID != "" {
			rt.Method = http.MethodPatch
			rt.Path = "/api/v1/upstream-profiles/{profile_id}"
			body["profile_id"] = profileID
		} else {
			rt.Path = "/api/v1/projects/{project_id}/upstream-profiles"
		}
	case "profile_get":
		rt.Method, rt.Path = http.MethodGet, "/api/v1/upstream-profiles/{profile_id}"
	case "profile_list":
		rt.Method, rt.Path = http.MethodGet, "/api/v1/projects/{project_id}/upstream-profiles"
		rt.ListKey = "profiles"
	}
	proxyRoute(ctx, c, token, rt, body, func(data map[string]any) map[string]any {
		if row, ok := data["profile"].(map[string]any); ok {
			transformProfile(row)
		}
		if list, ok := data["list"].([]any); ok {
			for _, item := range list {
				if row, ok := item.(map[string]any); ok {
					transformProfile(row)
				}
			}
		}
		return data
	})
}

func transformProfile(row map[string]any) {
	for _, key := range []string{"include_packages", "exclude_packages",
		"supported_versions", "supported_architectures"} {
		raw, ok := row[key].(string)
		if !ok {
			continue
		}
		var values []string
		if json.Unmarshal([]byte(raw), &values) == nil && values != nil {
			row[key] = values
		} else {
			row[key] = []string{}
		}
	}
	row["upstream_profile_id"] = stringValue(row["id"])
	row["builtin"] = row["builtin"] == true
}

func oldTask(task *model.RepositoryTask) map[string]any {
	if task == nil {
		return map[string]any{}
	}
	return map[string]any{
		"id": strconv.FormatUint(task.ID, 10), "repository_id": strconv.FormatUint(task.RepositoryID, 10),
		"project_id": task.ProjectID, "storage_node_id": strconv.FormatUint(task.StorageNodeID, 10),
		"type": legacyTaskTypeNumber(task.Type), "status": legacyTaskStatusNumber(task.Status),
		"summary": task.Summary, "total": task.Total, "succeeded": task.Succeeded, "failed": task.Failed,
		"created_at":  task.CreatedAt.Format(time.RFC3339),
		"finished_at": task.FinishedAt.Format(time.RFC3339),
	}
}

func legacyTaskTypeNumber(kind string) int {
	kind = strings.TrimPrefix(strings.ToLower(kind), "repository_")
	switch kind {
	case "sync":
		return 1
	case "upload":
		return 2
	case "delete_package":
		return 3
	case "rebuild_metadata":
		return 4
	case "delete_repository":
		return 5
	case "publish":
		return 6
	case "validate":
		return 7
	case "distribute":
		return 8
	case "migrate", "migrate_repository":
		return 9
	case "node_install":
		return 10
	case "package_install":
		return 11
	case "inventory_import":
		return 12
	}
	return 0
}

func legacyTaskStatusNumber(status string) int {
	switch strings.ToLower(status) {
	case "pending":
		return 1
	case "running":
		return 2
	case "cancel_requested":
		return 3
	case "canceled", "cancelled":
		return 4
	case "success":
		return 5
	case "failed":
		return 6
	case "partial_success":
		return 7
	}
	return 0
}

func handleTaskDescribe(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	taskID := numberValue(firstNonNil(body["task_id"], body["id"]))
	if taskID == 0 {
		writeLegacyError(c, 400002, "task_id is required")
		return
	}
	task, err := dao.NewTaskRepository().GetByID(ctx, taskID)
	if err != nil {
		writeLegacyError(c, 404006, "task not found")
		return
	}
	if task.RepositoryID > 0 {
		proxyAndTransform(ctx, c, token, http.MethodGet,
			fmt.Sprintf("/api/v1/repositories/%d/tasks/%d", task.RepositoryID, taskID), nil, "", false, nil)
		return
	}
	if task.ProjectID > 0 {
		if _, err := callLegacyAPI(ctx, token, http.MethodGet,
			fmt.Sprintf("/api/v1/projects/%d/profile", task.ProjectID), nil); err != nil {
			writeLegacyError(c, 500003, err.Error())
			return
		}
	}
	writeLegacyData(c, map[string]any{"task": oldTask(task)})
}

func handleTaskList(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	repositoryID := numberValue(body["repository_id"])
	if repositoryID > 0 {
		page := numberValue(body["page"])
		if page == 0 {
			page = 1
		}
		pageSize := numberValue(body["page_size"])
		if pageSize == 0 {
			pageSize = 20
		}
		values := url.Values{}
		values.Set("page", strconv.FormatUint(page, 10))
		values.Set("page_size", strconv.FormatUint(pageSize, 10))
		data, err := callLegacyAPI(ctx, token, http.MethodGet,
			fmt.Sprintf("/api/v1/repositories/%d/tasks?%s", repositoryID, values.Encode()), nil)
		if err != nil {
			writeLegacyError(c, 500003, err.Error())
			return
		}
		writeLegacyData(c, map[string]any{
			"list": data["list"], "tasks": data["list"], "page_response": data["page_response"],
		})
		return
	}
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	if projectID == 0 {
		writeLegacyError(c, 400002, "repository_id or project_id is required")
		return
	}
	if _, err := callLegacyAPI(ctx, token, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%d/profile", projectID), nil); err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	page := numberValue(body["page"])
	if page == 0 {
		page = 1
	}
	pageSize := numberValue(body["page_size"])
	if pageSize == 0 {
		pageSize = 20
	}
	var rows []*model.RepositoryTask
	query := db.GetDB().WithContext(ctx).Where("project_id = ?", projectID)
	var total int64
	if err := query.Model(&model.RepositoryTask{}).Count(&total).Error; err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	if err := query.Order("id DESC").Offset(int((page - 1) * pageSize)).Limit(int(pageSize)).
		Find(&rows).Error; err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	list := make([]any, 0, len(rows))
	for _, row := range rows {
		list = append(list, oldTask(row))
	}
	writeLegacyData(c, map[string]any{
		"list": list, "tasks": list,
		"page_response": map[string]any{"count": total, "page_number": page, "page_size": pageSize},
	})
}

func handleTaskLogDescribe(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	repositoryID := numberValue(body["repository_id"])
	taskID := numberValue(firstNonNil(body["task_id"], body["id"]))
	if repositoryID == 0 {
		repositoryID = lookupRepositoryID(ctx, body)
	}
	if repositoryID == 0 || taskID == 0 {
		writeLegacyError(c, 400002, "repository_id and task_id are required")
		return
	}
	data, err := callLegacyAPI(ctx, token, http.MethodGet,
		fmt.Sprintf("/api/v1/repositories/%d/tasks/%d/logs", repositoryID, taskID), nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	rows := anySlice(data["list"])
	summary := ""
	createdAt := ""
	if len(rows) > 0 {
		if first, ok := rows[0].(map[string]any); ok {
			summary = stringValue(first["message"])
			createdAt = stringValue(first["created_at"])
		}
	}
	writeLegacyData(c, map[string]any{"task_log": map[string]any{
		"task_id": strconv.FormatUint(taskID, 10), "line_count": len(rows),
		"summary": summary, "created_at": createdAt,
	}})
}

func handleInstallDescribe(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	installID := numberValue(firstNonNil(body["install_id"], body["task_id"], body["id"]))
	if installID == 0 {
		writeLegacyError(c, 400002, "install_id is required")
		return
	}
	data, err := callLegacyAPI(ctx, token, http.MethodGet,
		fmt.Sprintf("/api/v1/ops-tasks/%d", installID), nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	if task, ok := data["task"]; ok {
		data["install"] = task
	}
	writeLegacyData(c, data)
}

func handleUserSearch(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	values := url.Values{}
	values.Set("keyword", stringValue(body["keyword"]))
	values.Set("page", "1")
	values.Set("page_size", "200")
	data, err := callLegacyAPI(ctx, token, http.MethodGet, "/api/v1/users?"+values.Encode(), nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	users := make([]any, 0)
	for _, item := range anySlice(data["list"]) {
		row, _ := item.(map[string]any)
		if row != nil {
			users = append(users, oldUser(row))
		}
	}
	writeLegacyData(c, map[string]any{"list": users, "users": users})
}

func handleUserDescribe(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	userID := numberValue(firstNonNil(body["user_id"], body["id"]))
	if userID == 0 {
		writeLegacyError(c, 400002, "user id is required")
		return
	}
	data, err := callLegacyAPI(ctx, token, http.MethodGet,
		fmt.Sprintf("/api/v1/users/%d", userID), nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	row, _ := data["user"].(map[string]any)
	writeLegacyData(c, oldUser(row))
}

func handleUserModify(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	userID := numberValue(firstNonNil(body["user_id"], body["id"]))
	if userID == 0 {
		writeLegacyError(c, 400002, "user id is required")
		return
	}
	payload := map[string]any{}
	if value, ok := body["display_name"]; ok && stringValue(value) != "" {
		payload["display_name"] = value
	}
	if value, ok := body["username"]; ok && stringValue(value) != "" {
		payload["username"] = value
	}
	if value, ok := body["is_super_admin"]; ok {
		payload["is_super_admin"] = value
	}
	if value, ok := body["status"]; ok {
		payload["status"] = value
	}
	raw, _ := json.Marshal(payload)
	data, err := callLegacyAPI(ctx, token, http.MethodPatch,
		fmt.Sprintf("/api/v1/users/%d", userID), raw)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	row, _ := data["user"].(map[string]any)
	writeLegacyData(c, oldUser(row))
}

func handleModifyUserPassword(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	newPassword := stringValue(firstNonNil(body["new_password"], body["new_pwd"]))
	if newPassword == "" {
		writeLegacyError(c, 400002, "new_pwd is required")
		return
	}
	if oldPassword := stringValue(body["old_password"]); oldPassword != "" {
		payload, _ := json.Marshal(map[string]any{
			"old_password": oldPassword, "new_password": newPassword,
		})
		if _, err := callLegacyAPI(ctx, token, http.MethodPost, "/api/v1/auth/password", payload); err != nil {
			writeLegacyError(c, 500003, err.Error())
			return
		}
		writeLegacyData(c, map[string]any{})
		return
	}
	loginName := stringValue(firstNonNil(body["login_name"], body["username"]))
	if loginName == "" {
		writeLegacyError(c, 400002, "login_name is required")
		return
	}
	values := url.Values{}
	values.Set("keyword", loginName)
	values.Set("page", "1")
	values.Set("page_size", "50")
	data, err := callLegacyAPI(ctx, token, http.MethodGet, "/api/v1/users?"+values.Encode(), nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	var userID uint64
	for _, item := range anySlice(data["list"]) {
		row, _ := item.(map[string]any)
		if row != nil && strings.EqualFold(stringValue(row["username"]), loginName) {
			userID = numberValue(row["id"])
			break
		}
	}
	if userID == 0 {
		writeLegacyError(c, 404005, "user not found")
		return
	}
	payload, _ := json.Marshal(map[string]any{"new_password": newPassword})
	if _, err := callLegacyAPI(ctx, token, http.MethodPost,
		fmt.Sprintf("/api/v1/users/%d/password", userID), payload); err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	writeLegacyData(c, map[string]any{})
}

func handleAddDepartments(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	items := anySlice(body["dept_list"])
	if len(items) == 0 {
		writeLegacyData(c, map[string]any{})
		return
	}
	created := 0
	for _, item := range items {
		row, _ := item.(map[string]any)
		if row == nil || stringValue(row["dept_name"]) == "" {
			continue
		}
		payload, _ := json.Marshal(map[string]any{
			"name": stringValue(row["dept_name"]), "parent_id": numberValue(row["bg_id"]), "level": 1,
		})
		if _, err := callLegacyAPI(ctx, token, http.MethodPost, "/api/v1/departments", payload); err == nil {
			created++
		}
	}
	writeLegacyData(c, map[string]any{"created": created})
}

func handleCmdTypes(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	projects := []map[string]any{}
	if projectID > 0 {
		projects = append(projects, map[string]any{"id": projectID})
	} else {
		visible, err := visibleProjects(ctx, token)
		if err != nil {
			writeLegacyError(c, 500001, err.Error())
			return
		}
		projects = visible
	}
	seen := map[string]bool{}
	types := make([]any, 0)
	for _, project := range projects {
		id := numberValue(project["id"])
		if id == 0 {
			continue
		}
		data, err := callLegacyAPI(ctx, token, http.MethodGet,
			fmt.Sprintf("/api/v1/projects/%d/command-types", id), nil)
		if err != nil {
			continue
		}
		for _, item := range anySlice(data["list"]) {
			key := stringValue(item)
			if row, ok := item.(map[string]any); ok {
				key = stringValue(row["type"]) + "|" + stringValue(row["domain"])
			}
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			types = append(types, item)
		}
	}
	writeLegacyData(c, map[string]any{"list": types, "cmd_types": types})
}

func handleCreateProject(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	payload, _ := json.Marshal(map[string]any{
		"name": stringValue(body["name"]), "en_name": stringValue(body["en_name"]),
		"description": stringValue(body["description"]),
	})
	data, err := callLegacyAPI(ctx, token, http.MethodPost, "/api/v1/projects", payload)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	project, _ := data["project"].(map[string]any)
	projectID := numberValue(project["id"])
	if projectID > 0 {
		if enName, organization := stringValue(body["en_name"]), stringValue(body["organization"]); enName != "" || organization != "" {
			profile, _ := json.Marshal(map[string]any{"en_name": enName, "organization": organization})
			if _, err := callLegacyAPI(ctx, token, http.MethodPatch,
				fmt.Sprintf("/api/v1/projects/%d/profile", projectID), profile); err == nil {
				if updated, ok := project["en_name"]; !ok || updated == "" {
					project["en_name"] = enName
				}
				project["organization"] = organization
			}
		}
	}
	writeLegacyData(c, map[string]any{"id": projectID, "project": project})
}

func handleBatchApplyRepositories(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	items := anySlice(body["items"])
	if len(items) == 0 {
		writeLegacyData(c, map[string]any{"list": []any{}, "results": []any{}})
		return
	}
	projectID := numberValue(body["project_id"])
	converted := make([]map[string]any, 0, len(items))
	for _, item := range items {
		row, _ := item.(map[string]any)
		if row == nil {
			continue
		}
		spec, _ := row["spec"].(map[string]any)
		if spec == nil {
			spec = row
		}
		if projectID == 0 {
			projectID = numberValue(spec["project_id"])
		}
		name := stringValue(spec["name"])
		if name == "" {
			continue
		}
		arch := stringValue(spec["arch"])
		if arch == "" {
			arch = "x86_64"
		}
		mirrorPath := stringValue(spec["mirror_path"])
		if mirrorPath == "" {
			mirrorPath = "/batch/" + legacySlug(name)
		}
		converted = append(converted, map[string]any{
			"name": name, "arch": arch, "package_format": "rpm", "mirror_path": mirrorPath,
			"description":              stringValue(spec["description"]),
			"system_product":           stringValue(spec["system_product"]),
			"product_version":          stringValue(spec["product_version"]),
			"type":                     legacyRepoType(spec["type"]),
			"gpg_policy":               legacyGPGPolicy(spec["gpg_policy"]),
			"sync_mode":                legacySyncMode(spec["sync_mode"]),
			"bandwidth_limit_bytes":    numberValue(spec["bandwidth_limit_bytes"]),
			"max_parallel_downloads":   numberValue(spec["max_parallel_downloads"]),
			"metadata_signing_key_ref": stringValue(spec["metadata_signing_key_ref"]),
			"allow_upload":             legacyBool(spec["allow_upload"]),
			"primary_storage_node_id":  stringValue(spec["primary_storage_node_id"]),
		})
	}
	if projectID == 0 {
		writeLegacyError(c, 400002, "project_id is required in items[].spec")
		return
	}
	payload, _ := json.Marshal(map[string]any{"items": converted})
	data, err := callLegacyAPI(ctx, token, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%d/repositories/batch-apply", projectID), payload)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	results := make([]any, 0)
	for index, item := range anySlice(data["list"]) {
		results = append(results, map[string]any{
			"input_index": index, "operation": "apply", "repository": item,
		})
	}
	writeLegacyData(c, map[string]any{
		"list": data["list"], "failures": data["failures"], "results": results,
	})
}

func handleCreateDistribution(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	repositoryID := numberValue(body["repository_id"])
	if repositoryID == 0 {
		writeLegacyError(c, 400002, "repository_id is required")
		return
	}
	agentIDs := uintSlice(firstNonNil(body["agent_ids"], body["target_agent_ids"]))
	for _, item := range anySlice(body["target_ips"]) {
		ip := stringValue(item)
		if row, err := dao.NewAgentRepository().GetByIP(ctx, ip); err == nil {
			agentIDs = append(agentIDs, row.ID)
		}
	}
	if len(agentIDs) == 0 {
		writeLegacyError(c, 400002, "target_ips or agent_ids is required")
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"agent_ids": agentIDs, "revision": stringValue(firstNonNil(body["revision_id"], body["revision"])),
	})
	data, err := callLegacyAPI(ctx, token, http.MethodPost,
		fmt.Sprintf("/api/v1/repositories/%d/distributions", repositoryID), payload)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	list := anySlice(data["list"])
	distributions := anySlice(data["distributions"])
	if len(distributions) == 0 {
		distributions = list
	}
	writeLegacyData(c, map[string]any{"list": list, "distributions": distributions})
}

func handlePermissionCheck(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	path := stringValue(firstNonNil(body["path"], body["request_path"]))
	if path == "" {
		writeLegacyError(c, 400002, "request_path is required")
		return
	}
	data, err := callLegacyAPI(ctx, token, http.MethodGet,
		"/api/v1/permissions/check?path="+url.QueryEscape(path), nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	allowed, _ := data["allowed"].(bool)
	writeLegacyData(c, map[string]any{"ok": allowed, "allowed": allowed})
}

func handlePermissionAllow(ctx context.Context, c *app.RequestContext, token string) {
	data, err := callLegacyAPI(ctx, token, http.MethodGet, "/api/v1/permissions/allow", nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	paths, _ := data["list"].([]any)
	texts := make([]string, 0, len(paths))
	for _, item := range paths {
		if text := stringValue(item); text != "" {
			texts = append(texts, text)
		}
	}
	writeLegacyData(c, map[string]any{
		"list": paths, "auth_paths": texts, "permission_paths": texts,
	})
}

func handleFavoriteCompat(ctx context.Context, c *app.RequestContext, token, special string, body map[string]any) {
	switch special {
	case "favorite_write":
		pageKey := stringValue(firstNonNil(body["page_key"], body["pageKey"]))
		if pageKey == "" {
			writeLegacyError(c, 400002, "page_key is required")
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"page_key": pageKey, "value": stringValue(firstNonNil(body["json_value_str"], body["value"])),
		})
		if _, err := callLegacyAPI(ctx, token, http.MethodPut, "/api/v1/favorites", payload); err != nil {
			writeLegacyError(c, 500003, err.Error())
			return
		}
		writeLegacyData(c, map[string]any{})
	case "favorite_delete_all":
		data, err := callLegacyAPI(ctx, token, http.MethodDelete, "/api/v1/favorites/all", nil)
		if err != nil {
			writeLegacyError(c, 500003, err.Error())
			return
		}
		writeLegacyData(c, data)
	case "favorite_describe":
		pageKey := stringValue(firstNonNil(body["page_key"], body["pageKey"]))
		if pageKey == "" {
			writeLegacyError(c, 400002, "page_key is required")
			return
		}
		data, err := callLegacyAPI(ctx, token, http.MethodGet, "/api/v1/favorites", nil)
		if err != nil {
			writeLegacyError(c, 500003, err.Error())
			return
		}
		for _, item := range anySlice(data["list"]) {
			row, _ := item.(map[string]any)
			if row != nil && stringValue(row["page_key"]) == pageKey {
				writeLegacyData(c, map[string]any{"favorites": map[string]any{
					"page_key": pageKey, "json_value_str": stringValue(row["value"]),
				}})
				return
			}
		}
		writeLegacyData(c, map[string]any{"favorites": map[string]any{
			"page_key": pageKey, "json_value_str": "",
		}})
	default: // favorite_list
		data, err := callLegacyAPI(ctx, token, http.MethodGet, "/api/v1/favorites", nil)
		if err != nil {
			writeLegacyError(c, 500003, err.Error())
			return
		}
		favorites := make([]any, 0)
		for _, item := range anySlice(data["list"]) {
			row, _ := item.(map[string]any)
			if row == nil {
				continue
			}
			favorites = append(favorites, map[string]any{
				"page_key": row["page_key"], "json_value_str": stringValue(row["value"]),
			})
		}
		writeLegacyData(c, map[string]any{"list": favorites, "favorites": favorites})
	}
}

func handleBrowseLogs(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	page := numberValue(body["page"])
	if page == 0 {
		page = 1
	}
	pageSize := numberValue(body["page_size"])
	if pageSize == 0 {
		pageSize = 20
	}
	values := url.Values{}
	keyword := stringValue(body["keyword"])
	if keyword == "" {
		keyword = stringValue(body["staff_name"])
	}
	values.Set("keyword", keyword)
	if path := stringValue(body["path"]); path != "" {
		values.Set("path", path)
	}
	values.Set("page", strconv.FormatUint(page, 10))
	values.Set("page_size", strconv.FormatUint(pageSize, 10))
	data, err := callLegacyAPI(ctx, token, http.MethodGet,
		"/api/v1/audit/logs?"+values.Encode(), nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	rows := make([]any, 0, len(anySlice(data["list"])))
	for _, item := range anySlice(data["list"]) {
		row, _ := item.(map[string]any)
		if row == nil {
			continue
		}
		rows = append(rows, map[string]any{
			"created_at": row["created_at"], "staff_name": row["username"],
			"permission_name": row["action"], "request_path": row["path"],
			"operation_type": 0, "http_headers": "", "http_body": "",
			"keyword": row["keyword"], "ip": row["ip"], "method": row["method"],
		})
	}
	writeLegacyData(c, map[string]any{
		"data": rows, "list": rows,
		"page_response": map[string]any{
			"count": data["total"], "page_number": page, "page_size": pageSize,
		},
	})
}

func handleOverview(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	if projectID == 0 {
		writeLegacyError(c, 400002, "project_id is required")
		return
	}
	data, err := callLegacyAPI(ctx, token, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%d/overview", projectID), nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	writeLegacyData(c, map[string]any{
		"machine_count":                  data["machine_count"],
		"physical_machine_count":         data["physical_machine_count"],
		"virtual_machine_count":          data["virtual_machine_count"],
		"physical_agent_installed_count": data["physical_agent_installed_count"],
		"virtual_agent_installed_count":  data["virtual_agent_installed_count"],
		"agent_installed_count":          data["agent_installed_count"],
		"init_count":                     data["agent_missing_count"],
		"online_count":                   data["online_count"],
		"offline_count":                  data["offline_count"],
	})
}

func handleCatalog(ctx context.Context, c *app.RequestContext, token string, body map[string]any, key string) {
	projectID := numberValue(body["project_id"])
	var values url.Values
	if projectID > 0 {
		values = url.Values{}
		values.Set("project_id", strconv.FormatUint(projectID, 10))
	}
	path := "/api/v1/catalogs/os-names"
	if key == "kernel_releases" {
		path = "/api/v1/catalogs/kernel-releases"
	}
	if values != nil {
		path += "?" + values.Encode()
	}
	data, err := callLegacyAPI(ctx, token, http.MethodGet, path, nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	writeLegacyData(c, map[string]any{"list": data["list"], key: data["list"]})
}

func handleRepoListCompat(ctx context.Context, c *app.RequestContext, token, sub string, body map[string]any) {
	repositoryID := numberValue(body["repository_id"])
	if repositoryID == 0 {
		repositoryID = lookupRepositoryID(ctx, body)
	}
	if repositoryID == 0 {
		writeLegacyError(c, 400002, "repository_id is required")
		return
	}
	if _, err := callLegacyAPI(ctx, token, http.MethodGet,
		fmt.Sprintf("/api/v1/repositories/%d", repositoryID), nil); err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	paths := map[string]string{
		"packages":      fmt.Sprintf("/api/v1/repositories/%d/packages?page=1&page_size=1000", repositoryID),
		"quarantine":    fmt.Sprintf("/api/v1/repositories/%d/quarantine", repositoryID),
		"gpg_keys":      fmt.Sprintf("/api/v1/repositories/%d/gpg-keys", repositoryID),
		"preflight":     fmt.Sprintf("/api/v1/repositories/%d/preflight", repositoryID),
		"distributions": fmt.Sprintf("/api/v1/repositories/%d/distributions?page=1&page_size=1000", repositoryID),
	}
	path, ok := paths[sub]
	if !ok {
		writeLegacyError(c, 501001, "unknown repo list sub "+sub)
		return
	}
	data, err := callLegacyAPI(ctx, token, http.MethodGet, path, nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	converted := make([]any, 0)
	for _, item := range anySlice(data["list"]) {
		row, _ := item.(map[string]any)
		if row == nil {
			continue
		}
		switch sub {
		case "packages":
			converted = append(converted, oldPackageRow(row, repositoryID))
		case "quarantine":
			converted = append(converted, oldQuarantineRow(row, repositoryID))
		case "gpg_keys":
			converted = append(converted, oldGPGKeyRow(row, repositoryID))
		case "preflight":
			converted = append(converted, oldPreflightRow(row, repositoryID))
		case "distributions":
			converted = append(converted, oldDistributionRow(row, repositoryID))
		}
	}
	keys := map[string]string{
		"packages": "packages", "quarantine": "items", "gpg_keys": "keys",
		"preflight": "records", "distributions": "distributions",
	}
	out := map[string]any{"list": converted, keys[sub]: converted}
	if total := data["total"]; total != nil {
		out["total"] = total
		out["page_response"] = map[string]any{
			"count": total, "page_number": numberValue(body["page"]), "page_size": numberValue(body["page_size"]),
		}
	}
	writeLegacyData(c, out)
}

func oldPackageRow(row map[string]any, repositoryID uint64) map[string]any {
	name := stringValue(row["name"])
	version := stringValue(row["version"])
	release := stringValue(row["release"])
	arch := stringValue(row["arch"])
	nevra := name
	if version != "" {
		nevra = fmt.Sprintf("%s-%s", name, version)
		if release != "" {
			nevra = fmt.Sprintf("%s-%s", nevra, release)
		}
		if arch != "" {
			nevra = fmt.Sprintf("%s.%s", nevra, arch)
		}
	}
	return map[string]any{
		"id": stringValue(row["id"]), "repository_id": strconv.FormatUint(repositoryID, 10),
		"name": name, "epoch": row["epoch"], "version": version, "release": release,
		"architecture": arch, "nevra": nevra, "file_name": row["location"],
		"size_bytes": row["size"], "sha256": row["checksum"], "source": row["origin"],
		"created_at": row["created_at"], "summary": row["summary"],
		"signature_status": "unsigned", "signer_key_id": "", "signature_message": "",
	}
}

func oldQuarantineRow(row map[string]any, repositoryID uint64) map[string]any {
	name := stringValue(row["name"])
	version := stringValue(row["version"])
	release := stringValue(row["release"])
	arch := stringValue(row["arch"])
	return map[string]any{
		"id": stringValue(row["id"]), "repository_id": strconv.FormatUint(repositoryID, 10),
		"original_name": name, "detected_nevra": fmt.Sprintf("%s-%s-%s.%s", name, version, release, arch),
		"reason_code": "quarantined", "reason_message": row["reason"],
		"sha256": row["checksum"], "created_at": row["created_at"],
	}
}

func oldGPGKeyRow(row map[string]any, repositoryID uint64) map[string]any {
	return map[string]any{
		"id": stringValue(row["id"]), "repository_id": strconv.FormatUint(repositoryID, 10),
		"key_id": row["name"], "fingerprint": row["fingerprint"],
		"public_key_path": "", "public_key_url": "", "created_at": row["created_at"],
	}
}

func oldPreflightRow(row map[string]any, repositoryID uint64) map[string]any {
	return map[string]any{
		"id": stringValue(row["id"]), "storage_node_id": stringValue(row["node_id"]),
		"repository_id": strconv.FormatUint(repositoryID, 10),
		"status":        row["status"], "detail": row["detail"], "created_at": row["created_at"],
	}
}

func oldDistributionRow(row map[string]any, repositoryID uint64) map[string]any {
	return map[string]any{
		"id": stringValue(row["id"]), "repository_id": strconv.FormatUint(repositoryID, 10),
		"revision_id": row["revision_id"], "agent_id": row["agent_id"],
		"status": row["status"], "error_message": row["message"],
		"created_at": row["created_at"], "updated_at": row["updated_at"],
	}
}

func oldProjectInfo(row map[string]any) map[string]any {
	if row == nil {
		return map[string]any{}
	}
	return map[string]any{
		"id": row["id"], "name": row["name"], "en_name": row["en_name"],
		"organization": stringValue(row["organization"]), "creator": stringValue(row["owner_name"]),
		"created_at": row["created_at"], "updated_at": row["updated_at"],
	}
}

func handleProjectsList(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	page := numberValue(body["page"])
	if page == 0 {
		page = 1
	}
	pageSize := numberValue(body["page_size"])
	if pageSize == 0 {
		pageSize = 20
	}
	values := url.Values{}
	if keyword := stringValue(body["keyword"]); keyword != "" {
		values.Set("keyword", keyword)
	}
	values.Set("page", strconv.FormatUint(page, 10))
	values.Set("page_size", strconv.FormatUint(pageSize, 10))
	data, err := callLegacyAPI(ctx, token, http.MethodGet,
		"/api/v1/projects?"+values.Encode(), nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	projects := make([]any, 0)
	for _, item := range anySlice(data["list"]) {
		row, _ := item.(map[string]any)
		if row == nil {
			continue
		}
		projects = append(projects, oldProjectInfo(row))
	}
	writeLegacyData(c, map[string]any{
		"list": projects, "projects": projects,
		"page_response": map[string]any{
			"count": data["total"], "page_number": page, "page_size": pageSize,
		},
	})
}

func oldClusterInfo(row map[string]any) map[string]any {
	if row == nil {
		return map[string]any{}
	}
	return map[string]any{
		"id": row["id"], "project_id": row["project_id"], "name": row["name"],
		"creator": stringValue(row["creator"]), "describe": stringValue(row["description"]),
		"instance_count": row["agent_count"],
		"created_at":     row["created_at"], "updated_at": row["updated_at"],
	}
}

func handleClustersList(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	if projectID == 0 {
		writeLegacyError(c, 400002, "project_id is required")
		return
	}
	page := numberValue(body["page"])
	if page == 0 {
		page = 1
	}
	pageSize := numberValue(body["page_size"])
	if pageSize == 0 {
		pageSize = 20
	}
	data, err := callLegacyAPI(ctx, token, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%d/clusters", projectID), nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	clusters := make([]any, 0)
	for _, item := range anySlice(data["list"]) {
		row, _ := item.(map[string]any)
		if row == nil {
			continue
		}
		clusters = append(clusters, map[string]any{
			"id": row["id"], "project_id": row["project_id"], "name": row["name"],
			"creator": stringValue(row["creator"]), "describe": stringValue(row["description"]),
			"instance_count": row["agent_count"],
			"created_at":     row["created_at"], "updated_at": row["updated_at"],
		})
	}
	writeLegacyData(c, map[string]any{
		"list": clusters, "clusters": clusters,
		"page_response": map[string]any{
			"count": len(clusters), "page_number": page, "page_size": pageSize,
		},
	})
}

func handleInstancesList(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	if projectID == 0 {
		writeLegacyError(c, 400002, "project_id is required")
		return
	}
	page := numberValue(body["page"])
	if page == 0 {
		page = 1
	}
	pageSize := numberValue(body["page_size"])
	if pageSize == 0 {
		pageSize = 20
	}
	values := url.Values{}
	values.Set("cluster_id", stringValue(body["cluster_id"]))
	statusText := strings.ToLower(strings.TrimPrefix(stringValue(body["status"]), "instance_status_"))
	if statusText == "allowed" || statusText == "blocked" {
		values.Set("status", statusText)
	}
	keyword := stringValue(body["keyword"])
	for _, key := range []string{"sn", "asset_id", "ip"} {
		if keyword == "" {
			keyword = stringValue(body[key])
		}
	}
	if keyword == "" {
		if list := stringSlice(body["ip_list"]); len(list) == 1 {
			keyword = list[0]
		}
	}
	values.Set("keyword", keyword)
	needPostFilter := len(stringSlice(body["os_name"])) > 0 || len(stringSlice(body["os_kernel"])) > 0 ||
		len(stringSlice(body["os_name_version"])) > 0 || len(stringSlice(body["os_kernel_version"])) > 0 ||
		numberValue(body["status"]) > 0 || stringValue(body["maintainer"]) != ""
	if needPostFilter {
		values.Set("page", "1")
		values.Set("page_size", "1000")
	} else {
		values.Set("page", strconv.FormatUint(page, 10))
		values.Set("page_size", strconv.FormatUint(pageSize, 10))
	}
	data, err := callLegacyAPI(ctx, token, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%d/instances?%s", projectID, values.Encode()), nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	rows := anySlice(data["list"])
	if needPostFilter {
		filtered := make([]any, 0, len(rows))
		for _, item := range rows {
			row, _ := item.(map[string]any)
			if row == nil || !matchLegacyInstance(row, body) {
				continue
			}
			filtered = append(filtered, row)
		}
		total := uint64(len(filtered))
		start := (page - 1) * pageSize
		end := start + pageSize
		if start > total {
			start = total
		}
		if end > total {
			end = total
		}
		rows = filtered[start:end]
		data["total"] = total
		data["page"] = page
		data["page_size"] = pageSize
	}
	converted := make([]any, 0, len(rows))
	for _, item := range rows {
		if row, ok := item.(map[string]any); ok {
			converted = append(converted, oldInstanceInfo(ctx, row))
		}
	}
	rows = converted
	data["list"] = rows
	data["instances"] = rows
	if _, ok := data["page_response"]; !ok {
		total := numberValue(data["total"])
		if total == 0 {
			total = uint64(len(rows))
		}
		data["page_response"] = map[string]any{"count": total, "page_number": page, "page_size": pageSize}
	}
	writeLegacyData(c, data)
}

func oldInstanceInfo(ctx context.Context, row map[string]any) map[string]any {
	if row == nil {
		return map[string]any{}
	}
	out := map[string]any{}
	for key, value := range row {
		out[key] = value
	}
	agentID := numberValue(row["id"])
	var agent *model.Agent
	if agentID > 0 {
		agent, _ = dao.NewAgentRepository().GetByID(ctx, agentID)
	}
	hostname := stringValue(row["hostname"])
	if agent != nil {
		hostname = agent.Hostname
	}
	ip := stringValue(row["ip"])
	if agent != nil {
		ip = agent.IP
	}
	uuid := stringValue(row["agent_uuid"])
	assetID := stringValue(row["asset_id"])
	sn := stringValue(row["sn"])
	osName := stringValue(row["os_name"])
	osVersion := stringValue(row["os_version_id"])
	osKernel := stringValue(row["os_kernel"])
	maintainer := stringValue(row["maintainer"])
	maintainerBak := stringValue(row["maintainer_bak"])
	department := stringValue(row["department"])
	business := stringValue(row["business_level1"])
	agentVersion := stringValue(row["agent_version"])
	serverSubType := stringValue(row["server_sub_type"])
	operationProduct := stringValue(row["operation_product"])
	projectID := numberValue(row["project_id"])
	clusterID := numberValue(row["cluster_id"])
	createdAt := stringValue(row["created_at"])
	updatedAt := stringValue(row["updated_at"])
	installed := false
	if value, ok := row["agent_installed"].(bool); ok {
		installed = value
	}
	online := legacyRowOnline(row)
	if agent != nil {
		installed = agent.AgentInstalled
		createdAt = agent.CreatedAt.Format(time.RFC3339)
		updatedAt = agent.UpdatedAt.Format(time.RFC3339)
	}
	internalIPs := []string{}
	mappingID := uint64(0)
	managementIP := ip
	if agentID > 0 {
		if mappings, err := dao.NewInstanceIPRepository().List(ctx, agentID); err == nil {
			for _, mapping := range mappings {
				if mappingID == 0 {
					mappingID = mapping.ID
				}
				if mapping.IP != "" {
					internalIPs = append(internalIPs, mapping.IP)
				}
				if mapping.IsPrimary {
					managementIP = mapping.IP
				}
			}
		}
	}
	if len(internalIPs) == 0 && ip != "" {
		internalIPs = append(internalIPs, ip)
	}
	projects := make([]any, 0)
	if projectID > 0 {
		projectName := ""
		if project, err := dao.NewProjectRepository().GetByID(ctx, projectID); err == nil {
			projectName = project.Name
		}
		clusters := make([]any, 0)
		if clusterID > 0 {
			clusterName := ""
			if cluster, err := dao.NewClusterRepository().GetByID(ctx, clusterID); err == nil {
				clusterName = cluster.Name
			}
			clusters = append(clusters, map[string]any{"cluster_id": clusterID, "cluster_name": clusterName})
		}
		projects = append(projects, map[string]any{
			"project_id": projectID, "project_name": projectName, "clusters": clusters,
		})
	}
	status := int32(1)
	if installed {
		status = 3
		if online {
			status = 2
		}
	}
	agentFlag := 1
	if installed {
		agentFlag = 2
	}
	serverType := 0
	switch strings.ToLower(serverSubType) {
	case "physical", "machine":
		serverType = 1
	case "virtual", "vm":
		serverType = 2
	case "container":
		serverType = 3
	}
	products := make([]any, 0)
	if operationProduct != "" {
		products = append(products, map[string]any{"id": 0, "name": operationProduct})
	}
	out["instance_id"] = agentID
	out["uuid"] = uuid
	out["asset_id"] = assetID
	out["sn"] = sn
	out["hostname"] = hostname
	out["ip"] = ip
	out["management_ip"] = managementIP
	out["status"] = status
	out["agent"] = agentFlag
	out["is_oc"] = strings.Contains(strings.ToLower(osName), "opencloudos")
	out["os_name"] = osName
	out["os_name_version"] = osVersion
	out["os_kernel"] = osKernel
	out["os_kernel_version"] = osKernel
	out["internal_ips"] = internalIPs
	out["outer_ips"] = []string{}
	out["business"] = business
	out["maintainer"] = maintainer
	out["maintainer_bak"] = maintainerBak
	out["maintainer_dept"] = department
	out["agent_version"] = agentVersion
	out["server_sub_type"] = serverSubType
	out["server_type"] = serverType
	out["projects"] = projects
	out["operation_products"] = products
	out["instance_id"] = agentID
	out["mapping_id"] = mappingID
	out["project_id"] = projectID
	out["cluster_id"] = clusterID
	out["created_at"] = createdAt
	out["updated_at"] = updatedAt
	return out
}

func oldInstanceDetail(ctx context.Context, row map[string]any) map[string]any {
	info := oldInstanceInfo(ctx, row)
	cpuCount := numberValue(row["cpu_count"])
	memoryKB := numberValue(row["memory_kb"])
	diskKB := numberValue(row["disk_kb"])
	business := stringValue(row["business_level1"])
	assetBusiness := make([]any, 0)
	if business != "" {
		assetBusiness = append(assetBusiness, map[string]any{
			"business_level1_name":     business,
			"business_level2_name":     stringValue(row["business_level2"]),
			"business_level3_name":     stringValue(row["business_level3"]),
			"business_department_name": stringValue(row["department"]),
		})
	}
	return map[string]any{
		"instance_id":       info["instance_id"],
		"projects":          info["projects"],
		"os_name":           info["os_name"],
		"os_kernel":         info["os_kernel"],
		"os_name_version":   info["os_name_version"],
		"os_kernel_version": info["os_kernel_version"],
		"ip":                info["ip"],
		"base": map[string]any{
			"is_oc": info["is_oc"], "data_source": "agent",
			"server_type": info["server_type"], "server_sub_type": info["server_sub_type"],
			"created_at": info["created_at"], "updated_at": info["updated_at"],
			"uuid": info["uuid"], "hostname": info["hostname"],
		},
		"network": map[string]any{
			"internal_ips": info["internal_ips"], "outer_ips": info["outer_ips"], "dns": "",
		},
		"hardware": map[string]any{
			"arch": info["arch"], "cpus": fmt.Sprintf("%d", cpuCount),
			"mem_total": fmt.Sprintf("%d", memoryKB*1024),
			"disk":      []any{map[string]any{"total": fmt.Sprintf("%d", diskKB*1024)}},
		},
		"system": map[string]any{"systemd_version": "", "users": []any{}},
		"asset": map[string]any{
			"asset_id": info["asset_id"], "sn": info["sn"],
			"maintainer": info["maintainer"], "maintainer_bak": info["maintainer_bak"],
			"maintainer_dept": info["maintainer_dept"],
			"on_shelf_date":   info["created_at"], "business": assetBusiness,
		},
		"agent": map[string]any{
			"ip": info["ip"], "status": info["status"], "agent_version": info["agent_version"],
			"agent": info["agent"],
		},
	}
}

func matchLegacyInstance(row, body map[string]any) bool {
	matchAny := func(field string, expected []string) bool {
		if len(expected) == 0 {
			return true
		}
		actual := strings.ToLower(stringValue(row[field]))
		for _, item := range expected {
			if actual == strings.ToLower(strings.TrimSpace(item)) {
				return true
			}
		}
		return false
	}
	if !matchAny("os_name", stringSlice(body["os_name"])) {
		return false
	}
	if !matchAny("os_kernel", stringSlice(body["os_kernel"])) {
		return false
	}
	if !matchAny("os_version_id", stringSlice(body["os_name_version"])) {
		return false
	}
	if !matchAny("os_kernel", stringSlice(body["os_kernel_version"])) {
		return false
	}
	if maintainer := stringValue(body["maintainer"]); maintainer != "" &&
		!strings.EqualFold(stringValue(row["maintainer"]), maintainer) &&
		!strings.EqualFold(stringValue(row["maintainer_bak"]), maintainer) {
		return false
	}
	online := legacyRowOnline(row)
	switch numberValue(body["status"]) {
	case 1:
		if installed, _ := row["agent_installed"].(bool); installed {
			return false
		}
	case 2:
		if !online {
			return false
		}
	case 3:
		if online {
			return false
		}
	}
	return true
}

func legacyRowOnline(row map[string]any) bool {
	switch typed := row["online"].(type) {
	case bool:
		return typed
	case string:
		return strings.EqualFold(typed, "online") || strings.EqualFold(typed, "true")
	}
	return false
}

func handleBusinessAdd(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	if projectID == 0 {
		writeLegacyError(c, 400002, "project_id is required")
		return
	}
	payload := map[string]any{
		"name": stringValue(body["name"]), "parent_id": numberValue(body["parent_id"]),
		"level": numberValue(body["level"]), "responser": stringValue(body["responser"]),
		"cluster_id": numberValue(body["cluster_id"]),
	}
	raw, _ := json.Marshal(payload)
	data, err := callLegacyAPI(ctx, token, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%d/business-hierarchies", projectID), raw)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	business, _ := data["business"].(map[string]any)
	out := map[string]any{"business": business}
	if business != nil {
		out["business_id"] = business["id"]
	}
	writeLegacyData(c, out)
}

func handleBusinessDescribe(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	businessID := numberValue(body["business_id"])
	if projectID == 0 || businessID == 0 {
		writeLegacyError(c, 400002, "project_id and business_id are required")
		return
	}
	data, err := callLegacyAPI(ctx, token, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%d/business-hierarchies", projectID), nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	for _, item := range anySlice(data["list"]) {
		row, _ := item.(map[string]any)
		if row != nil && numberValue(row["id"]) == businessID {
			writeLegacyData(c, map[string]any{"hierarchy": row, "business": row})
			return
		}
	}
	writeLegacyError(c, 404004, "business hierarchy not found")
}

func handleDistributionNodes(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projects, err := visibleProjects(ctx, token)
	if err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	seen := map[uint64]bool{}
	nodes := make([]any, 0)
	for _, project := range projects {
		projectID := numberValue(project["id"])
		rows, err := dao.NewAgentRepository().ListByProject(ctx, projectID)
		if err != nil {
			continue
		}
		for _, row := range rows {
			if seen[row.ID] {
				continue
			}
			seen[row.ID] = true
			nodes = append(nodes, map[string]any{
				"node_id": strconv.FormatUint(row.ID, 10), "agent_id": strconv.FormatUint(row.ID, 10),
				"hostname": row.Hostname, "ip": row.IP, "project_id": row.ProjectID,
				"status": row.Status,
			})
		}
	}
	writeLegacyData(c, map[string]any{"list": nodes, "nodes": nodes})
}

func visibleProjects(ctx context.Context, token string) ([]map[string]any, error) {
	data, err := callLegacyAPI(ctx, token, http.MethodGet, "/api/v1/projects?page=1&page_size=1000", nil)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0)
	for _, item := range anySlice(data["list"]) {
		if row, ok := item.(map[string]any); ok {
			out = append(out, row)
		}
	}
	return out, nil
}

func handleMetricsData(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	agentID, projectID := legacyMetricScope(ctx, body)
	if projectID == 0 {
		writeLegacyData(c, map[string]any{"list": []any{}})
		return
	}
	values := url.Values{}
	values.Set("agent_id", strconv.FormatUint(agentID, 10))
	if metric := stringValue(firstNonNil(body["metrics_name"], body["metric_name"])); metric != "" {
		values.Set("metric", metric)
	}
	values.Set("from", legacyMetricTime(body, "start_server_time", "start_local_time", -time.Hour))
	values.Set("to", legacyMetricTime(body, "end_server_time", "end_local_time", 0))
	values.Set("limit", "2000")
	data, err := callLegacyAPI(ctx, token, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%d/metrics?%s", projectID, values.Encode()), nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	list := make([]any, 0)
	for _, item := range anySlice(data["list"]) {
		row, _ := item.(map[string]any)
		if row == nil {
			continue
		}
		list = append(list, oldMetricSample(row, body))
	}
	writeLegacyData(c, map[string]any{"list": list})
}

func legacyMetricScope(ctx context.Context, body map[string]any) (uint64, uint64) {
	agentID := lookupAgentID(ctx, body)
	if agentID == 0 {
		return 0, numberValue(body["project_id"])
	}
	agent, err := dao.NewAgentRepository().GetByID(ctx, agentID)
	if err != nil {
		return agentID, numberValue(body["project_id"])
	}
	return agentID, agent.ProjectID
}

func legacyMetricTime(body map[string]any, primary, fallback string, offset time.Duration) string {
	value := stringValue(firstNonNil(body[primary], body[fallback]))
	if value == "" {
		return time.Now().UTC().Add(offset).Format(time.RFC3339)
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed.UTC().Format(time.RFC3339)
	}
	return value
}

func oldMetricSample(row map[string]any, body map[string]any) map[string]any {
	tags := map[string]string{}
	if raw := stringValue(row["tags"]); raw != "" {
		for _, pair := range strings.Split(raw, ",") {
			key, value, ok := strings.Cut(pair, "=")
			if ok {
				tags[strings.TrimSpace(key)] = strings.TrimSpace(value)
			}
		}
	}
	ts := stringValue(row["ts"])
	value := row["value"]
	return map[string]any{
		"plugin_name": stringValue(body["plugin_name"]), "group_name": stringValue(body["group_name"]),
		"metrics_name": stringValue(row["metric"]), "ip": stringValue(body["ip"]),
		"uuid": "", "tags": tags, "local_time": ts, "server_time": ts,
		"data": fmt.Sprintf("%v", value), "num_data": value, "created_at": ts,
	}
}

func handleMetricsTags(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	agentID, projectID := legacyMetricScope(ctx, body)
	if projectID == 0 {
		writeLegacyData(c, map[string]any{"tags_value": []any{}})
		return
	}
	values := url.Values{}
	values.Set("agent_id", strconv.FormatUint(agentID, 10))
	values.Set("metric", stringValue(firstNonNil(body["metric_name"], body["metrics_name"])))
	values.Set("from", legacyMetricTime(body, "start_time", "", -time.Hour))
	values.Set("to", legacyMetricTime(body, "end_time", "", 0))
	out := make([]any, 0)
	for _, item := range anySlice(body["tags_name"]) {
		tag := stringValue(item)
		if tag == "" {
			continue
		}
		values.Set("tag", tag)
		data, err := callLegacyAPI(ctx, token, http.MethodGet,
			fmt.Sprintf("/api/v1/projects/%d/metrics/tags?%s", projectID, values.Encode()), nil)
		if err != nil {
			continue
		}
		out = append(out, map[string]any{"tag_name": tag, "values": data["list"]})
	}
	writeLegacyData(c, map[string]any{"tags_value": out})
}

func handleMetricsSeries(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	conditions := anySlice(body["conditions"])
	series := make([]any, 0)
	for _, item := range conditions {
		condition, _ := item.(map[string]any)
		if condition == nil {
			continue
		}
		agentID, projectID := legacyMetricScope(ctx, condition)
		if projectID == 0 {
			continue
		}
		interval := numberValue(condition["interval"])
		if interval == 0 {
			interval = 60
		}
		values := url.Values{}
		values.Set("agent_id", strconv.FormatUint(agentID, 10))
		values.Set("metric", stringValue(condition["metric_name"]))
		values.Set("from", legacyMetricTime(condition, "start_time", "", -time.Hour))
		values.Set("to", legacyMetricTime(condition, "end_time", "", 0))
		values.Set("step", strconv.FormatUint(interval, 10))
		values.Set("agg", "avg")
		data, err := callLegacyAPI(ctx, token, http.MethodGet,
			fmt.Sprintf("/api/v1/projects/%d/metrics/series?%s", projectID, values.Encode()), nil)
		if err != nil {
			continue
		}
		points := anySlice(data["list"])
		sort.Slice(points, func(i, j int) bool {
			left, _ := points[i].(map[string]any)
			right, _ := points[j].(map[string]any)
			return numberValue(left["bucket"]) < numberValue(right["bucket"])
		})
		times := make([]int64, 0, len(points))
		valuesOut := make([]float64, 0, len(points))
		tags := map[string]string{}
		if raw, ok := condition["tags"].(map[string]any); ok {
			for key, value := range raw {
				tags[key] = stringValue(value)
			}
		}
		for _, point := range points {
			row, _ := point.(map[string]any)
			if row == nil {
				continue
			}
			times = append(times, int64(numberValue(row["bucket"])))
			valuesOut = append(valuesOut, floatValue(row["avg"]))
		}
		series = append(series, map[string]any{
			"ip": stringValue(condition["ip"]), "metric_name": stringValue(condition["metric_name"]),
			"tags": tags, "start_time": stringValue(condition["start_time"]),
			"interval": interval, "data_series": valuesOut, "time_series": times,
		})
	}
	writeLegacyData(c, map[string]any{"data": series, "list": series})
}

func floatValue(value any) float64 {
	switch typed := value.(type) {
	case float64:
		return typed
	case int64:
		return float64(typed)
	case int:
		return float64(typed)
	case json.Number:
		parsed, _ := typed.Float64()
		return parsed
	}
	return 0
}

// ---- 旧软件包删除/安装的两阶段流程 ----

func handlePackageDelete(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	repositoryID := numberValue(body["repository_id"])
	if repositoryID == 0 {
		writeLegacyError(c, 400002, "repository_id is required")
		return
	}
	packageID := lookupPackageID(ctx, repositoryID, body)
	if packageID == 0 {
		writeLegacyError(c, 404003, "package not found for nevra")
		return
	}
	if _, err := callLegacyAPI(ctx, token, http.MethodDelete,
		fmt.Sprintf("/api/v1/repositories/%d/packages/%d", repositoryID, packageID), nil); err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	writeLegacyData(c, map[string]any{"task": map[string]any{
		"repository_id": strconv.FormatUint(repositoryID, 10),
		"type":          "delete_package", "status": "success",
	}})
}

func handlePackageDeletePreview(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	repositoryID := numberValue(body["repository_id"])
	if repositoryID == 0 {
		writeLegacyError(c, 400002, "repository_id is required")
		return
	}
	nevras := stringSlice(body["nevras"])
	if len(nevras) == 0 {
		if nevra := stringValue(body["nevra"]); nevra != "" {
			nevras = []string{nevra}
		}
	}
	if len(nevras) == 0 {
		writeLegacyError(c, 400002, "nevras is required")
		return
	}
	rows, err := dao.NewPackageRepository().ListAll(ctx, repositoryID)
	if err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	packageIDs := make([]uint64, 0, len(nevras))
	found := make([]string, 0, len(nevras))
	missing := make([]string, 0)
	for _, nevra := range nevras {
		matched := false
		for _, row := range rows {
			if matchesNEVRA(row.Name, row.Version, row.Release, row.Arch, nevra) {
				packageIDs = append(packageIDs, row.ID)
				found = append(found, nevra)
				matched = true
				break
			}
		}
		if !matched {
			missing = append(missing, nevra)
		}
	}
	if len(packageIDs) == 0 {
		writeLegacyError(c, 404002, "no packages matched: "+strings.Join(missing, ", "))
		return
	}
	expires := time.Now().UTC().Add(10 * time.Minute)
	previewID, digest := encodeLegacyPreview(legacyPreviewPayload{
		Kind: "package_delete", RepositoryID: repositoryID, PackageIDs: packageIDs,
		Nevras: found, ExpiresAt: expires.Unix(),
	})
	preview := map[string]any{
		"preview_id": previewID, "preview_digest": digest,
		"repository_id": strconv.FormatUint(repositoryID, 10),
		"nevras":        found, "status": "ready", "expires_at": expires.Format(time.RFC3339),
	}
	if len(missing) > 0 {
		preview["missing_nevras"] = missing
	}
	writeLegacyData(c, map[string]any{"preview": preview})
}

func handlePackageDeleteConfirm(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	payload, err := decodeLegacyPreview(stringValue(body["preview_id"]), stringValue(body["preview_digest"]))
	if err != nil || payload.Kind != "package_delete" {
		writeLegacyError(c, 400004, "invalid or expired preview")
		return
	}
	deleted := 0
	for _, packageID := range payload.PackageIDs {
		if _, err := callLegacyAPI(ctx, token, http.MethodDelete,
			fmt.Sprintf("/api/v1/repositories/%d/packages/%d", payload.RepositoryID, packageID), nil); err == nil {
			deleted++
		}
	}
	writeLegacyData(c, map[string]any{"task": map[string]any{
		"repository_id": strconv.FormatUint(payload.RepositoryID, 10),
		"type":          "delete_package", "status": "success", "summary": fmt.Sprintf("deleted %d packages", deleted),
	}})
}

func handlePackageInstallPreview(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	repositoryID := numberValue(body["repository_id"])
	if repositoryID == 0 {
		writeLegacyError(c, 400002, "repository_id is required")
		return
	}
	packages := stringSlice(firstNonNil(body["packages"], body["package_names"]))
	agentIDs := uintSlice(firstNonNil(body["agent_ids"], body["target_agent_ids"]))
	if len(packages) == 0 || len(agentIDs) == 0 {
		writeLegacyError(c, 400002, "package_names and target_agent_ids are required")
		return
	}
	requestPayload, _ := json.Marshal(map[string]any{
		"agent_ids": agentIDs, "packages": packages, "action": "install",
	})
	data, err := callLegacyAPI(ctx, token, http.MethodPost,
		fmt.Sprintf("/api/v1/repositories/%d/package-install/preview", repositoryID), requestPayload)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	expires := time.Now().UTC().Add(10 * time.Minute)
	previewID, digest := encodeLegacyPreview(legacyPreviewPayload{
		Kind: "package_install", RepositoryID: repositoryID, AgentIDs: agentIDs,
		Packages: packages, Action: "install", ExpiresAt: expires.Unix(),
	})
	targets := make([]any, 0, len(agentIDs))
	status := "ready"
	if compatible, ok := data["compatible"].(bool); ok && !compatible {
		status = "warning"
	}
	for _, agentID := range agentIDs {
		targets = append(targets, map[string]any{
			"agent_id": strconv.FormatUint(agentID, 10), "status": status,
			"selected_packages": packages,
		})
	}
	preview := map[string]any{
		"preview_id": previewID, "preview_digest": digest,
		"repository_id": strconv.FormatUint(repositoryID, 10),
		"package_names": packages, "targets": targets, "status": status,
		"expires_at": expires.Format(time.RFC3339), "command": data["command"],
		"warnings": data["warnings"],
	}
	writeLegacyData(c, map[string]any{"preview": preview})
}

func handlePackageInstallConfirm(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	payload, err := decodeLegacyPreview(stringValue(body["preview_id"]), stringValue(body["preview_digest"]))
	if err != nil || payload.Kind != "package_install" {
		writeLegacyError(c, 400004, "invalid or expired preview")
		return
	}
	requestPayload, _ := json.Marshal(map[string]any{
		"agent_ids": payload.AgentIDs, "packages": payload.Packages, "action": payload.Action,
	})
	data, err := callLegacyAPI(ctx, token, http.MethodPost,
		fmt.Sprintf("/api/v1/repositories/%d/package-install", payload.RepositoryID), requestPayload)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	writeLegacyData(c, data)
}

// ---- 少量切片/数值工具 ----

func anySlice(value any) []any {
	if list, ok := value.([]any); ok {
		return list
	}
	return nil
}

func stringSlice(value any) []string {
	out := make([]string, 0)
	switch typed := value.(type) {
	case []any:
		for _, item := range typed {
			if text := stringValue(item); text != "" {
				out = append(out, text)
			}
		}
	case []string:
		for _, item := range typed {
			if strings.TrimSpace(item) != "" {
				out = append(out, strings.TrimSpace(item))
			}
		}
	case string:
		if typed != "" {
			out = append(out, typed)
		}
	}
	return out
}

func uintSlice(value any) []uint64 {
	out := make([]uint64, 0)
	for _, item := range anySlice(value) {
		if id := numberValue(item); id > 0 {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		if id := numberValue(value); id > 0 {
			out = append(out, id)
		}
	}
	return out
}

// handleRepositoryNodeEnroll 兼容旧“项目级节点注册”：直接创建远程存储节点，
// 并把节点 token 作为旧 bootstrap_token 返回。旧客户端随后用 BootstrapNode 换取同一 token。
func handleRepositoryNodeEnroll(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	name := stringValue(body["name"])
	if projectID == 0 || name == "" {
		writeLegacyError(c, 400002, "project_id and name are required")
		return
	}
	baseURL := stringValue(firstNonNil(body["control_base_url"], body["base_url"], body["publish_base_url"]))
	payload, _ := json.Marshal(map[string]any{
		"name": name, "kind": "remote", "base_url": baseURL, "root_path": stringValue(body["root_path"]),
	})
	data, err := callLegacyAPI(ctx, token, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%d/storage-nodes", projectID), payload)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	node, _ := data["node"].(map[string]any)
	if node == nil {
		node, _ = data["storage_node"].(map[string]any)
	}
	nodeID := numberValue(node["id"])
	if nodeID == 0 {
		writeLegacyError(c, 500002, "unexpected backend response")
		return
	}
	randomPart, err := stringx.RandomToken(24, stringx.TokenBase64RawURL)
	if err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	bootstrapToken := "nre_" + randomPart
	expires := time.Now().UTC().Add(24 * time.Hour)
	enrollment := &model.RepositoryNodeEnrollment{
		RepositoryID: 0, NodeID: nodeID, TokenHash: encoding.Sha256Hex([]byte(bootstrapToken)),
		TokenPrefix: bootstrapToken[:12], ExpiresAt: expires, CreatedAt: time.Now().UTC(),
	}
	if err := db.GetDB().WithContext(ctx).Create(enrollment).Error; err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	now := time.Now().UTC()
	taskPayload, _ := json.Marshal(map[string]any{
		"project_id": projectID, "storage_node_id": nodeID, "enrollment_id": enrollment.ID,
		"tms_agent_id": numberValue(body["tms_agent_id"]), "artifact_id": stringValue(body["artifact_id"]),
	})
	task := &model.RepositoryTask{
		RepositoryID: 0, ProjectID: projectID, StorageNodeID: nodeID,
		Type: "repository_node_install", Status: "success",
		Summary: "legacy node enrollment " + name, Total: 1, Succeeded: 1,
		CreatedAt: now, FinishedAt: now,
	}
	if err := dao.NewTaskRepository().Create(ctx, task); err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	nodeTask := &model.RepositoryNodeTask{
		NodeID: nodeID, RepositoryID: 0, TaskID: task.ID, Type: "repository_node_install",
		PayloadJSON: string(taskPayload), Status: "success", Progress: 100,
		Message: "enrollment token issued", CreatedAt: now, FinishedAt: &now,
	}
	if err := db.GetDB().WithContext(ctx).Create(nodeTask).Error; err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	writeLegacyData(c, map[string]any{
		"storage_node": oldStorageNode(node, body),
		"enrollment": map[string]any{
			"id":              strconv.FormatUint(enrollment.ID, 10),
			"storage_node_id": strconv.FormatUint(nodeID, 10),
			"project_id":      projectID, "tms_agent_id": numberValue(body["tms_agent_id"]),
			"status": 1, "expected_architecture": stringValue(body["arch"]),
			"expires_at":  expires.Format(time.RFC3339),
			"created_at":  enrollment.CreatedAt.Format(time.RFC3339),
			"artifact_id": stringValue(body["artifact_id"]), "tms_task_id": strconv.FormatUint(task.ID, 10),
		},
		"task": map[string]any{
			"id": strconv.FormatUint(task.ID, 10), "repository_id": "0", "project_id": projectID,
			"type": 10, "status": 5, "summary": task.Summary, "total": 1, "succeeded": 1,
			"storage_node_id": strconv.FormatUint(nodeID, 10),
			"created_at":      now.Format(time.RFC3339), "finished_at": now.Format(time.RFC3339),
		},
		"target": map[string]any{
			"id": strconv.FormatUint(nodeTask.ID, 10), "task_id": strconv.FormatUint(task.ID, 10),
			"target_type": "storage_node", "target_id": strconv.FormatUint(nodeID, 10),
			"storage_node_id": strconv.FormatUint(nodeID, 10),
			"tms_agent_id":    numberValue(body["tms_agent_id"]), "status": 5,
			"progress_percent": 100, "created_at": now.Format(time.RFC3339),
		},
		"bootstrap_token": bootstrapToken, "bootstrap_expires_at": expires.Format(time.RFC3339),
	})
}

func handleCreateStorageNode(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	if projectID == 0 {
		writeLegacyError(c, 400002, "project_id is required")
		return
	}
	baseURL := stringValue(firstNonNil(body["control_base_url"], body["base_url"], body["publish_base_url"]))
	payload, _ := json.Marshal(map[string]any{
		"name": stringValue(body["name"]), "kind": "remote", "base_url": baseURL,
		"root_path": stringValue(body["root_path"]),
	})
	data, err := callLegacyAPI(ctx, token, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%d/storage-nodes", projectID), payload)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	node, _ := data["node"].(map[string]any)
	if node == nil {
		node, _ = data["storage_node"].(map[string]any)
	}
	writeLegacyData(c, map[string]any{"storage_node": oldStorageNode(node, body)})
}

func oldStorageNode(node map[string]any, legacy map[string]any) map[string]any {
	if node == nil {
		return map[string]any{}
	}
	out := map[string]any{}
	for key, value := range node {
		out[key] = value
	}
	out["storage_node_id"] = stringValue(node["id"])
	out["control_base_url"] = node["base_url"]
	if out["publish_base_url"] == nil {
		out["publish_base_url"] = legacy["publish_base_url"]
	}
	if out["tls_server_name"] == nil {
		out["tls_server_name"] = legacy["tls_server_name"]
	}
	return out
}

func handleStorageNodeDescribe(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	nodeID := numberValue(firstNonNil(body["storage_node_id"], body["node_id"]))
	if nodeID == 0 {
		writeLegacyError(c, 400002, "storage_node_id is required")
		return
	}
	data, err := callLegacyAPI(ctx, token, http.MethodGet,
		fmt.Sprintf("/api/v1/storage-nodes/%d", nodeID), nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	node, _ := data["node"].(map[string]any)
	writeLegacyData(c, map[string]any{"storage_node": oldStorageNode(node, body), "node": node})
}

func handleStorageNodeProbe(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	nodeID := numberValue(firstNonNil(body["storage_node_id"], body["node_id"]))
	if nodeID == 0 {
		writeLegacyError(c, 400002, "storage_node_id is required")
		return
	}
	data, err := callLegacyAPI(ctx, token, http.MethodPost,
		fmt.Sprintf("/api/v1/storage-nodes/%d/probe", nodeID), nil)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	node, _ := data["node"].(map[string]any)
	writeLegacyData(c, map[string]any{"storage_node": oldStorageNode(node, body), "node": node})
}

func handleUpdateStorageNode(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	nodeID := numberValue(body["storage_node_id"])
	if nodeID == 0 {
		writeLegacyError(c, 400002, "storage_node_id is required")
		return
	}
	payload := map[string]any{}
	if value, ok := body["name"]; ok && stringValue(value) != "" {
		payload["name"] = value
	}
	if value := firstNonNil(body["control_base_url"], body["base_url"]); value != nil {
		payload["base_url"] = value
	}
	if value, ok := body["root_path"]; ok && stringValue(value) != "" {
		payload["root_path"] = value
	}
	raw, _ := json.Marshal(payload)
	data, err := callLegacyAPI(ctx, token, http.MethodPatch,
		fmt.Sprintf("/api/v1/storage-nodes/%d", nodeID), raw)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	node, _ := data["node"].(map[string]any)
	if node == nil {
		node, _ = data["storage_node"].(map[string]any)
	}
	writeLegacyData(c, map[string]any{"storage_node": oldStorageNode(node, body)})
}

func handleRegisterGPGKey(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	repositoryID := numberValue(body["repository_id"])
	if repositoryID == 0 {
		writeLegacyError(c, 400002, "repository_id is required")
		return
	}
	publicKey := stringValue(body["public_key"])
	if decoded, err := base64.StdEncoding.DecodeString(publicKey); err == nil && len(decoded) > 0 &&
		strings.Contains(string(decoded), "BEGIN PGP PUBLIC KEY BLOCK") {
		publicKey = string(decoded)
	}
	payload, _ := json.Marshal(map[string]any{
		"name": stringValue(firstNonNil(body["name"], body["key_id"])), "public_key": publicKey,
	})
	data, err := callLegacyAPI(ctx, token, http.MethodPost,
		fmt.Sprintf("/api/v1/repositories/%d/gpg-keys", repositoryID), payload)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	writeLegacyData(c, data)
}

func handleNodeArtifactRegister(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	repositoryID := numberValue(firstNonNil(body["repository_id"], body["source_repository_id"]))
	projectID := numberValue(body["project_id"])
	if repositoryID > 0 {
		if _, err := callLegacyAPI(ctx, token, http.MethodGet,
			fmt.Sprintf("/api/v1/repositories/%d", repositoryID), nil); err != nil {
			writeLegacyError(c, 500003, err.Error())
			return
		}
		if projectID == 0 {
			projectID = projectIDFromRepository(ctx, repositoryID)
		}
	}
	if projectID == 0 {
		writeLegacyError(c, 400002, "project_id or source_repository_id is required")
		return
	}
	if _, err := callLegacyAPI(ctx, token, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%d/profile", projectID), nil); err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	status := stringValue(body["status"])
	if status == "" {
		status = "registered"
	}
	now := time.Now().UTC()
	row := &model.RepositoryNodeArtifact{
		RepositoryID: repositoryID, ProjectID: projectID, NodeID: numberValue(body["node_id"]),
		Name: stringValue(body["name"]), Version: stringValue(body["version"]),
		Release: stringValue(body["release"]), Arch: stringValue(body["arch"]),
		Filename: stringValue(firstNonNil(body["file_name"], body["filename"])),
		Size:     int64(numberValue(body["size_bytes"])), SHA256: stringValue(body["sha256"]),
		BuildCommit: stringValue(body["build_commit"]),
		StoragePath: stringValue(firstNonNil(body["relative_path"], body["path"])),
		SourceKind:  stringValue(body["source_kind"]), Status: status,
		ImmutableURL: stringValue(body["immutable_url"]),
		Legacy:       true, CreatedAt: now,
	}
	if row.Filename == "" {
		row.Filename = row.Name
	}
	if err := db.GetDB().WithContext(ctx).Create(row).Error; err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	writeLegacyData(c, map[string]any{"artifact": oldNodeArtifact(row, projectID)})
}

func oldNodeArtifact(row *model.RepositoryNodeArtifact, projectID uint64) map[string]any {
	if row == nil {
		return map[string]any{}
	}
	if row.ProjectID > 0 {
		projectID = row.ProjectID
	}
	return map[string]any{
		"id": strconv.FormatUint(row.ID, 10), "name": row.Name, "version": row.Version,
		"release": row.Release, "architecture": row.Arch, "file_name": row.Filename,
		"size_bytes": row.Size, "sha256": row.SHA256, "build_commit": row.BuildCommit,
		"relative_path": row.StoragePath, "status": row.Status,
		"project_id": projectID, "source_kind": row.SourceKind,
		"source_repository_id": strconv.FormatUint(row.RepositoryID, 10),
		"immutable_url":        row.ImmutableURL, "legacy": row.Legacy,
		"created_at": row.CreatedAt.Format(time.RFC3339),
	}
}

func handleNodeArtifactsList(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	if projectID == 0 {
		writeLegacyError(c, 400002, "project_id is required")
		return
	}
	if _, err := callLegacyAPI(ctx, token, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%d/profile", projectID), nil); err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	sub := db.GetDB().Model(&model.Repository{}).Select("id").Where("project_id = ?", projectID)
	var rows []*model.RepositoryNodeArtifact
	if err := db.GetDB().WithContext(ctx).
		Where("project_id = ? OR repository_id IN (?)", projectID, sub).
		Order("id DESC").Limit(1000).Find(&rows).Error; err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	status := strings.ToLower(stringValue(body["status"]))
	list := make([]any, 0, len(rows))
	for _, row := range rows {
		if status != "" && strings.ToLower(row.Status) != status {
			continue
		}
		list = append(list, oldNodeArtifact(row, projectID))
	}
	writeLegacyData(c, map[string]any{"list": list, "node_artifacts": list})
}

func handleNodeArtifactDownload(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	artifactID := numberValue(body["artifact_id"])
	row, repositoryID := artifactByID(ctx, artifactID)
	if row == nil {
		writeLegacyError(c, 404001, "node artifact not found")
		return
	}
	if row.Legacy || repositoryID == 0 {
		// 旧接口返回 Empty；这里返回可用的元数据/URL，而不是把“文件在节点上”当成错误。
		writeLegacyData(c, map[string]any{
			"artifact": oldNodeArtifact(row, 0), "download_url": row.ImmutableURL,
			"relative_path": row.StoragePath, "legacy": true,
			"message": "artifact metadata is project-level and the payload lives on the repository node",
		})
		return
	}
	path := fmt.Sprintf("/api/v1/repositories/%d/node-artifacts/%d/download", repositoryID, artifactID)
	raw, contentType, err := fetch(ctx, token, http.MethodGet, path, nil)
	if err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	c.SetContentType(contentType)
	c.Data(200, contentType, raw)
}

func handleInstallSourceConfigure(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	repositoryID := numberValue(body["repository_id"])
	if repositoryID == 0 {
		writeLegacyError(c, 400002, "repository_id is required")
		return
	}
	arch := stringValue(body["arch"])
	status := stringValue(body["status"])
	if status == "" {
		status = "active"
	}
	urlText := fmt.Sprintf("http://legacy.invalid/repo/%d/%s", repositoryID, legacySlug(arch))
	payload, _ := json.Marshal(map[string]any{
		"name": "legacy-arch:" + arch, "url": urlText, "enabled": !strings.EqualFold(status, "disabled"),
	})
	data, err := callLegacyAPI(ctx, token, http.MethodPost,
		fmt.Sprintf("/api/v1/repositories/%d/install-sources", repositoryID), payload)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	row, _ := data["install_source"].(map[string]any)
	writeLegacyData(c, map[string]any{"install_source": oldInstallSource(row, body)})
}

func oldInstallSource(row map[string]any, legacy map[string]any) map[string]any {
	if row == nil {
		return map[string]any{}
	}
	name := stringValue(row["name"])
	arch := strings.TrimPrefix(name, "legacy-arch:")
	if arch == name {
		arch = stringValue(legacy["arch"])
	}
	status := "active"
	if enabled, ok := row["enabled"].(bool); ok && !enabled {
		status = "disabled"
	}
	return map[string]any{
		"id":            strconv.FormatUint(numberValue(row["id"]), 10),
		"project_id":    numberValue(legacy["project_id"]),
		"repository_id": strconv.FormatUint(numberValue(row["repository_id"]), 10),
		"architecture":  arch, "status": status, "created_at": row["created_at"],
	}
}

func handleInstallSourcesList(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	if projectID == 0 {
		writeLegacyError(c, 400002, "project_id is required")
		return
	}
	repos, err := listProjectRepositories(ctx, token, projectID)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	list := make([]any, 0)
	for _, repo := range repos {
		repositoryID := numberValue(repo["id"])
		data, err := callLegacyAPI(ctx, token, http.MethodGet,
			fmt.Sprintf("/api/v1/repositories/%d/install-sources", repositoryID), nil)
		if err != nil {
			continue
		}
		for _, item := range anySlice(data["list"]) {
			row, _ := item.(map[string]any)
			if row == nil || !strings.HasPrefix(stringValue(row["name"]), "legacy-arch:") {
				continue
			}
			row["repository_id"] = repositoryID
			list = append(list, oldInstallSource(row, map[string]any{"project_id": projectID}))
		}
	}
	writeLegacyData(c, map[string]any{"list": list, "install_sources": list})
}

func listProjectRepositories(ctx context.Context, token string, projectID uint64) ([]map[string]any, error) {
	data, err := callLegacyAPI(ctx, token, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%d/repositories?page=1&page_size=1000", projectID), nil)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0)
	for _, item := range anySlice(data["list"]) {
		if row, ok := item.(map[string]any); ok {
			out = append(out, row)
		}
	}
	return out, nil
}

type legacyAllowlistNote struct {
	Legacy        bool   `json:"legacy"`
	TmsAgentID    uint64 `json:"tms_agent_id"`
	ExpectedHost  string `json:"expected_hostname"`
	ExpectedIP    string `json:"expected_ip"`
	Architecture  string `json:"architecture"`
	Status        string `json:"status"`
	ExpiresAt     string `json:"expires_at"`
	SourcePattern string `json:"source_pattern"`
}

func handleAllowlistUpsert(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	if projectID == 0 {
		writeLegacyError(c, 400002, "project_id is required")
		return
	}
	if _, err := callLegacyAPI(ctx, token, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%d/profile", projectID), nil); err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	note := legacyAllowlistNote{
		Legacy: true, TmsAgentID: numberValue(body["tms_agent_id"]),
		ExpectedHost: stringValue(body["expected_hostname"]), ExpectedIP: stringValue(body["expected_ip"]),
		Architecture: stringValue(body["arch"]), Status: stringValue(body["status"]),
	}
	if value, ok := body["expires_at"]; ok {
		note.ExpiresAt = stringValue(value)
	}
	pattern := note.ExpectedIP
	if pattern == "" {
		pattern = note.ExpectedHost
	}
	if pattern == "" {
		pattern = fmt.Sprintf("tms-agent:%d", note.TmsAgentID)
	}
	note.SourcePattern = pattern
	noteJSON, _ := json.Marshal(note)
	var existing model.RepositoryRegistrationAllowlist
	found := false
	var rows []model.RepositoryRegistrationAllowlist
	if err := db.GetDB().WithContext(ctx).Where("project_id = ?", projectID).Find(&rows).Error; err == nil {
		for _, row := range rows {
			var parsed legacyAllowlistNote
			if json.Unmarshal([]byte(row.Note), &parsed) == nil && parsed.Legacy &&
				parsed.TmsAgentID == note.TmsAgentID {
				existing, found = row, true
				break
			}
		}
	}
	if found {
		if err := db.GetDB().WithContext(ctx).Model(&model.RepositoryRegistrationAllowlist{}).
			Where("id = ?", existing.ID).Updates(map[string]any{
			"pattern": pattern, "note": string(noteJSON),
		}).Error; err != nil {
			writeLegacyError(c, 500001, err.Error())
			return
		}
		writeLegacyData(c, map[string]any{"allowlist": oldAllowlist(existing.ID, projectID, note, existing.CreatedAt)})
		return
	}
	row := &model.RepositoryRegistrationAllowlist{
		ProjectID: projectID, Pattern: pattern, Note: string(noteJSON), CreatedAt: time.Now().UTC(),
	}
	if err := db.GetDB().WithContext(ctx).Create(row).Error; err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	writeLegacyData(c, map[string]any{"allowlist": oldAllowlist(row.ID, projectID, note, row.CreatedAt)})
}

func oldAllowlist(id, projectID uint64, note legacyAllowlistNote, createdAt time.Time) map[string]any {
	return map[string]any{
		"id": strconv.FormatUint(id, 10), "project_id": projectID,
		"tms_agent_id": note.TmsAgentID, "expected_hostname": note.ExpectedHost,
		"expected_ip": note.ExpectedIP, "expected_architecture": note.Architecture,
		"status": note.Status, "expires_at": note.ExpiresAt,
		"created_at": createdAt.Format(time.RFC3339),
	}
}

func handleAllowlistsList(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	if projectID == 0 {
		writeLegacyError(c, 400002, "project_id is required")
		return
	}
	if _, err := callLegacyAPI(ctx, token, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%d/profile", projectID), nil); err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	var rows []model.RepositoryRegistrationAllowlist
	if err := db.GetDB().WithContext(ctx).Where("project_id = ?", projectID).
		Order("id DESC").Find(&rows).Error; err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	list := make([]any, 0, len(rows))
	for _, row := range rows {
		var note legacyAllowlistNote
		if json.Unmarshal([]byte(row.Note), &note) == nil && note.Legacy {
			list = append(list, oldAllowlist(row.ID, projectID, note, row.CreatedAt))
			continue
		}
		list = append(list, map[string]any{
			"id": strconv.FormatUint(row.ID, 10), "project_id": projectID,
			"expected_hostname": row.Pattern, "status": "active", "created_at": row.CreatedAt.Format(time.RFC3339),
		})
	}
	writeLegacyData(c, map[string]any{"list": list, "allowlists": list})
}

// ---- 仓库配置清单（旧 inventory 是“仓库定义”导入导出，不是包清单） ----

type legacyInventoryDoc struct {
	SchemaVersion string           `json:"schema_version"`
	Repositories  []map[string]any `json:"repositories"`
}

func handleInventoryExport(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	if projectID == 0 {
		writeLegacyError(c, 400002, "project_id is required")
		return
	}
	repos, err := listProjectRepositories(ctx, token, projectID)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	definitions := make([]map[string]any, 0, len(repos))
	for _, repo := range repos {
		definitions = append(definitions, map[string]any{
			"id":   strconv.FormatUint(numberValue(repo["id"]), 10),
			"name": repo["name"], "description": repo["description"],
			"architecture": repo["arch"], "type": "private", "enabled": repo["status"] == "enabled",
			"include_packages": stringSlice(repo["include_packages"]),
			"exclude_packages": stringSlice(repo["exclude_packages"]),
			"gpg_policy":       "unspecified",
		})
	}
	document := map[string]any{
		"schema_version":    "manage.repository.inventory/v1",
		"generated_at":      time.Now().UTC().Format(time.RFC3339),
		"source_project_id": projectID, "repositories": definitions,
		"summary": map[string]any{"repositories": len(definitions)},
	}
	content, _ := json.MarshalIndent(document, "", "  ")
	writeLegacyData(c, map[string]any{
		"file_name": "repository-inventory.json", "content_type": "application/json",
		"sha256": encoding.Sha256Hex(content), "content": string(content),
	})
}

func handleInventoryImportPreview(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(firstNonNil(body["project_id"], body["module_id"]))
	if projectID == 0 {
		writeLegacyError(c, 400002, "project_id is required")
		return
	}
	content := stringValue(body["content"])
	document := legacyInventoryDoc{}
	if err := json.Unmarshal([]byte(content), &document); err != nil {
		writeLegacyError(c, 400003, "inventory content must be JSON")
		return
	}
	if document.SchemaVersion == "" {
		document.SchemaVersion = "manage.repository.inventory/v1"
	}
	if len(document.Repositories) == 0 {
		writeLegacyError(c, 400004, "inventory must contain at least one repository")
		return
	}
	existing, err := listProjectRepositories(ctx, token, projectID)
	if err != nil {
		writeLegacyError(c, 500003, err.Error())
		return
	}
	names := map[string]bool{}
	for _, repo := range existing {
		names[stringValue(repo["name"])] = true
	}
	strategy := legacyConflictStrategy(body["conflict_strategy"])
	items := make([]any, 0, len(document.Repositories))
	rows := make([]map[string]any, 0, len(document.Repositories))
	warnings := make([]string, 0)
	used := map[string]bool{}
	for _, definition := range document.Repositories {
		name := stringValue(definition["name"])
		if name == "" {
			continue
		}
		spec := map[string]any{
			"project_id": projectID, "system_product": definition["system_product"],
			"product_version": definition["product_version"], "name": name,
			"description": definition["description"], "architecture": definition["architecture"],
			"type": definition["type"], "upstream_url": definition["upstream_url"],
			"include_packages": definition["include_packages"],
			"exclude_packages": definition["exclude_packages"],
			"gpg_policy":       definition["gpg_policy"], "enabled": definition["enabled"],
			"sync_mode":                definition["sync_mode"],
			"bandwidth_limit_bytes":    definition["bandwidth_limit_bytes"],
			"max_parallel_downloads":   definition["max_parallel_downloads"],
			"metadata_signing_key_ref": definition["metadata_signing_key_ref"],
			"allow_upload":             definition["allow_upload"],
			"primary_storage_node_id":  definition["primary_storage_node_id"],
		}
		action := "create"
		message := ""
		if names[name] || used[name] {
			switch strategy {
			case "skip":
				action, message = "skip", "target repository already exists"
			case "rename":
				newName := name + "-imported"
				for index := 2; used[newName] || names[newName]; index++ {
					newName = fmt.Sprintf("%s-imported-%d", name, index)
				}
				spec["name"] = newName
				message = "repository name will be changed to " + newName
			default:
				action, message = "error", "target repository already exists"
			}
		}
		if action == "create" {
			used[stringValue(spec["name"])] = true
			rows = append(rows, map[string]any{"action": action, "spec": spec})
		} else if action == "rename" {
			used[stringValue(spec["name"])] = true
			rows = append(rows, map[string]any{"action": action, "spec": spec})
		} else if action == "skip" {
			rows = append(rows, map[string]any{"action": action, "spec": spec})
		}
		items = append(items, map[string]any{
			"source_repository_id": stringValue(definition["id"]),
			"source_name":          name, "action": action, "message": message, "spec": spec,
		})
		if _, ok := definition["gpg_policy"]; ok {
			warnings = append(warnings, "gpg_policy/sync_mode/bandwidth metadata are not persisted by the new repository model")
		}
	}
	expires := time.Now().UTC().Add(30 * time.Minute)
	previewID, digest := encodeLegacyPreview(legacyPreviewPayload{
		Kind: "inventory_import", RepositoryID: 0, Action: strategy, Rows: rows,
		ExpiresAt: expires.Unix(),
	})
	writeLegacyData(c, map[string]any{
		"preview_id": previewID, "preview_digest": digest,
		"schema_version": document.SchemaVersion, "status": "ready",
		"expires_at": expires.Format(time.RFC3339), "items": items, "warnings": warnings,
	})
}

func legacyConflictStrategy(value any) string {
	switch numberValue(value) {
	case 2:
		return "skip"
	case 3:
		return "rename"
	}
	text := strings.ToLower(strings.TrimPrefix(stringValue(value), "repository_inventory_conflict_strategy_"))
	switch text {
	case "skip", "rename", "fail":
		return text
	}
	return "fail"
}

func handleInventoryImportConfirm(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	payload, err := decodeLegacyPreview(stringValue(body["preview_id"]), stringValue(body["preview_digest"]))
	if err != nil || payload.Kind != "inventory_import" {
		writeLegacyError(c, 400004, "invalid or expired preview")
		return
	}
	projectID := numberValue(body["project_id"])
	if projectID == 0 {
		// 旧 confirm 不带 project_id，从预览中的项目仓库推断。
		for _, row := range payload.Rows {
			if spec, ok := row["spec"].(map[string]any); ok {
				projectID = numberValue(spec["project_id"])
				if projectID > 0 {
					break
				}
			}
		}
	}
	if projectID == 0 {
		writeLegacyError(c, 400002, "project_id is required")
		return
	}
	created := make([]any, 0)
	failed := make([]string, 0)
	for _, row := range payload.Rows {
		if stringValue(row["action"]) == "error" {
			continue
		}
		spec, _ := row["spec"].(map[string]any)
		if spec == nil || stringValue(spec["name"]) == "" {
			continue
		}
		name := stringValue(spec["name"])
		arch := stringValue(spec["arch"])
		if arch == "" {
			arch = "x86_64"
		}
		mirrorPath := "/legacy/"
		for _, part := range []string{stringValue(spec["system_product"]), stringValue(spec["product_version"]), name} {
			if part != "" {
				mirrorPath += legacySlug(part) + "/"
			}
		}
		mirrorPath = strings.TrimSuffix(mirrorPath, "/")
		requestPayload, _ := json.Marshal(map[string]any{
			"name": name, "package_format": "rpm", "arch": arch, "mirror_path": mirrorPath,
			"description":              stringValue(spec["description"]),
			"system_product":           stringValue(spec["system_product"]),
			"product_version":          stringValue(spec["product_version"]),
			"type":                     legacyRepoType(spec["type"]),
			"gpg_policy":               legacyGPGPolicy(spec["gpg_policy"]),
			"sync_mode":                legacySyncMode(spec["sync_mode"]),
			"bandwidth_limit_bytes":    numberValue(spec["bandwidth_limit_bytes"]),
			"max_parallel_downloads":   numberValue(spec["max_parallel_downloads"]),
			"metadata_signing_key_ref": stringValue(spec["metadata_signing_key_ref"]),
			"allow_upload":             legacyBool(spec["allow_upload"]),
			"primary_storage_node_id":  stringValue(spec["primary_storage_node_id"]),
		})
		data, err := callLegacyAPI(ctx, token, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%d/repositories", projectID), requestPayload)
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s: %s", name, err.Error()))
			continue
		}
		if repo, ok := data["repository"].(map[string]any); ok {
			created = append(created, repo)
			repositoryID := numberValue(repo["id"])
			if upstream := stringValue(spec["upstream_url"]); upstream != "" {
				sourcePayload, _ := json.Marshal(map[string]any{"name": "legacy-upstream", "url": upstream})
				_, _ = callLegacyAPI(ctx, token, http.MethodPost,
					fmt.Sprintf("/api/v1/repositories/%d/sources", repositoryID), sourcePayload)
			}
			if include := stringSlice(spec["include_packages"]); len(include) > 0 {
				_ = setLegacyRepositoryFilters(ctx, token, repositoryID, include, nil)
			}
			if exclude := stringSlice(spec["exclude_packages"]); len(exclude) > 0 {
				_ = setLegacyRepositoryFilters(ctx, token, repositoryID, nil, exclude)
			}
		}
	}
	status := "success"
	if len(failed) > 0 {
		status = "partial"
	}
	writeLegacyData(c, map[string]any{
		"job": map[string]any{
			"project_id": projectID, "status": status, "conflict_strategy": payload.Action,
			"created_at": time.Now().UTC().Format(time.RFC3339), "error_message": strings.Join(failed, "; "),
		},
		"repositories": created,
	})
}
