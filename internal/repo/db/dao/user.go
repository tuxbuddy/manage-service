package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// UserRepository 控制台用户的持久化访问。
type UserRepository struct {
	db *gorm.DB
}

func NewUserRepository() *UserRepository {
	return &UserRepository{db: db.GetDB()}
}

func (r *UserRepository) Create(ctx context.Context, user *model.User) error {
	return r.db.WithContext(ctx).Create(user).Error
}

func (r *UserRepository) GetByID(ctx context.Context, id uint64) (*model.User, error) {
	var user model.User
	if err := r.db.WithContext(ctx).First(&user, id).Error; err != nil {
		return nil, err
	}
	return &user, nil
}

func (r *UserRepository) GetByUsername(ctx context.Context, username string) (*model.User, error) {
	var user model.User
	if err := r.db.WithContext(ctx).Where("username = ?", username).First(&user).Error; err != nil {
		return nil, err
	}
	return &user, nil
}

// GetByOIDCIdentity 按 (issuer, subject) 取用户：OIDC 身份主键是 (iss, sub)，
// 不同 issuer 下相同的 sub 不代表同一账号（OIDC Core §5.7）。
func (r *UserRepository) GetByOIDCIdentity(ctx context.Context, issuer, sub string) (*model.User, error) {
	var user model.User
	if err := r.db.WithContext(ctx).
		Where("oidc_issuer = ? AND oidc_sub = ?", issuer, sub).First(&user).Error; err != nil {
		return nil, err
	}
	return &user, nil
}

// BindOIDCIdentity 条件绑定 OIDC 身份（仅普通 active 且未绑定的账号可绑）。
// 条件更新把「读取时的检查」原子化到写入路径，防并发覆盖/超管误绑；
// 返回受影响行数（0 = 条件不再满足，由调用方重新判定）。
func (r *UserRepository) BindOIDCIdentity(ctx context.Context, id uint64, issuer, sub string) (int64, error) {
	res := r.db.WithContext(ctx).Model(&model.User{}).
		Where("id = ? AND oidc_sub IS NULL AND is_super_admin = ? AND status = ?",
			id, false, model.UserStatusActive).
		Updates(map[string]any{"oidc_issuer": issuer, "oidc_sub": sub})
	return res.RowsAffected, res.Error
}

// BindOIDCIdentityExplicit 由超管把本地账号显式绑定到统一身份。
// 与 email 自动绑定不同，管理员主动操作允许绑定超管账号；条件仍要求账号启用且未绑定，
// 并由 (oidc_issuer, oidc_sub) 唯一索引兜底同一身份只能落在一个账号上。
func (r *UserRepository) BindOIDCIdentityExplicit(ctx context.Context, id uint64, issuer, sub string) (int64, error) {
	res := r.db.WithContext(ctx).Model(&model.User{}).
		Where("id = ? AND status = ? AND oidc_sub IS NULL AND oidc_issuer IS NULL", id, model.UserStatusActive).
		Updates(map[string]any{"oidc_issuer": issuer, "oidc_sub": sub})
	return res.RowsAffected, res.Error
}

// UnbindOIDCIdentity 解除本地账号的统一身份绑定（幂等）。
func (r *UserRepository) UnbindOIDCIdentity(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Model(&model.User{}).Where("id = ?", id).
		Updates(map[string]any{"oidc_issuer": nil, "oidc_sub": nil}).Error
}

// ListOIDCBindings 返回所有已绑定统一身份的用户（仅取 id 与 oidc_sub 两列）。
func (r *UserRepository) ListOIDCBindings(ctx context.Context) ([]*model.User, error) {
	var users []*model.User
	err := r.db.WithContext(ctx).Select("id", "oidc_sub").
		Where("oidc_issuer IS NOT NULL AND oidc_sub IS NOT NULL AND oidc_sub <> ''").
		Order("id ASC").Find(&users).Error
	return users, err
}

// GetByEmail 按邮箱取用户（OIDC 按 email 匹配本地账号，issue #23 判据 4）。
func (r *UserRepository) GetByEmail(ctx context.Context, email string) (*model.User, error) {
	var user model.User
	if err := r.db.WithContext(ctx).Where("email = ?", email).
		Order("id ASC").First(&user).Error; err != nil {
		return nil, err
	}
	return &user, nil
}

func (r *UserRepository) UpdatePassword(ctx context.Context, id uint64, passwordHash string) error {
	return r.db.WithContext(ctx).Model(&model.User{}).Where("id = ?", id).
		Update("password_hash", passwordHash).Error
}

func (r *UserRepository) Update(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.User{}).Where("id = ?", id).Updates(fields).Error
}

// Delete 删除用户，并级联清理其部门成员关系与路径级权限覆盖。
//
// 只删 users 行会留下 project_members / user_permissions 孤儿记录：部门成员
// 列表出现没有用户名的「幽灵成员」、成员数虚高；一旦新用户复用同一主键，
// 还会凭空继承这些部门与权限。
func (r *UserRepository) Delete(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("user_id = ?", id).Delete(&model.ProjectMember{}).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", id).Delete(&model.UserPermission{}).Error; err != nil {
			return err
		}
		return tx.Delete(&model.User{}, id).Error
	})
}

func (r *UserRepository) Count(ctx context.Context) (int64, error) {
	var total int64
	err := r.db.WithContext(ctx).Model(&model.User{}).Count(&total).Error
	return total, err
}

func (r *UserRepository) List(ctx context.Context, page, pageSize int, keyword string) ([]*model.User, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.User{})
	if keyword != "" {
		like := "%" + keyword + "%"
		query = query.Where("username LIKE ? OR display_name LIKE ?", like, like)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var users []*model.User
	if err := query.Order("id ASC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&users).Error; err != nil {
		return nil, 0, err
	}
	return users, total, nil
}
