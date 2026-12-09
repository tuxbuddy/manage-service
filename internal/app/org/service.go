package org

import (
	"context"
	"strings"
	"time"

	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type Service struct {
	repo     *dao.OrganizationRepository
	projects *projectsvc.Service
}

func NewService() *Service {
	return &Service{repo: dao.NewOrganizationRepository(), projects: projectsvc.NewService()}
}

func (s *Service) requireAdmin(ctx context.Context, operator *model.User, projectID uint64) error {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return err
	}
	role, err := s.projects.AccessRole(ctx, operator, projectID)
	if err != nil {
		return err
	}
	if role != projectsvc.GlobalRole && role != model.ProjectRoleAdmin {
		return apperrors.Forbidden("project admin required")
	}
	return nil
}

func businessParentLevel(parent *model.BusinessHierarchy) *int {
	if parent == nil {
		return nil
	}
	level := parent.Level
	return &level
}

func departmentParentLevel(parent *model.Department) *int {
	if parent == nil {
		return nil
	}
	level := parent.Level
	return &level
}

// resolveBusinessParent 校验上级业务层级：必须存在且属于同一项目。
// 此前 parent_id 直接透传入库，传 99999999 也能成功，列表里就多出一个挂不上父节点的孤儿。
func (s *Service) resolveBusinessParent(ctx context.Context, projectID, parentID uint64) (*model.BusinessHierarchy, error) {
	if parentID == 0 {
		return nil, nil
	}
	parent, err := s.repo.GetBusiness(ctx, parentID)
	if err != nil || parent.ProjectID != projectID {
		return nil, apperrors.BadRequest("parent business hierarchy not found")
	}
	return parent, nil
}

// resolveDepartmentParent 校验上级部门：必须存在。
func (s *Service) resolveDepartmentParent(ctx context.Context, parentID uint64) (*model.Department, error) {
	if parentID == 0 {
		return nil, nil
	}
	parent, err := s.repo.GetDepartment(ctx, parentID)
	if err != nil {
		return nil, apperrors.BadRequest("parent department not found")
	}
	return parent, nil
}

// ensureBusinessNameFree 同一项目、同一父节点下不允许重名；excludeID 用于更新时排除自身。
func (s *Service) ensureBusinessNameFree(ctx context.Context, projectID, parentID uint64, name string, excludeID uint64) error {
	total, err := s.repo.CountBusinessByName(ctx, projectID, parentID, name, excludeID)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "count business hierarchy by name failed", err)
	}
	if total > 0 {
		return apperrors.Conflict("business hierarchy name already exists")
	}
	return nil
}

// ensureDepartmentNameFree 同一父部门下不允许重名。
func (s *Service) ensureDepartmentNameFree(ctx context.Context, parentID uint64, name string, excludeID uint64) error {
	total, err := s.repo.CountDepartmentByName(ctx, parentID, name, excludeID)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "count department by name failed", err)
	}
	if total > 0 {
		return apperrors.Conflict("department name already exists")
	}
	return nil
}

// businessParentCycle 沿新父节点的祖先链上溯，若碰到自身说明会成环（A→B→A 之后再取树会死循环）。
func (s *Service) businessParentCycle(ctx context.Context, id, parentID uint64) bool {
	cur := parentID
	for i := 0; i < maxTreeDepth && cur != 0; i++ {
		if cur == id {
			return true
		}
		row, err := s.repo.GetBusiness(ctx, cur)
		if err != nil {
			return false
		}
		cur = row.ParentID
	}
	return cur != 0
}

// departmentParentCycle 同 businessParentCycle，针对部门树。
func (s *Service) departmentParentCycle(ctx context.Context, id, parentID uint64) bool {
	cur := parentID
	for i := 0; i < maxTreeDepth && cur != 0; i++ {
		if cur == id {
			return true
		}
		row, err := s.repo.GetDepartment(ctx, cur)
		if err != nil {
			return false
		}
		cur = row.ParentID
	}
	return cur != 0
}

// maxTreeDepth 限制祖先链遍历深度：正常组织树远小于该值，超出说明库里有环，按脏数据拒绝。
const maxTreeDepth = 128

// derivedLevel 由父节点推导层级，忽略客户端传入的 level。
//
// 修复前 level 直接采用请求值：前端不传就是 1，于是「挂到二级部门下」的子节点
// 仍然是 1 级，父子关系与层深对不上，用层级做统计/缩进时全错。
func derivedLevel(parent *int) int {
	if parent == nil {
		return 1
	}
	if *parent <= 0 {
		return 2
	}
	return *parent + 1
}

type BusinessInput struct {
	ParentID  uint64 `json:"parent_id"`
	Level     int    `json:"level"`
	Name      string `json:"name"`
	Responser string `json:"responser"`
	ClusterID uint64 `json:"cluster_id"`
}

func (s *Service) ListBusiness(ctx context.Context, operator *model.User, projectID uint64) ([]*model.BusinessHierarchy, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	return s.repo.ListBusiness(ctx, projectID)
}

func (s *Service) CreateBusiness(ctx context.Context, operator *model.User, projectID uint64, in BusinessInput) (*model.BusinessHierarchy, error) {
	if err := s.requireAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	// 名称统一裁剪后入库：此前只 TrimSpace 判空、存的却是原值，
	// 列表里会出现首尾带空白的节点（更新接口反而会裁剪，两处不一致）。
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, apperrors.BadRequest("name is required")
	}
	parent, err := s.resolveBusinessParent(ctx, projectID, in.ParentID)
	if err != nil {
		return nil, err
	}
	// 父节点必须存在且属于同一项目，否则会写出指向不存在节点的孤儿。
	if err := s.ensureBusinessNameFree(ctx, projectID, in.ParentID, name, 0); err != nil {
		return nil, err
	}
	level := derivedLevel(businessParentLevel(parent))
	row := &model.BusinessHierarchy{ProjectID: projectID, ParentID: in.ParentID, Level: level,
		Name: name, Responser: strings.TrimSpace(in.Responser), ClusterID: in.ClusterID,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := s.repo.CreateBusiness(ctx, row); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create business hierarchy failed", err)
	}
	return row, nil
}

func (s *Service) UpdateBusiness(ctx context.Context, operator *model.User, id uint64, in BusinessInput) (*model.BusinessHierarchy, error) {
	row, err := s.repo.GetBusiness(ctx, id)
	if err != nil {
		return nil, apperrors.NotFound("business hierarchy not found")
	}
	if err := s.requireAdmin(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	if in.ParentID == id {
		return nil, apperrors.BadRequest("business hierarchy cannot be its own parent")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, apperrors.BadRequest("name is required")
	}
	parent, err := s.resolveBusinessParent(ctx, row.ProjectID, in.ParentID)
	if err != nil {
		return nil, err
	}
	if s.businessParentCycle(ctx, id, in.ParentID) {
		return nil, apperrors.BadRequest("parent business hierarchy would create a cycle")
	}
	if err := s.ensureBusinessNameFree(ctx, row.ProjectID, in.ParentID, name, id); err != nil {
		return nil, err
	}
	fields := map[string]any{"parent_id": in.ParentID, "level": derivedLevel(businessParentLevel(parent)),
		"name": name, "responser": strings.TrimSpace(in.Responser), "cluster_id": in.ClusterID,
		"updated_at": time.Now().UTC()}
	if err := s.repo.UpdateBusiness(ctx, id, fields); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "update failed", err)
	}
	return s.repo.GetBusiness(ctx, id)
}

func (s *Service) DeleteBusiness(ctx context.Context, operator *model.User, id uint64) error {
	row, err := s.repo.GetBusiness(ctx, id)
	if err != nil {
		return apperrors.NotFound("business hierarchy not found")
	}
	if err := s.requireAdmin(ctx, operator, row.ProjectID); err != nil {
		return err
	}
	// 与部门树一致：有下级节点的父节点不能删，否则子节点的 parent_id 指向已删记录，成为孤儿。
	children, err := s.repo.CountChildBusinesses(ctx, id)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "count child business hierarchies failed", err)
	}
	if children > 0 {
		return apperrors.Conflict("business hierarchy still has child nodes; delete them first")
	}
	if err := s.repo.DeleteBusiness(ctx, id); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "delete failed", err)
	}
	return nil
}

func (s *Service) ListDepartments(ctx context.Context) ([]*model.Department, error) {
	return s.repo.ListDepartments(ctx)
}

func (s *Service) CreateDepartment(ctx context.Context, operator *model.User, name string, parentID uint64, level int) (*model.Department, error) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, apperrors.Forbidden("super admin required")
	}
	// 名称裁剪后入库：此前只判空、存原值，库里会出现首尾带空白的部门。
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, apperrors.BadRequest("name is required")
	}
	parent, err := s.resolveDepartmentParent(ctx, parentID)
	if err != nil {
		return nil, err
	}
	if err := s.ensureDepartmentNameFree(ctx, parentID, name, 0); err != nil {
		return nil, err
	}
	row := &model.Department{ParentID: parentID, Level: derivedLevel(departmentParentLevel(parent)), Name: name,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := s.repo.CreateDepartment(ctx, row); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create department failed", err)
	}
	return row, nil
}

func (s *Service) UpdateDepartment(ctx context.Context, operator *model.User, id uint64, name string, parentID uint64, level int) (*model.Department, error) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, apperrors.Forbidden("super admin required")
	}
	if _, err := s.repo.GetDepartment(ctx, id); err != nil {
		return nil, apperrors.NotFound("department not found")
	}
	// 名称必填：此前直接写库，传空白串会把部门名改成 "  "，
	// 组织树里就会出现一个看不见名字的节点。
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, apperrors.BadRequest("name is required")
	}
	if parentID == id {
		return nil, apperrors.BadRequest("department cannot be its own parent")
	}
	parent, err := s.resolveDepartmentParent(ctx, parentID)
	if err != nil {
		return nil, err
	}
	if s.departmentParentCycle(ctx, id, parentID) {
		return nil, apperrors.BadRequest("parent department would create a cycle")
	}
	if err := s.ensureDepartmentNameFree(ctx, parentID, name, id); err != nil {
		return nil, err
	}
	fields := map[string]any{"name": name, "parent_id": parentID,
		"level": derivedLevel(departmentParentLevel(parent)), "updated_at": time.Now().UTC()}
	if err := s.repo.UpdateDepartment(ctx, id, fields); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "update failed", err)
	}
	return s.repo.GetDepartment(ctx, id)
}

func (s *Service) DeleteDepartment(ctx context.Context, operator *model.User, id uint64) error {
	if operator == nil || !operator.IsSuperAdmin {
		return apperrors.Forbidden("super admin required")
	}
	if _, err := s.repo.GetDepartment(ctx, id); err != nil {
		return apperrors.NotFound("department not found")
	}
	// 有子部门时拒绝删除：此前直接删父节点，子部门会留下指向已删部门的 parent_id，
	// 组织树里就出现孤儿节点（既不属于根，也挂不到任何父节点下）。
	children, err := s.repo.CountChildDepartments(ctx, id)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "count child departments failed", err)
	}
	if children > 0 {
		return apperrors.Conflict("department still has child departments; delete them first")
	}
	if err := s.repo.DeleteDepartment(ctx, id); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "delete failed", err)
	}
	return nil
}
