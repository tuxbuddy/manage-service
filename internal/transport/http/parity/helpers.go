// Package parity 提供 165 个旧 tRPC 能力中原生化 REST 接口的补充路由。
//
// 这些路由不经过 hz 生成，避免每次新增领域都重跑代码生成；统一使用
// internal/pkg/resp 的 {code,message,data} 信封，鉴权由全局 RequireAuth 完成。
package parity

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/ids"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func currentUser(ctx context.Context) (*model.User, bool) {
	return authsvc.UserFrom(ctx)
}

func requireUser(ctx context.Context, c *app.RequestContext) (*model.User, bool) {
	user, ok := currentUser(ctx)
	if !ok {
		resp.Fail(ctx, c, apperrors.Unauthorized("login required"))
		return nil, false
	}
	return user, true
}

func pathID(c *app.RequestContext, name string) (uint64, error) {
	raw := strings.TrimSpace(c.Param(name))
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, apperrors.BadRequest(name + " must be a positive integer")
	}
	return id, nil
}

func strconvParseUint(raw string) (uint64, error) {
	value, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil || value == 0 {
		return 0, apperrors.BadRequest("id must be a positive integer")
	}
	return value, nil
}

func pathInt(c *app.RequestContext, name string) (int, error) {
	raw := strings.TrimSpace(c.Param(name))
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		return 0, apperrors.BadRequest(name + " must be a non-negative integer")
	}
	return value, nil
}

func forbidden(message string) error {
	return apperrors.Forbidden(message)
}

// queryProjectID 解析 project_id query 参数（issue #75 等项目过滤入口）：
// 空 = 不指定（0）；非法值 400 project_id must be a positive integer。
func queryProjectID(c *app.RequestContext) (uint64, error) {
	raw := strings.TrimSpace(c.Query("project_id"))
	if raw == "" {
		return 0, nil
	}
	return ids.ParseProject(raw)
}

// queryAgentID 解析 agent_id query 参数：空 = 0（不指定节点）；非法值 400。
// 此前各 handler 用 strconv 忽略错误 / int 转 uint64，非法值会静默退化成
// 0（全节点）或溢出成巨大 id，查询语义与请求参数不一致。
func queryAgentID(c *app.RequestContext) (uint64, error) {
	return parseAgentIDQuery(c.Query("agent_id"))
}

func parseAgentIDQuery(raw string) (uint64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || value == 0 {
		return 0, apperrors.BadRequest("agent_id must be a positive integer")
	}
	return value, nil
}

// queryTimeRange 解析 from/to 时间窗参数（空 = 不指定）；任一非法即 400，
// 与列表/审计/聚合查询同一口径，不再静默退化成零值（不限）做全量扫描。
func queryTimeRange(c *app.RequestContext) (time.Time, time.Time, error) {
	from, err := parseTime(c.Query("from"))
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	to, err := parseTime(c.Query("to"))
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return from, to, nil
}

func queryInt(c *app.RequestContext, name string, fallback int) int {
	return queryIntOr(c.Query(name), fallback)
}

func queryIntOr(raw string, fallback int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return value
}

// queryPaging 统一归一列表接口的 page / page_size：查询与响应回显必须使用
// 同一组归一值，避免 page_size=500 时响应写 500 而实际只返回上限条数，
// 或 page_size=-1 绕过 LIMIT 把整表拉出来。
func queryPaging(c *app.RequestContext, defaultSize, maxSize int) (int, int) {
	return paging.Normalize(
		queryInt(c, "page", 1), queryInt(c, "page_size", defaultSize),
		defaultSize, maxSize)
}

// bindOptionalJSON preserves body-less calls from older clients.
func bindOptionalJSON(c *app.RequestContext, out any) error {
	if len(c.Request.Body()) == 0 {
		return nil
	}
	return bindJSON(c, out)
}

func bindJSON(c *app.RequestContext, out any) error {
	body, err := c.Body()
	if err != nil {
		return apperrors.BadRequest("read request body failed")
	}
	if err := json.Unmarshal(body, out); err != nil {
		// 与 hz 生成 handler 经 resp.BadRequest 收敛后的文案保持一致。
		return apperrors.BadRequest("request body is not valid JSON")
	}
	return nil
}

func queryBool(c *app.RequestContext, name string) bool {
	return strings.EqualFold(strings.TrimSpace(c.Query(name)), "true") ||
		strings.TrimSpace(c.Query(name)) == "1"
}
