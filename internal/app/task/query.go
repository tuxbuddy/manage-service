// query.go 统一任务查询：跨命令/运维/仓库/诊断四张表的 list/get，状态归一化
// 后合并输出（issue #3 验收第 1 条——各域任务同一查询/状态接口列出与检索；
// issue #9 将远程内核诊断任务并入同一视图）。
//
// 可见性与各域原生接口同规则：超管全量；普通用户限自己参与的项目。
package task

import (
	"context"
	"sort"
	"strings"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
)

// Service 统一任务查询服务（只读聚合 + 对账入口的装配点）。
type Service struct {
	actions      *dao.ActionRepository
	ops          *dao.OpsTaskRepository
	repoTasks    *dao.TaskRepository
	diagnosis    *dao.DiagnosisRepository
	verification *dao.VerificationRepository
	agents       *dao.AgentRepository
	projects     *projectsvc.Service
}

func NewService() *Service {
	return &Service{
		actions:      dao.NewActionRepository(),
		ops:          dao.NewOpsTaskRepository(),
		repoTasks:    dao.NewTaskRepository(),
		diagnosis:    dao.NewDiagnosisRepository(),
		verification: dao.NewVerificationRepository(),
		agents:       dao.NewAgentRepository(),
		projects:     projectsvc.NewService(),
	}
}

// Filter 统一查询条件。
type Filter struct {
	ProjectID uint64
	Domain    string // command / ops / repository / diagnosis；空 = 全部
	State     string // 统一状态；空 = 全部
	Keyword   string // 摘要/标题/命令行模糊匹配
	Limit     int
	Offset    int
}

// List 跨域合并查询（按创建时间倒序）。
func (s *Service) List(ctx context.Context, operator *model.User, f Filter,
) ([]*TaskItem, error) {
	projectIDs, err := s.visibleProjects(ctx, operator, f.ProjectID)
	if err != nil {
		return nil, err
	}
	if len(projectIDs) == 0 && !operator.IsSuperAdmin {
		return []*TaskItem{}, nil
	}
	items := make([]*TaskItem, 0, 32)
	if f.Domain == "" || f.Domain == DomainCommand {
		rows, err := s.actions.ListUnified(ctx, projectIDs, f.Keyword, unifiedScanLimit)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "list command tasks failed", err)
		}
		items = append(items, rows...)
	}
	if f.Domain == "" || f.Domain == DomainOps {
		rows, err := s.ops.ListUnified(ctx, projectIDs, f.Keyword, unifiedScanLimit)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "list ops tasks failed", err)
		}
		items = append(items, rows...)
	}
	if f.Domain == "" || f.Domain == DomainRepository {
		rows, err := s.repoTasks.ListUnified(ctx, projectIDs, f.Keyword, unifiedScanLimit)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "list repository tasks failed", err)
		}
		items = append(items, rows...)
	}
	if f.Domain == "" || f.Domain == DomainDiagnosis {
		rows, err := s.diagnosis.ListUnified(ctx, projectIDs, f.Keyword, unifiedScanLimit)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "list diagnosis tasks failed", err)
		}
		items = append(items, rows...)
	}
	if f.Domain == "" || f.Domain == DomainVerification {
		rows, err := s.verification.ListUnified(ctx, projectIDs, f.Keyword, unifiedScanLimit)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "list verification tasks failed", err)
		}
		items = append(items, rows...)
	}
	// 归一化 + 过滤。
	out := make([]*TaskItem, 0, len(items))
	for _, item := range items {
		item.State = NormalizeState(item.Domain, item.RawStatus)
		if f.State != "" && item.State != f.State {
			continue
		}
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].TaskID > out[j].TaskID
	})
	if f.Offset > 0 {
		if f.Offset >= len(out) {
			return []*TaskItem{}, nil
		}
		out = out[f.Offset:]
	}
	if f.Limit > 0 && f.Limit < len(out) {
		out = out[:f.Limit]
	}
	return out, nil
}

// Get 跨域按 domain+taskID 取单条详情。
func (s *Service) Get(ctx context.Context, operator *model.User, domain string, taskID uint64,
) (*TaskItem, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	var items []*TaskItem
	var err error
	switch domain {
	case DomainCommand:
		items, err = s.actions.GetUnified(ctx, taskID)
	case DomainOps:
		items, err = s.ops.GetUnified(ctx, taskID)
	case DomainRepository:
		items, err = s.repoTasks.GetUnified(ctx, taskID)
	case DomainDiagnosis:
		items, err = s.diagnosis.GetUnified(ctx, taskID)
	case DomainVerification:
		items, err = s.verification.GetUnified(ctx, taskID)
	default:
		return nil, apperrors.BadRequest(
			"domain must be command, ops, repository, diagnosis or verification")
	}
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "get task failed", err)
	}
	if len(items) == 0 {
		return nil, apperrors.NotFound("task not found")
	}
	item := items[0]
	item.State = NormalizeState(item.Domain, item.RawStatus)
	// 可见性：复用 List 的项目过滤规则。
	projectIDs, err := s.visibleProjects(ctx, operator, 0)
	if err != nil {
		return nil, err
	}
	if !operator.IsSuperAdmin && !containsID(projectIDs, item.ProjectID) {
		return nil, apperrors.NotFound("task not found")
	}
	return item, nil
}

// visibleProjects 计算可见项目集合：指定 projectID 时校验可见性；
// 超管返回 nil 哨兵（不过滤）。
func (s *Service) visibleProjects(ctx context.Context, operator *model.User, projectID uint64,
) ([]uint64, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	if operator.IsSuperAdmin {
		if projectID > 0 {
			return []uint64{projectID}, nil
		}
		return nil, nil
	}
	ids, err := s.projects.ProjectIDsForUser(ctx, operator)
	if err != nil {
		return nil, err
	}
	if projectID > 0 {
		if !containsID(ids, projectID) {
			return nil, apperrors.Forbidden("project access required")
		}
		return []uint64{projectID}, nil
	}
	return ids, nil
}

func containsID(ids []uint64, id uint64) bool {
	for _, item := range ids {
		if item == id {
			return true
		}
	}
	return false
}

// unifiedScanLimit 单域单次扫描上限：统一查询面是审计/看板入口，
// 跨域合并后按时间排序，各域最多带出最近 500 条即可覆盖首页视图。
const unifiedScanLimit = 500
