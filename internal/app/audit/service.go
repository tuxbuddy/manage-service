// Package audit 实现操作/浏览日志与基于角色的菜单权限。
package audit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

	"github.com/oekit/pkg/stringx"
	"github.com/oekit/tracing/traceid"
)

type Service struct {
	repo *dao.AuditRepository
}

func NewService() *Service {
	return &Service{repo: dao.NewAuditRepository()}
}

// Entry 审计条目（issue #33 扩展 request_id / 服务身份 / 业务语义动作）。
type Entry struct {
	UserID       uint64
	Username     string
	Action       string
	Method       string
	Path         string
	ModuleID     string
	ResourceType string
	ResourceID   string
	Status       int
	IP           string
	// RemoteAddr 是 TCP 对端地址 host（manage-service#64 期望 2）：与 IP
	// （可信裁决后的来源）并排留档，直连时两者相同。
	RemoteAddr string
	// ForwardedFor 原样 X-Forwarded-For 头（manage-service#64）：IP 为可信
	// 解析结果，转发链单独留档供溯源比对。
	ForwardedFor string
	UserAgent    string
	Detail       string
	// RequestID 请求标识：HTTP 面由中间件解析（X-Request-Id > trace_id）后
	// 注入 ctx；留空时 Record 从 ctx 兜底，仍取不到则生成。
	RequestID string
	// ActorType 主体类型 user / service / system；留空时按 Username/UserID
	// 推导（agent:* 前缀 → service，UserID>0 → user，其余 → system）。
	ActorType string
	// ActorID 主体标识：user 主体为用户 ID；服务/系统主体为服务标识。
	ActorID string
	// SemanticAction 业务语义动作（command.run / certificate.revoke…），
	// 留空表示该条目没有业务语义（不伪造）；非空时按白名单归一。
	SemanticAction string
}

// requestIDKey 审计 request_id 的 context 键（HTTP 中间件注入，服务层
// Record 兜底读取；与 trace_id 分键，避免覆盖链路追踪语义）。
type requestIDKey struct{}

// WithRequestID 把解析好的 request_id 注入 ctx，供下游服务层审计取用。
func WithRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, requestID)
}

// RequestIDFrom 取出中间件注入的 request_id；未注入返回空串。
func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// resolveRequestID 解析审计行的 request_id：显式注入 > trace_id >
// 新生成（系统动作无请求上下文时也保证行行可用）。
func resolveRequestID(ctx context.Context, explicit string) string {
	if explicit != "" {
		return explicit
	}
	if id := RequestIDFrom(ctx); id != "" {
		return id
	}
	if id := traceid.FromContext(ctx); id != "" {
		return id
	}
	return traceid.NewID()
}

// resolveActorType 推导主体类型（调用方显式指定优先）：
// agent:* 用户名 = agent 上报（service）；有用户 ID = 人类用户；其余 = 系统。
func resolveActorType(entry Entry) string {
	if entry.ActorType != "" {
		return entry.ActorType
	}
	switch {
	case entry.UserID > 0:
		return model.ActorTypeUser
	case strings.HasPrefix(entry.Username, "agent:"):
		return model.ActorTypeService
	default:
		return model.ActorTypeSystem
	}
}

// resolveActorID 推导主体标识：user 主体用用户 ID，服务/系统主体用
// 服务标识（agent:12 / alert-evaluator）。
func resolveActorID(entry Entry, actorType string) string {
	if entry.ActorID != "" {
		return entry.ActorID
	}
	if actorType == model.ActorTypeUser {
		return strconv.FormatUint(entry.UserID, 10)
	}
	if entry.Username != "" {
		return entry.Username
	}
	return model.ActorTypeSystem
}

// buildLog 把 Entry 归一为待落库模型（Record 与 RecordBatch 共用口径）。
func (s *Service) buildLog(ctx context.Context, entry Entry) *model.AuditLog {
	if entry.Action == "" {
		entry.Action = model.AuditActionWrite
	}
	actorType := resolveActorType(entry)
	var id [16]byte
	rand.Read(id[:])
	key := hex.EncodeToString(id[:])
	return &model.AuditLog{
		WriteKey: &key,
		UserID:   entry.UserID, Username: entry.Username, Action: entry.Action,
		Method: entry.Method, Path: truncate(entry.Path, 500), ModuleID: entry.ModuleID,
		ResourceType: entry.ResourceType, ResourceID: entry.ResourceID, Status: entry.Status,
		IP: entry.IP, RemoteAddr: truncate(entry.RemoteAddr, 64),
		ForwardedFor: truncate(entry.ForwardedFor, 256),
		UserAgent:    truncate(entry.UserAgent, 500), Detail: entry.Detail,
		RequestID:      resolveRequestID(ctx, entry.RequestID),
		ActorType:      actorType,
		ActorID:        resolveActorID(entry, actorType),
		SemanticAction: model.NormalizeSemanticAction(entry.SemanticAction),
		CreatedAt:      time.Now().UTC(),
	}
}

func (s *Service) Record(ctx context.Context, entry Entry) {
	writes.record(ctx, s.repo, []model.AuditLog{*s.buildLog(ctx, entry)})
}

// RecordBatch attempts each bounded batch before returning. Retry delays never
// block the caller and each retry uses the original timestamps and identities.
func (s *Service) RecordBatch(ctx context.Context, entries []Entry) {
	for len(entries) > 0 {
		n := min(len(entries), dao.AuditBatchSize)
		logs := make([]model.AuditLog, n)
		for i, entry := range entries[:n] {
			logs[i] = *s.buildLog(ctx, entry)
		}
		writes.record(ctx, s.repo, logs)
		entries = entries[n:]
	}
}

// Enqueue snapshots the HTTP audit before the request context is released.
func (s *Service) Enqueue(ctx context.Context, entry Entry) {
	writes.enqueue(queuedAudit{repo: s.repo, row: *s.buildLog(ctx, entry)})
}

// RunRetention 每小时分批清理超过保留窗口的审计日志。审计表只增不减，
// 此前没有任何清理路径，随写入无限增长拖慢列表与 LIKE 检索。
// retentionDays <= 0 时禁用。随 ctx 退出。
func (s *Service) RunRetention(ctx context.Context, retentionDays int, logger interface {
	Info(msg string, keysAndValues ...interface{})
}) {
	if retentionDays <= 0 {
		return
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			purged, err := s.repo.DeleteBefore(ctx, time.Now().UTC().AddDate(0, 0, -retentionDays))
			if err != nil {
				logger.Info("audit retention purge failed", "error", err)
				continue
			}
			if purged > 0 {
				logger.Info("audit retention purged logs", "rows", purged)
			}
		}
	}
}

type Filter struct {
	UserID   uint64
	Action   string
	Path     string
	Keyword  string
	From     *time.Time
	To       *time.Time
	Page     int
	PageSize int
	// 以下为 issue #33 查询扩展：按主体 / 语义动作 / 请求标识过滤。
	ActorType string
	ActorID   string
	// SemanticAction 精确匹配语义动作；HighRisk=true 时改按高危动作集
	// IN 过滤（判据 2：高危动作可枚举查询）。
	SemanticAction string
	HighRisk       bool
	RequestID      string
	// AfterID 游标翻页：返回 id < AfterID 的行（id DESC 全序，判据 5）；
	// 0 = 不启用，走 page/page_size 偏移翻页。
	AfterID uint64
}

// ValidateWindow 校验审计时间窗（issue #67，logs / browse 共用一套口径）：
//   - from > to 是写反的窗口——静默返回空集会被误读成「那段时间没有审计」，
//     必须 400；
//   - 任一端缺省 = 不限（单边过滤，保持既有默认语义）；
//   - 跨度不设上限：早于审计保留窗口的数据已被清理任务删除，超大跨度按
//     默认窗口语义放行（结果自然为空），不额外引入 400。
func ValidateWindow(from, to *time.Time) error {
	if from != nil && to != nil && from.After(*to) {
		return apperrors.BadRequest("to must be >= from")
	}
	return nil
}

func (s *Service) List(ctx context.Context, operator *model.User, filter Filter) ([]*model.AuditLog, int64, error) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, 0, apperrors.Forbidden("super admin required")
	}
	if err := ValidateWindow(filter.From, filter.To); err != nil {
		return nil, 0, err
	}
	return s.repo.List(ctx, dao.AuditFilter{
		UserID: filter.UserID, Action: filter.Action, Path: filter.Path, Keyword: filter.Keyword,
		From: filter.From, To: filter.To, Page: filter.Page, PageSize: filter.PageSize,
		ActorType: filter.ActorType, ActorID: filter.ActorID,
		SemanticAction: filter.SemanticAction, HighRisk: filter.HighRisk,
		RequestID: filter.RequestID, AfterID: filter.AfterID,
	})
}

// Menu 控制台菜单项。
type Menu struct {
	Name     string  `json:"name"`
	Path     string  `json:"path"`
	Icon     string  `json:"icon,omitempty"`
	Children []*Menu `json:"children,omitempty"`
}

var allMenus = []*Menu{
	{Name: "项目", Path: "/manage/projects", Icon: "folder"},
	{Name: "节点", Path: "/manage/agents", Icon: "server"},
	{Name: "集群", Path: "/manage/clusters", Icon: "cluster"},
	{Name: "监控", Path: "/manage/monitoring", Icon: "chart"},
	{Name: "软件仓库", Path: "/manage/repositories", Icon: "package"},
	{Name: "命令助手", Path: "/manage/commands", Icon: "terminal"},
	{Name: "运维任务", Path: "/manage/operations", Icon: "task"},
	{Name: "物料", Path: "/manage/artifacts", Icon: "file"},
	{Name: "操作记录", Path: "/manage/audit", Icon: "history"},
	{Name: "用户", Path: "/manage/users", Icon: "user"},
}

// Menus 返回当前用户可见菜单；超管全部，普通用户不含用户/审计管理。
func (s *Service) Menus(ctx context.Context, operator *model.User) ([]*Menu, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	if operator.IsSuperAdmin {
		return allMenus, nil
	}
	menus := make([]*Menu, 0, len(allMenus))
	for _, menu := range allMenus {
		if menu.Path == "/manage/users" || menu.Path == "/manage/audit" {
			continue
		}
		menus = append(menus, menu)
	}
	return menus, nil
}

// HasPermission 判断用户是否可访问某路径；覆盖式授权优先。
func (s *Service) HasPermission(ctx context.Context, operator *model.User, path string) (bool, error) {
	if operator == nil {
		return false, apperrors.Unauthorized("login required")
	}
	if operator.IsSuperAdmin {
		return true, nil
	}
	permissions, err := s.repo.ListPermissions(ctx, operator.ID)
	if err == nil {
		for _, permission := range permissions {
			if path == permission.Path || strings.HasPrefix(path, permission.Path+"/") {
				return true, nil
			}
		}
	}
	if path == "/manage/users" || path == "/manage/audit" {
		return false, nil
	}
	return true, nil
}

func (s *Service) AllowPermissions(ctx context.Context, operator *model.User) ([]string, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	if operator.IsSuperAdmin {
		paths := make([]string, 0, len(allMenus))
		for _, menu := range allMenus {
			paths = append(paths, menu.Path)
		}
		return paths, nil
	}
	rows, err := s.repo.ListPermissions(ctx, operator.ID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list permissions failed", err)
	}
	paths := make([]string, 0, len(rows))
	for _, row := range rows {
		paths = append(paths, row.Path)
	}
	return paths, nil
}

// truncate 收敛 oekit stringx 单源（字节预算：审计字段列宽）。
func truncate(text string, limit int) string {
	out, _ := stringx.TruncBytes(text, limit)
	return out
}
