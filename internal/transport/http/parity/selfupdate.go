// selfupdate.go 自助升级控制面（manage-agent#38 M4）。
//
// 三个面：
//  1. 清单发布 GET /api/v1/agent-releases/manifest —— 转发发布流水线的
//     预签名清单（agent-release-manifest/v1），原始 JSON 直出不包 resp 信封
//     （agent httpGet 要求 200 + body 即清单）；
//  2. 事件上报 POST /api/v1/agents/:agent_id/self-update-events —— agent 把
//     本地 journal 事件批量补报（agent 令牌鉴权，幂等去重）；
//  3. 控制台状态 GET /api/v1/agent-releases/status 与
//     GET /api/v1/agents/:agent_id/self-update-events —— 最新版本/结果查询。
//
// 字段契约与 manage-agent internal/selfupdate 逐字对齐，见
// internal/app/selfupdate 包注释。
package parity

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	ektErrors "github.com/oekit/pkg/errors"

	selfupdatesvc "github.com/tuxbuddy/manage-service/internal/app/selfupdate"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// maxSelfUpdateBatch 单次上报事件条数上限（防一次性大批次拖长请求）。
const maxSelfUpdateBatch = 500

// RegisterSelfUpdate 注册主监听器上的自助升级控制面路由。
func RegisterSelfUpdate(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/agent-releases/manifest", serveReleaseManifest)
	g.POST("/agents/:agent_id/self-update-events", reportSelfUpdateEvents)
	g.GET("/agents/:agent_id/self-update-events", listSelfUpdateEvents)
	g.GET("/agent-releases/status", selfUpdateStatus)
}

// RegisterSelfUpdateAgent 注册 agent 专用监听器上的自助升级路由。
// 控制台查询端点绝不上 agent 监听器：该监听器对非 agent 端点不做用户鉴权，
// 只暴露 agent 侧的清单拉取与事件上报两个端点。
func RegisterSelfUpdateAgent(h *server.Hertz) {
	h.GET("/api/v1/agent-releases/manifest", serveReleaseManifest)
	h.POST("/api/v1/agents/:agent_id/self-update-events", reportSelfUpdateEvents)
}

// serveReleaseManifest 服务清单：控制面已发布清单（M5 发布脚本 POST 落盘的
// RELEASE_DIR/manifest-<channel>.json）优先；未发布时兜底转发发布流水线
// 预签名清单（ManifestPath/ManifestURL）。结构校验在服务层完成，坏清单直接
// 报错（不落缓存、不转发），agent 侧收到非 200 记 manifest_failed。
// publishedManifest 读控制面已发布的清单；未发布（404）返回 raw=nil 走兜底，
// 其余错误（目录不可读等）如实上抛。AgentRelease 未接线（测试环境）同样兜底。
func publishedManifest(channel string) (raw []byte, source string, err error) {
	ar := S().AgentRelease
	if ar == nil {
		return nil, "", nil
	}
	raw, err = ar.GetManifest(channel)
	if err != nil {
		if be, ok := ektErrors.AsBizError(err); ok && be.StatusCode() == 404 {
			return nil, "", nil
		}
		return nil, "", err
	}
	return raw, "published", nil
}

func serveReleaseManifest(ctx context.Context, c *app.RequestContext) {
	raw, source, err := publishedManifest(c.Query("channel"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if raw == nil {
		raw, source, err = S().SelfUpdate.Manifest(ctx)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
	}
	c.SetContentType("application/json; charset=utf-8")
	c.Response.Header.Set("X-Manifest-Source", source)
	c.SetBodyString(string(raw))
}

// reportSelfUpdateEvents agent 批量上报 journal 事件。
//
// 请求体两种形态（二选一）：
//   - {"events":[{...}, ...]}   批量（推荐，pending-report 补报用）
//   - {...单个事件对象...}      单条
//
// 响应 {"accepted":n,"duplicates":m,"rejected":[{"index","id","reason"}]}：
// 有效条目入账，重复（同 event_id+agent_id）计入 duplicates，无效条目逐条
// 给出 reason —— agent 据此丢弃已接受条目、重试或丢弃被拒条目。
func reportSelfUpdateEvents(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	body, err := c.Body()
	if err != nil {
		resp.Fail(ctx, c, apperrors.BadRequest("read body failed"))
		return
	}
	events, err := decodeSelfUpdateEvents(body)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	result, err := S().SelfUpdate.Ingest(ctx, agentID, events)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, result)
}

// decodeSelfUpdateEvents 解析两种请求体形态。
func decodeSelfUpdateEvents(body []byte) ([]selfupdatesvc.Event, error) {
	var batch struct {
		Events []selfupdatesvc.Event `json:"events"`
	}
	if err := json.Unmarshal(body, &batch); err == nil && batch.Events != nil {
		if len(batch.Events) == 0 {
			return nil, apperrors.BadRequest("events is empty")
		}
		if len(batch.Events) > maxSelfUpdateBatch {
			return nil, apperrors.BadRequest(fmt.Sprintf("events exceeds batch limit %d", maxSelfUpdateBatch))
		}
		return batch.Events, nil
	}
	var single selfupdatesvc.Event
	if err := json.Unmarshal(body, &single); err != nil || strings.TrimSpace(single.Event) == "" {
		return nil, apperrors.BadRequest(`body must be {"events":[...]} or a single event object`)
	}
	return []selfupdatesvc.Event{single}, nil
}

// listSelfUpdateEvents 控制台：单节点自升级事件流（按项目可见性校验）。
func listSelfUpdateEvents(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if _, err := S().Agent.GetFor(ctx, user, agentID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	page := queryInt(c, "page", 1)
	pageSize := queryInt(c, "page_size", 20)
	rows, total, err := S().SelfUpdate.ListByAgent(ctx, agentID, page, pageSize)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, rows, total, page, pageSize)
}

// selfUpdateStatus 控制台：升级通道状态（清单最新版本 + fleet 事件聚合）。
func selfUpdateStatus(ctx context.Context, c *app.RequestContext) {
	if _, ok := requireUser(ctx, c); !ok {
		return
	}
	recent := queryInt(c, "recent", 20)
	if recent < 1 {
		recent = 1
	}
	if recent > 100 {
		recent = 100
	}
	mf, fleet, err := S().SelfUpdate.Status(ctx, recent)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"manifest": mf, "events": fleet})
}
