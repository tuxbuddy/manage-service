package middleware

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	// idemKeyMaxLen 幂等键长度上限（列宽 128）：超限直接 400，避免
	// 超长键把唯一索引与响应快照行撑爆。
	idemKeyMaxLen = 128
	// idemLease in-progress 占位租约：处理进程崩溃后该时长即可被同键
	// 请求接管重放（业务侧三个端点都是「建记录即返回」，分钟级足够）。
	idemLease = 5 * time.Minute
	// idemInFlightWait 并发同键在途时的等待上限：短暂轮询等首次完成
	// 后回放（判据：命中响应与首次一致），超时按 409 提示稍后重试。
	idemInFlightWait = 2 * time.Second
	idemPollInterval = 50 * time.Millisecond
)

// idempotentEndpoints 受幂等键保护的写端点（method + 路由模板 FullPath）。
// 与 issue #29 点名的三类副作用面一一对应：命令下发、运维任务创建/重试、
// 仓库任务重试/取消。新增保护端点在此登记即可，无需改中间件逻辑。
var idempotentEndpoints = map[string]bool{
	"POST /api/v1/projects/:project_id/patch-plans/:plan_id/retry":         true,
	"POST /api/v1/projects/:project_id/job-executions":                     true,
	"POST /api/v1/projects/:project_id/job-executions/:execution_id/retry": true,
	"POST /api/v1/projects/:project_id/patch-plans":                        true,
	"POST /api/v1/projects/:project_id/remediation/plans":                  true,

	"POST /api/v1/projects/:project_id/commands/:command_id/run":     true, // 命令下发
	"POST /api/v1/projects/:project_id/ops-tasks":                    true, // 运维任务创建
	"POST /api/v1/ops-tasks/:task_id/retry":                          true, // 运维任务重试
	"POST /api/v1/repositories/:repository_id/tasks/:task_id/retry":  true, // 仓库任务重试
	"POST /api/v1/repositories/:repository_id/tasks/:task_id/cancel": true, // 仓库任务取消
}

// IdempotencyConfig 幂等中间件的运行参数（conf.Idempotency 派生）。
type IdempotencyConfig struct {
	// Retention 完成行保留期（缺省 24h）：过期后同键视为新请求。
	Retention time.Duration
}

// Idempotency 业务写接口幂等键中间件（issue #29）。
//
// 语义（重试契约）：
//   - 无 Idempotency-Key（头或请求体 idempotency_key 字段）⇒ 旧行为，直接放行；
//   - 同键 + 同请求指纹 + 首次已完成 ⇒ 逐字节回放首次响应（不产生新副作用）；
//   - 同键 + 不同请求指纹 ⇒ 409（键复用，调用方错误，不静默执行）；
//   - 同键 + 首次在途 ⇒ 轮询等待后回放，超时 409（并发只执行一次）；
//   - 首次进程崩溃（in-progress 租约过期）⇒ CAS 接管重新执行；
//   - 首次响应 5xx ⇒ 释放占位，同键可立即重试（不固化瞬时故障）。
//
// 作用域：项目 + 操作者 + 端点模板 + 键（见 dao.IdemScope）。
func Idempotency(store *dao.IdempotencyRepository, cfg IdempotencyConfig) app.HandlerFunc {
	if cfg.Retention <= 0 {
		cfg.Retention = 24 * time.Hour
	}
	return func(ctx context.Context, c *app.RequestContext) {
		endpoint, ok := matchIdemEndpoint(string(c.Method()), c.FullPath())
		if !ok {
			c.Next(ctx)
			return
		}
		// 请求体先读一次（hertz 读流后缓存，handler 的 Bind 不受影响），
		// 幂等键可能在头里也可能在 JSON 字段里，指纹也依赖请求体。
		body, bodyErr := c.Body()
		if bodyErr != nil {
			resp.BadRequest(c, "read request body failed")
			c.Abort()
			return
		}
		key := strings.TrimSpace(string(c.GetHeader("Idempotency-Key")))
		if key == "" {
			key = idemKeyFromBody(body)
		}
		if key == "" {
			// 无键 = 旧行为（判据：no-key 走 legacy 路径）。
			c.Next(ctx)
			return
		}
		if len(key) > idemKeyMaxLen {
			resp.BadRequest(c, "Idempotency-Key must be at most 128 characters")
			c.Abort()
			return
		}
		operator, ok := authsvc.UserFrom(ctx)
		if !ok {
			// 受保护端点都要求登录；拿不到身份时不引入幂等语义，交回鉴权层。
			c.Next(ctx)
			return
		}
		scope := dao.IdemScope{
			ProjectID:  pathUint(c.Param("project_id")),
			OperatorID: operator.ID,
			Endpoint:   endpoint,
			Key:        key,
		}
		hash := requestHash(string(c.Method()), string(c.Path()), body)

		deadline := time.Now().Add(idemInFlightWait)
		for {
			rec, claimed, err := store.Begin(ctx, scope, hash, idemLease)
			if err != nil {
				if err == dao.ErrIdemConflict {
					resp.Fail(ctx, c, apperrors.Conflict(
						"Idempotency-Key was already used with a different request body"))
					c.Abort()
					return
				}
				resp.Fail(ctx, c, apperrors.Wrap(apperrors.CodeDBError,
					"idempotency claim failed", err))
				c.Abort()
				return
			}
			if claimed {
				runIdempotent(ctx, c, store, rec.ID, cfg.Retention)
				return
			}
			if rec.Status == model.IdemStatusCompleted {
				replayIdempotent(c, rec)
				c.Abort()
				return
			}
			// 同键在途（并发去重）：短暂等待首次完成后回放。
			if time.Now().After(deadline) {
				resp.Fail(ctx, c, apperrors.Conflict(
					"an identical request is still in progress; retry shortly"))
				c.Abort()
				return
			}
			select {
			case <-ctx.Done():
				resp.Fail(ctx, c, apperrors.InternalError("request canceled"))
				c.Abort()
				return
			case <-time.After(idemPollInterval):
			}
		}
	}
}

// runIdempotent 执行真实业务逻辑并落响应快照。
//
// 5xx 与 panic（defer 兜底）释放占位：瞬时故障不应把键固化 24h，
// 调用方按重试契约用同键重试即可重新执行。
func runIdempotent(ctx context.Context, c *app.RequestContext,
	store *dao.IdempotencyRepository, recordID uint64, retention time.Duration,
) {
	finished := false
	defer func() {
		if !finished {
			_ = store.Release(context.Background(), recordID)
		}
	}()
	c.Next(ctx)

	status := c.Response.StatusCode()
	if status >= 500 {
		_ = store.Release(ctx, recordID)
		finished = true
		return
	}
	err := store.Complete(ctx, recordID, status, string(c.Response.Body()),
		string(c.Response.Header.ContentType()), retention)
	if err != nil {
		// 快照落库失败不影响已写出的响应；占位留到租约过期后可重放执行。
		finished = true
		return
	}
	finished = true
}

// On a replay the create handler never runs. Restore only the numeric workflow
// ID from a successful stored result, keeping the cached response unchanged.
func workflowReplayID(kind string, rec *model.IdempotencyRecord) uint64 {
	if (kind != "job_execution" && kind != "patch_plan") || rec.ResponseStatus < 200 || rec.ResponseStatus >= 300 {
		return 0
	}
	type resource struct {
		ID uint64 `json:"id"`
	}
	var snapshot struct {
		Code int `json:"code"`
		Data struct {
			Execution resource `json:"execution"`
			Plan      resource `json:"plan"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(rec.ResponseBody), &snapshot) != nil || snapshot.Code != 0 {
		return 0
	}
	if kind == "job_execution" {
		return snapshot.Data.Execution.ID
	}
	return snapshot.Data.Plan.ID
}

// replayIdempotent 逐字节回放首次响应（判据：命中响应与首次一致）。
func replayIdempotent(c *app.RequestContext, rec *model.IdempotencyRecord) {
	_, kind, _ := semanticActionFor(string(c.Method()), c.FullPath())
	if id := workflowReplayID(kind, rec); id != 0 {
		AuditCreatedID(c, id)
	}
	c.SetStatusCode(rec.ResponseStatus)
	if rec.ResponseContentType != "" {
		c.SetContentType(rec.ResponseContentType)
	}
	c.Response.SetBody([]byte(rec.ResponseBody))
	c.Header("Idempotency-Replayed", "true")
}

// matchIdemEndpoint 按 method + 路由模板匹配受保护端点。
func matchIdemEndpoint(method, fullPath string) (string, bool) {
	key := method + " " + fullPath
	if idempotentEndpoints[key] {
		return key, true
	}
	return "", false
}

// idemKeyFromBody 从 JSON 请求体提取 idempotency_key 字段（头缺省时的兜底）。
// 非 JSON 或字段缺失返回空串。
func idemKeyFromBody(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var payload struct {
		IdemKey string `json:"idempotency_key"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.IdemKey)
}

// requestHash 请求指纹：method + 具体路径 + 请求体。
// 同键不同资源/不同参数 ⇒ 指纹不同 ⇒ 409，而不是静默执行第二个副作用。
func requestHash(method, path string, body []byte) string {
	sum := sha256.New()
	sum.Write([]byte(method))
	sum.Write([]byte{'\n'})
	sum.Write([]byte(path))
	sum.Write([]byte{'\n'})
	sum.Write(body)
	return hex.EncodeToString(sum.Sum(nil))
}

// pathUint 解析路径参数为 uint64（非数字返回 0，如无 project_id 的端点）。
func pathUint(raw string) uint64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	var v uint64
	for _, ch := range raw {
		if ch < '0' || ch > '9' {
			return 0
		}
		v = v*10 + uint64(ch-'0')
	}
	return v
}
