// Package legacytrpc 提供旧 tRPC 契约的兼容入口。
//
// 不运行旧 footstone/sysdiagnose/msg-etl，也不反向代理旧控制面：
// 每个旧方法在新 REST 上做参数映射、调用与响应转换。
package legacytrpc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"github.com/tuxbuddy/manage-service/internal/transport/legacymetrics"
)

var serviceRoutes = []struct {
	prefix string
	routes map[string]route
}{
	{"/trpc.manage.repository.RepositoryService", repositoryRoutes},
	{"/trpc.manage.footstone.Instance", footstoneRoutes},
	{"/trpc.manage.footstone.Project", footstoneRoutes},
	{"/trpc.manage.footstone.Cluster", footstoneRoutes},
	{"/trpc.manage.footstone.Footstone", footstoneRoutes},
	{"/trpc.manage.footstone.User", footstoneRoutes},
	{"/trpc.manage.footstone.Permission", footstoneRoutes},
	{"/trpc.manage.footstone.Audit", footstoneRoutes},
	{"/trpc.manage.footstone.MetricsMeta", footstoneRoutes},
	{"/trpc.manage.footstone.UserFavorite", footstoneRoutes},
	{"/trpc.manage.sysdiagnose.Project", footstoneRoutes},
	{"/trpc.manage.msg_etl.Metrics", footstoneRoutes},
	{"/trpc.manage.common.Common", footstoneRoutes},
	{"/trpc.manage.common.NullService", footstoneRoutes},
	{"/trpc.manage.dependence.Dependence", footstoneRoutes},
	{"/trpc.manage.dependence.Authenticator", footstoneRoutes},
	{"/trpc.manage.footstone.Infrastructure", footstoneRoutes},
	{"/trpc.manage.repositorynode.RepositoryNodeInternalService", repositoryNodeRoutes},
	{"/trpc.manage.repositorynode.RepositoryNodeBootstrapService", repositoryNodeRoutes},
	{"/trpc.manage.footstone.repositorynode.RepositoryNodeInternalService", repositoryNodeRoutes},
	{"/trpc.manage.footstone.repositorynode.RepositoryNodeBootstrapService", repositoryNodeRoutes},
}

// Register 注册旧 tRPC HTTP 入口。
func Register(h *server.Hertz) {
	for _, item := range serviceRoutes {
		prefix := item.prefix
		routes := item.routes
		handler := func(ctx context.Context, c *app.RequestContext) {
			handle(ctx, c, prefix, routes, string(c.Param("method")))
		}
		h.POST(prefix+"/:method", handler)
		// 旧契约前缀双收：ocmanager（旧调用方与二进制网关的契约原名）+
		// manage（改名后的控制面/前端）。两个前缀走同一份 routes，无逻辑分叉。
		if alt := alternatePrefix(prefix); alt != "" {
			h.POST(alt+"/:method", handler)
		}
	}
}

// alternatePrefix 在 /trpc.manage. 与 /trpc.ocmanager. 两品牌前缀间互换；
// 不带品牌前缀时返回空（不应发生——serviceRoutes 全部带前缀）。
func alternatePrefix(prefix string) string {
	if rest, ok := strings.CutPrefix(prefix, "/trpc.manage."); ok {
		return "/trpc.ocmanager." + rest
	}
	if rest, ok := strings.CutPrefix(prefix, "/trpc.ocmanager."); ok {
		return "/trpc.manage." + rest
	}
	return ""
}

// handle 是旧 tRPC JSON HTTP 入口的统一分发器。
// service 是旧契约服务全名（如 /trpc.manage.repository.RepositoryService），
// 仅用于调用量打点，不影响路由行为。
func handle(ctx context.Context, c *app.RequestContext, service string, routes map[string]route, method string) {
	// 弃用提示（issue #5 建议方案 3）：响应头携带废弃标记，客户端可据此
	// 监控迁移进度；下线节奏见 docs/PARITY.md「Legacy Adapter 弃用节奏」。
	c.Header("Deprecation", "true")
	c.Header("Warning", `299 - "legacy tRPC contract is deprecated; migrate to /api/v1 REST"`)

	rt, ok := routes[method]
	if !ok || (rt.Path == "" && rt.Special == "") {
		// 未实现方法用固定标签计数：method 来自用户输入，直接做 label
		// 会被随机路径撑爆序列。
		legacymetrics.CountTRPC(service, "unimplemented", legacymetrics.TransportJSONHTTP)
		writeLegacyError(c, 501001, "legacy method not implemented: "+method)
		return
	}
	legacymetrics.CountTRPC(service, method, legacymetrics.TransportJSONHTTP)
	body := map[string]any{}
	if raw, bodyErr := c.Body(); bodyErr == nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			writeLegacyError(c, 400001, "invalid JSON body")
			return
		}
	}
	body = normalizeLegacyBody(body)
	token := legacyToken(c)

	if handleLegacyCompat(ctx, c, token, rt.Special, rt.Sub, body) {
		return
	}

	switch rt.Special {
	case "login":
		handleLogin(ctx, c, body)
		return
	case "me":
		proxyAndTransform(ctx, c, token, "GET", "/api/v1/auth/me", nil, "", false, transformMe)
		return
	case "projects_clusters":
		handleProjectsAndClusters(ctx, c, token)
		return
	case "modify_project":
		handleModifyProject(ctx, c, token, body)
		return
	case "add_cluster_mapping":
		handleAddClusterMapping(ctx, c, token, body)
		return
	case "agent_by_ip", "agent_packages", "agent_patches", "agent_sysargs", "agent_ips", "agent_delete":
		handleAgentSpecial(ctx, c, token, rt.Special, body)
		return
	case "noop":
		writeLegacyData(c, map[string]any{})
		return
	case "unsupported":
		writeLegacyError(c, 501002, "legacy method is not supported by design")
		return
	case "agent_has":
		ip := stringValue(body["ip"])
		writeLegacyData(c, map[string]any{"has": resolveAgentID(ctx, token, ip) > 0})
		return
	case "agents_has":
		ips, _ := body["ips"].([]any)
		has := make([]bool, 0, len(ips))
		for _, item := range ips {
			has = append(has, resolveAgentID(ctx, token, stringValue(item)) > 0)
		}
		writeLegacyData(c, map[string]any{"has": has})
		return
	case "list_menus":
		proxyRoute(ctx, c, token, rt, body, func(data map[string]any) map[string]any {
			if list, ok := data["list"]; ok {
				data["menus"] = list
			}
			if _, ok := data["global"]; !ok {
				data["global"] = []any{}
			}
			return data
		})
		return
	case "quick_search":
		if body["keyword"] == nil {
			body["keyword"] = body["ip"]
		}
		proxyRoute(ctx, c, token, rt, body, func(data map[string]any) map[string]any {
			if list, ok := data["list"].([]any); ok {
				converted := make([]any, 0, len(list))
				for _, item := range list {
					row, _ := item.(map[string]any)
					if row == nil {
						continue
					}
					converted = append(converted, map[string]any{
						"instance_id":   row["id"],
						"project_id":    row["project_id"],
						"project_name":  row["project_name"],
						"agent_version": row["agent_version"],
						"agent":         legacyQuickAgentFlag(row),
						"os_name":       row["os_name"],
						"uuid":          row["agent_uuid"],
						"ip":            row["ip"],
						"hostname":      row["hostname"],
						"status":        row["status"],
					})
				}
				data["list"] = converted
			}
			return data
		})
		return
	case "node_stats":
		proxyRoute(ctx, c, token, rt, body, func(data map[string]any) map[string]any {
			list, _ := data["list"].([]any)
			online := 0
			for _, item := range list {
				if row, ok := item.(map[string]any); ok && stringValue(row["status"]) == "online" {
					online++
				}
			}
			data["total_nodes"] = len(list)
			data["online_nodes"] = online
			return data
		})
		return
	case "metrics_meta":
		proxyRoute(ctx, c, token, rt, body, func(data map[string]any) map[string]any {
			if list, ok := data["list"].([]any); ok {
				for _, item := range list {
					if row, ok := item.(map[string]any); ok {
						row["metric_name"] = row["metrics_name"]
						row["ch_name"] = row["metrics_ch_name"]
					}
				}
			}
			return data
		})
		return
	case "list_actions":
		proxyRoute(ctx, c, token, rt, body, func(data map[string]any) map[string]any {
			if list, ok := data["list"].([]any); ok {
				converted := make([]any, 0, len(list))
				for _, item := range list {
					if row, ok := item.(map[string]any); ok {
						converted = append(converted, oldAction(row))
					}
				}
				data["list"] = converted
			}
			return data
		})
		return
	case "describe_action":
		proxyRoute(ctx, c, token, rt, body, func(data map[string]any) map[string]any {
			row, _ := data["action"].(map[string]any)
			if row == nil {
				return data
			}
			return oldActionDetail(row)
		})
		return
	case "describe_cmd":
		proxyRoute(ctx, c, token, rt, body, func(data map[string]any) map[string]any {
			row, _ := data["command"].(map[string]any)
			if row == nil {
				return data
			}
			if builtin, _ := row["builtin"].(bool); builtin {
				row["user"] = "global"
			} else {
				row["user"] = row["creator_name"]
			}
			if content, ok := row["content"]; ok {
				row["cmd_template"] = content
				row["cmd"] = content
			}
			row["command_id"] = stringValue(row["id"])
			return row
		})
		return
	case "build_cmd":
		handleBuildCmd(ctx, c, token, body)
		return
	case "run_actions":
		handleRunActions(ctx, c, token, body)
		return
	case "node_bootstrap", "node_renew_certificate", "node_heartbeat", "node_claim",
		"node_task_heartbeat", "node_prepare_commit", "node_confirm_commit",
		"node_report_failure", "node_distribution":
		handleRepositoryNodeSpecial(ctx, c, rt.Special, body)
		return
	}

	path, ok := resolveLegacyPath(ctx, rt.Path, body)
	if !ok {
		writeLegacyError(c, 400002, "missing path parameter: "+rt.Path)
		return
	}
	var payload []byte
	if rt.Method != "GET" && rt.Method != "DELETE" && rt.Method != "HEAD" {
		clean := make(map[string]any, len(body))
		for key, value := range body {
			if strings.Contains(rt.Path, "{"+key+"}") {
				continue
			}
			clean[key] = value
		}
		payload, _ = json.Marshal(clean)
	}
	if rt.Method == "GET" || rt.Method == "DELETE" {
		path = path + "?" + legacyQuery(body).Encode()
	}
	if rt.Special == "export" {
		raw, contentType, err := fetch(ctx, token, rt.Method, path, payload)
		if err != nil {
			writeLegacyError(c, 500001, err.Error())
			return
		}
		writeLegacyData(c, map[string]any{
			"file_name": "export.csv", "content_type": contentType, "content": string(raw),
		})
		return
	}
	if rt.Blob {
		raw, contentType, err := fetch(ctx, token, rt.Method, path, payload)
		if err != nil {
			writeLegacyError(c, 500001, err.Error())
			return
		}
		c.SetContentType(contentType)
		c.Data(200, contentType, raw)
		return
	}
	proxyAndTransform(ctx, c, token, rt.Method, path, payload, rt.ListKey, false, nil)
}

type transformFunc func(data map[string]any) map[string]any

func proxyRoute(ctx context.Context, c *app.RequestContext, token string, rt route, body map[string]any,
	fn transformFunc,
) {
	path, ok := resolveLegacyPath(ctx, rt.Path, body)
	if !ok {
		writeLegacyError(c, 400002, "missing path parameter: "+rt.Path)
		return
	}
	var payload []byte
	if rt.Method != "GET" && rt.Method != "DELETE" {
		clean := make(map[string]any, len(body))
		for key, value := range body {
			if strings.Contains(rt.Path, "{"+key+"}") {
				continue
			}
			clean[key] = value
		}
		payload, _ = json.Marshal(clean)
	} else {
		path = path + "?" + legacyQuery(body).Encode()
	}
	proxyAndTransform(ctx, c, token, rt.Method, path, payload, rt.ListKey, false, fn)
}

func legacyQuickAgentFlag(row map[string]any) int {
	if installed, ok := row["agent_installed"].(bool); ok && !installed {
		return 1
	}
	return 2
}

func oldAction(row map[string]any) map[string]any {
	return map[string]any{
		"task_id":     stringValue(row["id"]),
		"status":      row["status"],
		"create_time": row["created_at"],
		"type":        row["command_title"],
		"operator":    row["operator_name"],
		"ip":          row["agent_ip"],
	}
}

func oldActionDetail(row map[string]any) map[string]any {
	out := oldAction(row)
	out["msg"] = row["error"]
	out["output"] = row["output"]
	out["exit_code"] = row["exit_code"]
	out["cmd_id"] = row["command_id"]
	out["params"] = row["params"]
	out["start_time"] = row["started_at"]
	out["end_time"] = row["finished_at"]
	return out
}

func proxyAndTransform(ctx context.Context, c *app.RequestContext, token, method, path string, payload []byte,
	listKey string, blob bool, fn transformFunc,
) {
	raw, contentType, err := fetch(ctx, token, method, path, payload)
	if err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	if blob {
		c.SetContentType(contentType)
		c.Data(200, contentType, raw)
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
	var data any
	if len(env.Data) > 0 {
		_ = json.Unmarshal(env.Data, &data)
	}
	if obj, ok := data.(map[string]any); ok {
		if fn != nil {
			obj = fn(obj)
		}
		if listKey != "" {
			if list, ok := obj["list"].([]any); ok {
				obj[listKey] = list
				total := numberValue(obj["total"])
				if total == 0 {
					total = uint64(len(list))
				}
				page := numberValue(obj["page"])
				if page == 0 {
					page = 1
				}
				pageSize := numberValue(obj["page_size"])
				if pageSize == 0 {
					pageSize = uint64(len(list))
				}
				obj["page_response"] = map[string]any{
					"count": total, "page_number": page, "page_size": pageSize,
				}
			}
		}
		data = obj
	}
	writeLegacyData(c, data)
}

func transformMe(data map[string]any) map[string]any {
	if user, ok := data["user"].(map[string]any); ok {
		data["user"] = oldUser(user)
	}
	return data
}

func handleLogin(ctx context.Context, c *app.RequestContext, body map[string]any) {
	username := stringValue(body["loginname"])
	if username == "" {
		username = stringValue(body["username"])
	}
	password := stringValue(body["password"])
	payload, _ := json.Marshal(map[string]any{"username": username, "password": password})
	raw, _, err := fetch(ctx, "", "POST", "/api/v1/auth/login", payload)
	if err != nil {
		writeLegacyError(c, 401001, err.Error())
		return
	}
	var env struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Token string         `json:"token"`
			User  map[string]any `json:"user"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Code != 0 {
		msg := env.Message
		if msg == "" {
			msg = "登录失败"
		}
		writeLegacyError(c, 401001, msg)
		return
	}
	writeLegacyData(c, map[string]any{
		"jwt_token": env.Data.Token, "jwt_key": "X-Token", "user": oldUser(env.Data.User),
	})
}

func oldUser(user map[string]any) map[string]any {
	out := map[string]any{
		"id":             user["id"],
		"login_name":     user["username"],
		"full_name":      user["display_name"],
		"email":          user["email"],
		"is_super_admin": user["is_super_admin"],
		"user_type":      0,
	}
	if isSuper, _ := user["is_super_admin"].(bool); isSuper {
		out["roles"] = []map[string]any{{"module_id": "0", "role_id": "global", "role_name": "超级管理员"}}
	} else {
		out["roles"] = []map[string]any{}
	}
	return out
}

func handleProjectsAndClusters(ctx context.Context, c *app.RequestContext, token string) {
	raw, _, err := fetch(ctx, token, "GET", "/api/v1/projects?page=1&page_size=500", nil)
	if err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	var env struct {
		Code int `json:"code"`
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Code != 0 {
		writeLegacyError(c, 500002, "load projects failed")
		return
	}
	for _, project := range env.Data.List {
		projectID := numberValue(project["id"])
		clusterRaw, _, clusterErr := fetch(ctx, token, "GET",
			fmt.Sprintf("/api/v1/projects/%d/clusters", int64(projectID)), nil)
		clusters := []any{}
		if clusterErr == nil {
			var clusterEnv struct {
				Code int `json:"code"`
				Data struct {
					List []any `json:"list"`
				} `json:"data"`
			}
			if json.Unmarshal(clusterRaw, &clusterEnv) == nil && clusterEnv.Code == 0 {
				clusters = clusterEnv.Data.List
			}
		}
		convertedClusters := make([]any, 0, len(clusters))
		for _, cluster := range clusters {
			if row, ok := cluster.(map[string]any); ok {
				convertedClusters = append(convertedClusters, oldClusterInfo(row))
			}
		}
		project["cluster_info"] = convertedClusters
		project["creator"] = ""
	}
	writeLegacyData(c, map[string]any{"projects": env.Data.List})
}

func handleModifyProject(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(body["project_id"])
	payload, _ := json.Marshal(map[string]any{
		"name": stringValue(body["name"]), "description": stringValue(body["description"]),
	})
	if _, _, err := fetch(ctx, token, "PATCH", fmt.Sprintf("/api/v1/projects/%d", int64(projectID)), payload); err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	profile, _ := json.Marshal(map[string]any{
		"en_name": stringValue(body["en_name"]), "organization": stringValue(body["organization"]),
	})
	raw, _, err := fetch(ctx, token, "PATCH", fmt.Sprintf("/api/v1/projects/%d/profile", int64(projectID)), profile)
	if err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	var env struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	_ = json.Unmarshal(raw, &env)
	var data map[string]any
	_ = json.Unmarshal(env.Data, &data)
	writeLegacyData(c, data)
}

func handleAddClusterMapping(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(body["project_id"])
	clusterID := numberValue(body["cluster_id"])
	ips := []string{}
	rawIPs := stringValue(body["ips"])
	for _, item := range strings.FieldsFunc(rawIPs, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\t'
	}) {
		if item = strings.TrimSpace(item); item != "" {
			ips = append(ips, item)
		}
	}
	if len(ips) == 0 {
		if ip := stringValue(body["ip"]); ip != "" {
			ips = append(ips, ip)
		}
	}
	if len(ips) == 0 {
		writeLegacyError(c, 400002, "ips is required")
		return
	}
	assigned := 0
	failures := make([]string, 0)
	for _, ip := range ips {
		payload, _ := json.Marshal(map[string]any{
			"cluster_id": clusterID,
			"instance": map[string]any{
				"agent_uuid": stringValue(body["instance_uuid"]), "ip": ip,
				"asset_id": stringValue(body["asset_id"]),
			},
		})
		if _, err := callLegacyAPI(ctx, token, "POST",
			fmt.Sprintf("/api/v1/projects/%d/cluster-instance-mappings", projectID), payload); err != nil {
			failures = append(failures, ip+": "+err.Error())
			continue
		}
		assigned++
	}
	writeLegacyData(c, map[string]any{"ok": len(failures) == 0, "assigned": assigned, "failures": failures})
}

func handleBuildCmd(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(body["project_id"])
	commandID := numberValue(firstValue(body, "command_id", "cmd_id", "id"))
	payload, _ := json.Marshal(map[string]any{"params": legacyParams(body["params"])})
	path := fmt.Sprintf("/api/v1/projects/%d/commands/%d/preview", int64(projectID), int64(commandID))
	raw, _, err := fetch(ctx, token, "POST", path, payload)
	if err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	var env struct {
		Code int `json:"code"`
		Data struct {
			CommandLine string `json:"command_line"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &env) != nil || env.Code != 0 {
		writeLegacyError(c, 500003, "build command failed")
		return
	}
	writeLegacyData(c, map[string]any{"cmd": env.Data.CommandLine})
}

func handleRunActions(ctx context.Context, c *app.RequestContext, token string, body map[string]any) {
	projectID := numberValue(body["project_id"])
	commandID := numberValue(firstValue(body, "command_id", "cmd_id", "id"))
	ips := []string{}
	switch typed := body["ip"].(type) {
	case string:
		if typed != "" {
			ips = append(ips, typed)
		}
	case []any:
		for _, item := range typed {
			if ip := stringValue(item); ip != "" {
				ips = append(ips, ip)
			}
		}
	}
	agentIDs := make([]uint64, 0, len(ips))
	for _, ip := range ips {
		if id := resolveAgentID(ctx, token, ip); id > 0 {
			agentIDs = append(agentIDs, id)
		}
	}
	if len(agentIDs) == 0 {
		writeLegacyError(c, 400003, "no matching agents for ip list")
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"agent_ids": agentIDs, "params": legacyParams(body["params"]),
	})
	path := fmt.Sprintf("/api/v1/projects/%d/commands/%d/run", int64(projectID), int64(commandID))
	raw, _, err := fetch(ctx, token, "POST", path, payload)
	if err != nil {
		writeLegacyError(c, 500001, err.Error())
		return
	}
	var env struct {
		Code int `json:"code"`
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &env) != nil || env.Code != 0 {
		writeLegacyError(c, 500003, "run command failed")
		return
	}
	ids := make([]string, 0, len(env.Data.List))
	for _, item := range env.Data.List {
		ids = append(ids, stringValue(item["id"]))
	}
	writeLegacyData(c, map[string]any{"task_id": ids})
}

func legacyParams(value any) map[string]string {
	out := map[string]string{}
	switch typed := value.(type) {
	case map[string]any:
		for key, item := range typed {
			out[key] = stringValue(item)
		}
	case []any:
		for _, item := range typed {
			row, _ := item.(map[string]any)
			if row == nil {
				continue
			}
			name := stringValue(row["name"])
			if name == "" {
				continue
			}
			value := stringValue(row["value"])
			if value == "" {
				value = stringValue(row["default"])
			}
			out[name] = value
		}
	}
	return out
}

func firstValue(body map[string]any, keys ...string) any {
	for _, key := range keys {
		if value, ok := body[key]; ok && stringValue(value) != "" {
			return value
		}
	}
	return nil
}

func handleAgentSpecial(ctx context.Context, c *app.RequestContext, token, kind string, body map[string]any) {
	agentID := lookupAgentID(ctx, body)
	if agentID == 0 {
		ip := stringValue(body["ip"])
		if ip == "" {
			ip = stringValue(body["instance_ip"])
		}
		if ip != "" {
			agentID = resolveAgentID(ctx, token, ip)
		}
	}
	if agentID == 0 {
		writeLegacyError(c, 400003, "agent_id or ip is required")
		return
	}
	switch kind {
	case "agent_by_ip":
		proxyAndTransform(ctx, c, token, "GET", fmt.Sprintf("/api/v1/agents/%d", int64(agentID)),
			nil, "", false, func(data map[string]any) map[string]any {
				if agent, ok := data["agent"].(map[string]any); ok {
					data["instance"] = oldInstanceDetail(ctx, agent)
				}
				return data
			})
	case "agent_packages":
		proxyAndTransform(ctx, c, token, "GET", fmt.Sprintf("/api/v1/agents/%d/packages", int64(agentID)),
			nil, "packages", false, nil)
	case "agent_ips":
		proxyAndTransform(ctx, c, token, "GET", fmt.Sprintf("/api/v1/agents/%d/ips", int64(agentID)),
			nil, "ips", false, nil)
	case "agent_patches", "agent_sysargs":
		raw, _, err := fetch(ctx, token, "GET", fmt.Sprintf("/api/v1/agents/%d/inventory", int64(agentID)), nil)
		if err != nil {
			writeLegacyError(c, 500001, err.Error())
			return
		}
		var env struct {
			Code int            `json:"code"`
			Data map[string]any `json:"data"`
		}
		_ = json.Unmarshal(raw, &env)
		if kind == "agent_patches" {
			writeLegacyData(c, map[string]any{"patches": env.Data["patches"]})
		} else {
			writeLegacyData(c, map[string]any{"system_args": env.Data["system_args"]})
		}
	case "agent_delete":
		proxyAndTransform(ctx, c, token, "DELETE", fmt.Sprintf("/api/v1/agents/%d", int64(agentID)),
			nil, "", false, nil)
	}
}

func resolveAgentID(ctx context.Context, token, ip string) uint64 {
	raw, _, err := fetch(ctx, token, "GET", "/api/v1/instances/quick-search?keyword="+url.QueryEscape(ip), nil)
	if err != nil {
		return 0
	}
	var env struct {
		Code int `json:"code"`
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &env) != nil || env.Code != 0 || len(env.Data.List) == 0 {
		return 0
	}
	return numberValue(env.Data.List[0]["id"])
}

func resolvePath(template string, body map[string]any) (string, bool) {
	path := template
	for {
		start := strings.Index(path, "{")
		if start < 0 {
			return path, true
		}
		end := strings.Index(path[start:], "}")
		if end < 0 {
			return path, false
		}
		end += start
		field := path[start+1 : end]
		value := pathValue(body, field)
		if value == "" {
			return path, false
		}
		path = path[:start] + url.PathEscape(value) + path[end+1:]
	}
}

func pathValue(body map[string]any, field string) string {
	if value := stringValue(body[field]); value != "" {
		return value
	}
	aliases := map[string][]string{
		"repository_id":   {"repositoryId", "id"},
		"project_id":      {"projectId", "module_id"},
		"task_id":         {"taskId"},
		"storage_node_id": {"storageNodeId", "node_id"},
		"distribution_id": {"distributionId"},
		"upload_id":       {"uploadId"},
		"package_id":      {"packageId"},
		"analysis_id":     {"analysisId", "session_id"},
		"command_id":      {"commandId", "cmd_id", "id"},
		"action_id":       {"actionId", "action_task_id", "task_id"},
		"key_id":          {"keyId", "gpg_key_id", "id"},
		"artifact_id":     {"artifactId", "id"},
		"cluster_id":      {"clusterId"},
		"install_id":      {"installId", "task_id"},
		"chunk_index":     {"chunk_index", "chunkIndex", "index"},
		"user_id":         {"userId", "id"},
		"business_id":     {"businessId", "id"},
		"department_id":   {"departmentId", "id"},
		"agent_id":        {"agentId", "id"},
	}
	for _, alias := range aliases[field] {
		if value := stringValue(body[alias]); value != "" {
			return value
		}
	}
	if number := numberValue(body[field]); number > 0 {
		return strconv.FormatUint(number, 10)
	}
	return ""
}

func legacyQuery(body map[string]any) url.Values {
	values := url.Values{}
	for key, value := range body {
		if key == "page_request" || key == "module_id" {
			continue
		}
		switch typed := value.(type) {
		case string:
			if typed != "" {
				values.Set(key, typed)
			}
		case float64:
			values.Set(key, strconv.FormatFloat(typed, 'f', -1, 64))
		case bool:
			values.Set(key, strconv.FormatBool(typed))
		case []any:
			for _, item := range typed {
				values.Add(key, stringValue(item))
			}
		}
	}
	if pr, ok := body["page_request"].(map[string]any); ok {
		if page := numberValue(pr["page_number"]); page > 0 {
			values.Set("page", strconv.FormatUint(page, 10))
		}
		if size := numberValue(pr["page_size"]); size > 0 {
			values.Set("page_size", strconv.FormatUint(size, 10))
		}
	}
	return values
}

// handleRepositoryNodeSpecial 把旧 mTLS 节点内部 RPC 适配到新的节点 token 接入端点。
// 旧调用方需要通过 X-Repository-Node-Token 或 body.node_token 提供节点 token。
func handleRepositoryNodeSpecial(ctx context.Context, c *app.RequestContext, special string, body map[string]any) {
	nodeToken := strings.TrimSpace(string(c.GetHeader("X-Repository-Node-Token")))
	if nodeToken == "" {
		nodeToken = stringValue(body["node_token"])
	}
	switch special {
	case "node_bootstrap":
		token := stringValue(body["bootstrap_token"])
		if token == "" {
			token = nodeToken
		}
		version := stringValue(body["version"])
		if version == "" {
			version = stringValue(body["architecture"])
		}
		payload, _ := json.Marshal(map[string]any{"token": token, "version": version})
		data, err := callNodeAPI(ctx, http.MethodPost, "/api/v1/repository-node/enroll", payload, "")
		if err != nil {
			// 兼容 CreateRepositoryNodeEnrollment 返回的节点 token（非一次性 enrollment token）。
			if strings.TrimSpace(token) == "" {
				writeLegacyError(c, 500001, err.Error())
				return
			}
			var node model.RepositoryStorageNode
			if lookupErr := db.GetDB().WithContext(ctx).Where("secret = ?", token).First(&node).Error; lookupErr != nil {
				writeLegacyError(c, 500001, err.Error())
				return
			}
			data = map[string]any{"node_id": node.ID, "node_token": node.Secret,
				"name": node.Name, "project_id": node.ProjectID}
		}
		writeLegacyData(c, map[string]any{
			"storage_node_id": stringValue(data["node_id"]), "node_id": data["node_id"],
			"node_token": stringValue(data["node_token"]), "certificate_pem": "",
			"ca_certificate_pem": "", "serial_number": "", "fingerprint": "",
		})
	case "node_renew_certificate":
		// 新系统使用节点 token，不再签发客户端证书；保留空证书响应以兼容调用方。
		writeLegacyData(c, map[string]any{
			"storage_node_id": stringValue(body["storage_node_id"]),
			"certificate_pem": "", "ca_certificate_pem": "", "serial_number": "", "fingerprint": "",
		})
	case "node_heartbeat":
		nodeID := nodeIDValue(body)
		version := stringValue(body["worker_version"])
		if version == "" {
			version = stringValue(body["version"])
		}
		payload, _ := json.Marshal(map[string]any{"node_id": nodeID, "version": version})
		if _, err := callNodeAPI(ctx, http.MethodPost, "/api/v1/repository-node/heartbeat", payload, nodeToken); err != nil {
			writeLegacyError(c, 500001, err.Error())
			return
		}
		writeLegacyData(c, map[string]any{
			"server_time":            time.Now().UTC().Format(time.RFC3339),
			"next_heartbeat_seconds": 30, "node_enabled": true,
		})
	case "node_claim":
		nodeID := nodeIDValue(body)
		payload, _ := json.Marshal(map[string]any{"node_id": nodeID, "limit": 1})
		data, err := callNodeAPI(ctx, http.MethodPost, "/api/v1/repository-node/tasks/claim", payload, nodeToken)
		if err != nil {
			writeLegacyError(c, 500001, err.Error())
			return
		}
		var task any
		if list, ok := data["list"].([]any); ok && len(list) > 0 {
			if row, ok := list[0].(map[string]any); ok {
				task = oldNodeTaskSpec(row, nodeID)
			}
		}
		writeLegacyData(c, map[string]any{"task": task})
	case "node_task_heartbeat":
		taskID := stringValue(body["task_id"])
		payload, _ := json.Marshal(map[string]any{
			"node_id": nodeIDValue(body), "progress": int(numberValue(body["progress_percent"])),
		})
		path := "/api/v1/repository-node/tasks/" + url.PathEscape(taskID) + "/heartbeat"
		if _, err := callNodeAPI(ctx, http.MethodPost, path, payload, nodeToken); err != nil {
			writeLegacyError(c, 500001, err.Error())
			return
		}
		writeLegacyData(c, map[string]any{
			"lease_expires_at": time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339),
			"cancel_requested": false,
		})
	case "node_prepare_commit":
		status := legacyTaskStatus(body["completion_status"])
		result := map[string]any{
			"revision": stringValue(body["revision_id"]), "package_count": numberValue(body["package_count"]),
			"total_bytes": numberValue(body["total_bytes"]),
		}
		if status != "success" {
			result["error_code"] = stringValue(body["error_code"])
			result["error_message"] = stringValue(body["error_message"])
		}
		resultJSON, _ := json.Marshal(result)
		payload, _ := json.Marshal(map[string]any{
			"node_id": nodeIDValue(body), "status": status,
			"message": stringValue(body["error_message"]), "result": json.RawMessage(resultJSON),
		})
		path := "/api/v1/repository-node/tasks/" + url.PathEscape(stringValue(body["task_id"])) + "/commit"
		if _, err := callNodeAPI(ctx, http.MethodPost, path, payload, nodeToken); err != nil {
			writeLegacyError(c, 500001, err.Error())
			return
		}
		sum := sha256.Sum256([]byte(stringValue(body["task_id"]) + "|" +
			stringValue(body["worker_id"]) + "|" + stringValue(body["revision_id"])))
		writeLegacyData(c, map[string]any{
			"commit_token": hex.EncodeToString(sum[:]), "revision_id": stringValue(body["revision_id"]),
			"manifest_sha256": stringValue(body["manifest_sha256"]), "state": status,
		})
	case "node_confirm_commit":
		// PrepareTaskCommit 已按幂等方式落库，确认阶段无需再次写入。
		writeLegacyData(c, map[string]any{})
	case "node_report_failure":
		status := legacyTaskStatus(body["status"])
		if status == "success" {
			status = "failed"
		}
		result := map[string]any{
			"error_code":       stringValue(body["error_code"]),
			"error_message":    stringValue(body["error_message"]),
			"quarantine_count": numberValue(body["quarantine_count"]),
		}
		resultJSON, _ := json.Marshal(result)
		payload, _ := json.Marshal(map[string]any{
			"node_id": nodeIDValue(body), "status": status,
			"message": stringValue(body["error_message"]), "result": json.RawMessage(resultJSON),
		})
		path := "/api/v1/repository-node/tasks/" + url.PathEscape(stringValue(body["task_id"])) + "/commit"
		if _, err := callNodeAPI(ctx, http.MethodPost, path, payload, nodeToken); err != nil {
			writeLegacyError(c, 500001, err.Error())
			return
		}
		writeLegacyData(c, map[string]any{})
	case "node_distribution":
		// 真实分发已完成（提交任务时由控制面触发），这里返回成功状态。
		writeLegacyData(c, map[string]any{
			"distribution_id": stringValue(body["task_id"]),
			"tms_task_id":     stringValue(body["task_id"]), "status": 5,
		})
	}
}

func callNodeAPI(ctx context.Context, method, path string, payload []byte, nodeToken string) (map[string]any, error) {
	headers := map[string]string{}
	if nodeToken != "" {
		headers["X-Repository-Node-Token"] = nodeToken
	}
	raw, _, err := fetchWithHeaders(ctx, method, path, payload, headers)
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

func nodeIDValue(body map[string]any) uint64 {
	for _, key := range []string{"node_id", "storage_node_id", "tms_agent_id"} {
		if value := numberValue(body[key]); value > 0 {
			return value
		}
	}
	return 0
}

func legacyTaskStatus(value any) string {
	switch numberValue(value) {
	case 4:
		return "canceled"
	case 5:
		return "success"
	case 6, 7:
		return "failed"
	}
	text := strings.ToLower(stringValue(value))
	text = strings.TrimPrefix(text, "repository_task_status_")
	switch text {
	case "success", "partial_success":
		return "success"
	case "canceled", "cancelled":
		return "canceled"
	case "failed":
		return "failed"
	case "":
		return "success"
	default:
		return "failed"
	}
}

func oldNodeTaskSpec(row map[string]any, nodeID uint64) map[string]any {
	payload, _ := row["payload"].(map[string]any)
	repositoryID := numberValue(payload["repository_id"])
	if repositoryID == 0 {
		if spec, ok := payload["spec"].(map[string]any); ok {
			repositoryID = numberValue(spec["repository_id"])
		}
	}
	taskType := strings.TrimPrefix(stringValue(row["type"]), "repository_")
	payloadJSON := ""
	if len(payload) > 0 {
		raw, _ := json.Marshal(payload)
		payloadJSON = string(raw)
	}
	return map[string]any{
		"task_id":          stringValue(row["id"]),
		"repository_id":    strconv.FormatUint(repositoryID, 10),
		"storage_node_id":  strconv.FormatUint(nodeID, 10),
		"task_type":        oldNodeTaskType(taskType),
		"fencing_token":    numberValue(row["id"]),
		"lease_expires_at": time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339),
		"payload_json":     payloadJSON,
	}
}

func oldNodeTaskType(kind string) int {
	switch strings.ToLower(strings.TrimSpace(kind)) {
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
	default:
		return 0
	}
}

func fetch(ctx context.Context, token, method, path string, payload []byte) ([]byte, string, error) {
	headers := map[string]string{}
	if token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	return fetchWithHeaders(ctx, method, path, payload, headers)
}

func fetchWithHeaders(ctx context.Context, method, path string, payload []byte,
	headers map[string]string,
) ([]byte, string, error) {
	base := "http://127.0.0.1:18080"
	if conf.GlobalConfig != nil {
		port := conf.GlobalConfig.Server.Port
		if port > 0 {
			base = fmt.Sprintf("http://127.0.0.1:%d", port)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(payload))
	if err != nil {
		return nil, "", err
	}
	if payl := payload; len(payl) > 0 && method != "GET" && method != "DELETE" {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	// 单例客户端：适配层每调用新建 client 会丢弃 keep-alive 连接池，
	// 兼容层是纯转发，连接应跨请求复用。
	client := legacyBackendClient()
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode >= 500 {
		return nil, "", fmt.Errorf("backend HTTP %d", resp.StatusCode)
	}
	return raw, resp.Header.Get("Content-Type"), nil
}

// legacyBackendClient 返回进程级共享的转发客户端（配置固定，可安全复用）。
var legacyBackendOnce struct {
	sync.Once
	client *http.Client
}

func legacyBackendClient() *http.Client {
	legacyBackendOnce.Do(func() {
		legacyBackendOnce.client = &http.Client{Timeout: 10 * time.Minute}
	})
	return legacyBackendOnce.client
}

func legacyToken(c *app.RequestContext) string {
	for _, header := range []string{"X-Token", "Authorization"} {
		value := strings.TrimSpace(string(c.GetHeader(header)))
		if value == "" {
			continue
		}
		if strings.HasPrefix(value, "Bearer ") {
			return strings.TrimSpace(strings.TrimPrefix(value, "Bearer "))
		}
		return value
	}
	return ""
}

func writeLegacyData(c *app.RequestContext, data any) {
	body, _ := json.Marshal(map[string]any{"code": 0, "data": data})
	c.SetContentType("application/json; charset=utf-8")
	c.SetBodyString(string(body))
}

func writeLegacyError(c *app.RequestContext, code int, message string) {
	body, _ := json.Marshal(map[string]any{
		"success": false, "return_code": code, "error_message": message, "msg": message,
	})
	c.SetContentType("application/json; charset=utf-8")
	c.SetBodyString(string(body))
}

func stringValue(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case json.Number:
		return typed.String()
	case uint64:
		return strconv.FormatUint(typed, 10)
	case uint:
		return strconv.FormatUint(uint64(typed), 10)
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	default:
		return ""
	}
}

func numberValue(value any) uint64 {
	switch typed := value.(type) {
	case float64:
		if typed > 0 {
			return uint64(typed)
		}
	case string:
		parsed, _ := strconv.ParseUint(strings.TrimSpace(typed), 10, 64)
		return parsed
	case json.Number:
		parsed, _ := strconv.ParseUint(typed.String(), 10, 64)
		return parsed
	case uint64:
		return typed
	case uint:
		return uint64(typed)
	case int:
		if typed > 0 {
			return uint64(typed)
		}
	case int64:
		if typed > 0 {
			return uint64(typed)
		}
	}
	return 0
}
