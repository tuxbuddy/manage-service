package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type OrganizationRepository struct{ db *gorm.DB }

func NewOrganizationRepository() *OrganizationRepository {
	return &OrganizationRepository{db: db.GetDB()}
}

func (r *OrganizationRepository) CreateBusiness(ctx context.Context, row *model.BusinessHierarchy) error {
	return r.db.WithContext(ctx).Create(row).Error
}
func (r *OrganizationRepository) ListBusiness(ctx context.Context, projectID uint64) ([]*model.BusinessHierarchy, error) {
	var rows []*model.BusinessHierarchy
	err := r.db.WithContext(ctx).Where("project_id = ?", projectID).Order("level ASC, id ASC").Find(&rows).Error
	return rows, err
}
func (r *OrganizationRepository) UpdateBusiness(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.BusinessHierarchy{}).Where("id = ?", id).Updates(fields).Error
}

// CountBusinessByName 统计同项目、同父节点下的同名业务层级；excludeID>0 时排除自身（更新场景）。
func (r *OrganizationRepository) CountBusinessByName(ctx context.Context, projectID, parentID uint64, name string, excludeID uint64) (int64, error) {
	var total int64
	q := r.db.WithContext(ctx).Model(&model.BusinessHierarchy{}).
		Where("project_id = ? AND parent_id = ? AND name = ?", projectID, parentID, name)
	if excludeID > 0 {
		q = q.Where("id <> ?", excludeID)
	}
	if err := q.Count(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

// CountChildBusinesses 统计某业务层级的直接下级数量（删除保护用）。
func (r *OrganizationRepository) CountChildBusinesses(ctx context.Context, id uint64) (int64, error) {
	var total int64
	if err := r.db.WithContext(ctx).Model(&model.BusinessHierarchy{}).
		Where("parent_id = ?", id).Count(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

func (r *OrganizationRepository) DeleteBusiness(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Delete(&model.BusinessHierarchy{}, id).Error
}
func (r *OrganizationRepository) GetBusiness(ctx context.Context, id uint64) (*model.BusinessHierarchy, error) {
	var row model.BusinessHierarchy
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}
func (r *OrganizationRepository) CreateDepartment(ctx context.Context, row *model.Department) error {
	return r.db.WithContext(ctx).Create(row).Error
}
func (r *OrganizationRepository) ListDepartments(ctx context.Context) ([]*model.Department, error) {
	var rows []*model.Department
	err := r.db.WithContext(ctx).Order("level ASC, id ASC").Find(&rows).Error
	return rows, err
}
func (r *OrganizationRepository) UpdateDepartment(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.Department{}).Where("id = ?", id).Updates(fields).Error
}

// CountChildDepartments 统计某部门的直接子部门数量。
func (r *OrganizationRepository) CountChildDepartments(ctx context.Context, id uint64) (int64, error) {
	var total int64
	if err := r.db.WithContext(ctx).Model(&model.Department{}).
		Where("parent_id = ?", id).Count(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

// CountDepartmentByName 统计同父部门下的同名部门；excludeID>0 时排除自身（更新场景）。
func (r *OrganizationRepository) CountDepartmentByName(ctx context.Context, parentID uint64, name string, excludeID uint64) (int64, error) {
	var total int64
	q := r.db.WithContext(ctx).Model(&model.Department{}).Where("parent_id = ? AND name = ?", parentID, name)
	if excludeID > 0 {
		q = q.Where("id <> ?", excludeID)
	}
	if err := q.Count(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

func (r *OrganizationRepository) DeleteDepartment(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Delete(&model.Department{}, id).Error
}
func (r *OrganizationRepository) GetDepartment(ctx context.Context, id uint64) (*model.Department, error) {
	var row model.Department
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}
