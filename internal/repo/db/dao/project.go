package dao

import (
	"context"
	"strings"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// ProjectRepository 项目与成员的持久化访问。
type ProjectRepository struct {
	db *gorm.DB
}

func NewProjectRepository() *ProjectRepository {
	return &ProjectRepository{db: db.GetDB()}
}

func (r *ProjectRepository) Create(ctx context.Context, project *model.Project) error {
	return r.db.WithContext(ctx).Create(project).Error
}

// CreateWithMember 在同一事务内创建项目并写入首个成员（创建者即项目管理员）。
func (r *ProjectRepository) CreateWithMember(ctx context.Context, project *model.Project, member *model.ProjectMember) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(project).Error; err != nil {
			return err
		}
		member.ProjectID = project.ID
		return tx.Create(member).Error
	})
}

func (r *ProjectRepository) GetByID(ctx context.Context, id uint64) (*model.Project, error) {
	var project model.Project
	if err := r.db.WithContext(ctx).First(&project, id).Error; err != nil {
		return nil, err
	}
	return &project, nil
}

// NameTaken 判断部门名称是否已被其他部门占用（大小写不敏感，excludeID 用于更新时排除自身）。
// 对齐旧控制面 Project.Name 的 uniqueIndex 约束：原版在库层保证部门名唯一，
// 新版若只在应用层不校验，双击/并发提交会产生多个同名部门（下拉里无法区分）。
func (r *ProjectRepository) NameTaken(ctx context.Context, name string, excludeID uint64) (bool, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return false, nil
	}
	query := r.db.WithContext(ctx).Model(&model.Project{}).
		Where("LOWER(name) = ?", strings.ToLower(name))
	if excludeID > 0 {
		query = query.Where("id <> ?", excludeID)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return false, err
	}
	return total > 0, nil
}

// EnNameTaken 判断部门标识是否已被其他部门占用（大小写不敏感，excludeID 用于更新时排除自身）。
func (r *ProjectRepository) EnNameTaken(ctx context.Context, enName string, excludeID uint64) (bool, error) {
	enName = strings.TrimSpace(enName)
	if enName == "" {
		return false, nil
	}
	query := r.db.WithContext(ctx).Model(&model.Project{}).
		Where("LOWER(en_name) = ?", strings.ToLower(enName))
	if excludeID > 0 {
		query = query.Where("id <> ?", excludeID)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return false, err
	}
	return total > 0, nil
}

// Update 更新可变字段（name / description）。
func (r *ProjectRepository) Update(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.Project{}).Where("id = ?", id).Updates(fields).Error
}

// ListAll 分页查询全部项目（超级管理员视角）。
func (r *ProjectRepository) ListAll(ctx context.Context, page, pageSize int, keyword string) ([]*model.Project, int64, error) {
	return r.list(ctx, page, pageSize, keyword, nil)
}

// ListForUser 分页查询用户参与的项目。
func (r *ProjectRepository) ListForUser(ctx context.Context, userID uint64, page, pageSize int, keyword string) ([]*model.Project, int64, error) {
	ids := r.db.Model(&model.ProjectMember{}).Select("project_id").Where("user_id = ?", userID)
	return r.list(ctx, page, pageSize, keyword, ids)
}

func (r *ProjectRepository) list(ctx context.Context, page, pageSize int, keyword string,
	projectIDs *gorm.DB) ([]*model.Project, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.Project{})
	if projectIDs != nil {
		query = query.Where("id IN (?)", projectIDs)
	}
	if keyword != "" {
		like := "%" + keyword + "%"
		query = query.Where("name LIKE ? OR en_name LIKE ?", like, like)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var projects []*model.Project
	if err := query.Order("id DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&projects).Error; err != nil {
		return nil, 0, err
	}
	return projects, total, nil
}

// MemberCounts 批量统计各项目的成员数。
func (r *ProjectRepository) MemberCounts(ctx context.Context, projectIDs []uint64) (map[uint64]int32, error) {
	type row struct {
		ProjectID uint64
		Total     int32
	}
	var rows []row
	if len(projectIDs) == 0 {
		return map[uint64]int32{}, nil
	}
	err := r.db.WithContext(ctx).Model(&model.ProjectMember{}).
		Select("project_id, COUNT(*) AS total").
		Where("project_id IN ?", projectIDs).
		Group("project_id").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	counts := make(map[uint64]int32, len(rows))
	for _, item := range rows {
		counts[item.ProjectID] = item.Total
	}
	return counts, nil
}

// AddMember 新增项目成员；同一项目内重复添加时更新角色（upsert 语义）。
func (r *ProjectRepository) AddMember(ctx context.Context, member *model.ProjectMember) error {
	return r.db.WithContext(ctx).
		Where("project_id = ? AND user_id = ?", member.ProjectID, member.UserID).
		Assign("role", member.Role).
		FirstOrCreate(member).Error
}

// RemoveMember 把用户移出项目，返回受影响行数（0 表示本来就不是成员）。
func (r *ProjectRepository) RemoveMember(ctx context.Context, projectID, userID uint64) (int64, error) {
	result := r.db.WithContext(ctx).
		Where("project_id = ? AND user_id = ?", projectID, userID).
		Delete(&model.ProjectMember{})
	return result.RowsAffected, result.Error
}

func (r *ProjectRepository) GetMember(ctx context.Context, projectID, userID uint64) (*model.ProjectMember, error) {
	var member model.ProjectMember
	if err := r.db.WithContext(ctx).Where("project_id = ? AND user_id = ?", projectID, userID).First(&member).Error; err != nil {
		return nil, err
	}
	return &member, nil
}

// MemberRoles 批量返回用户在指定项目内的角色（project_id → role）。
func (r *ProjectRepository) MemberRoles(ctx context.Context, userID uint64, projectIDs []uint64) (map[uint64]string, error) {
	if len(projectIDs) == 0 {
		return map[uint64]string{}, nil
	}
	type row struct {
		ProjectID uint64
		Role      string
	}
	var rows []row
	err := r.db.WithContext(ctx).Model(&model.ProjectMember{}).
		Select("project_id, role").
		Where("user_id = ? AND project_id IN ?", userID, projectIDs).
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	roles := make(map[uint64]string, len(rows))
	for _, item := range rows {
		roles[item.ProjectID] = item.Role
	}
	return roles, nil
}

// ListProjectIDsForUser 返回用户参与的项目 ID（用于数据范围过滤）。
func (r *ProjectRepository) ListProjectIDsForUser(ctx context.Context, userID uint64) ([]uint64, error) {
	var ids []uint64
	if err := r.db.WithContext(ctx).Model(&model.ProjectMember{}).
		Where("user_id = ?", userID).
		Pluck("project_id", &ids).Error; err != nil {
		return nil, err
	}
	return ids, nil
}

func (r *ProjectRepository) DeleteMembers(ctx context.Context, projectID uint64) error {
	return r.db.WithContext(ctx).Where("project_id = ?", projectID).Delete(&model.ProjectMember{}).Error
}

func (r *ProjectRepository) Delete(ctx context.Context, projectID uint64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("project_id = ?", projectID).Delete(&model.ProjectMember{}).Error; err != nil {
			return err
		}
		if err := tx.Where("project_id = ?", projectID).Delete(&model.Cluster{}).Error; err != nil {
			return err
		}
		return tx.Delete(&model.Project{}, projectID).Error
	})
}

func (r *ProjectRepository) ListMembers(ctx context.Context, projectID uint64) ([]*model.ProjectMember, error) {
	var members []*model.ProjectMember
	if err := r.db.WithContext(ctx).Where("project_id = ?", projectID).Order("id ASC").Find(&members).Error; err != nil {
		return nil, err
	}
	return members, nil
}
