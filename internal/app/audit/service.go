// Package audit 实现操作/浏览日志与基于角色的菜单权限。
package audit

import (
	"context"
	"strings"
	"time"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

	"github.com/oekit/pkg/stringx"
)

type Service struct {
	repo *dao.AuditRepository
}

func NewService() *Service {
	return &Service{repo: dao.NewAuditRepository()}
}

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
	UserAgent    string
	Detail       string
}

func (s *Service) Record(ctx context.Context, entry Entry) {
	if entry.Action == "" {
		entry.Action = model.AuditActionWrite
	}
	_ = s.repo.Create(ctx, &model.AuditLog{
		UserID: entry.UserID, Username: entry.Username, Action: entry.Action,
		Method: entry.Method, Path: truncate(entry.Path, 500), ModuleID: entry.ModuleID,
		ResourceType: entry.ResourceType, ResourceID: entry.ResourceID, Status: entry.Status,
		IP: entry.IP, UserAgent: truncate(entry.UserAgent, 500), Detail: entry.Detail,
		CreatedAt: time.Now().UTC(),
	})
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
}

func (s *Service) List(ctx context.Context, operator *model.User, filter Filter) ([]*model.AuditLog, int64, error) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, 0, apperrors.Forbidden("super admin required")
	}
	return s.repo.List(ctx, dao.AuditFilter{
		UserID: filter.UserID, Action: filter.Action, Path: filter.Path, Keyword: filter.Keyword,
		From: filter.From, To: filter.To, Page: filter.Page, PageSize: filter.PageSize,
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
