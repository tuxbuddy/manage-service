// Package project 项目与成员：创建、查询、更新与成员授权。
//
// 权限模型（第一阶段，沿用旧控制面 project + role 的思路）：
//   - 超级管理员可访问全部项目，MyRole 返回 "global"；
//   - 普通用户只能访问自己是成员的项目；
//   - 项目内角色：admin（可改名、加成员）、member（只读）。
package project

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/ids"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	defaultPageSize = 20
	maxPageSize     = 100
	// GlobalRole 是超级管理员在项目视图中的角色标记。
	GlobalRole = "global"
	// maxProjectNameRunes 对齐旧控制面 footstone.projects 的列宽（varchar(256)）：
	// 新版若按 128 截断，旧的 129–256 字部门名在迁移/改名时会被直接拒绝。
	maxProjectNameRunes = 256
)

// Service 项目域服务。
type Service struct {
	projects *dao.ProjectRepository
	users    *dao.UserRepository
}

func NewService() *Service {
	return &Service{
		projects: dao.NewProjectRepository(),
		users:    dao.NewUserRepository(),
	}
}

// View 返回给接口层的项目视图。
type View struct {
	ID           uint64    `json:"id"`
	Name         string    `json:"name"`
	EnName       string    `json:"en_name"`
	Organization string    `json:"organization"`
	Description  string    `json:"description"`
	OwnerID      uint64    `json:"owner_id"`
	MyRole       string    `json:"my_role"`
	MemberCount  int32     `json:"member_count"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// MemberView 返回给接口层的成员视图。
type MemberView struct {
	UserID      uint64    `json:"user_id"`
	Username    string    `json:"username"`
	DisplayName string    `json:"display_name"`
	Role        string    `json:"role"`
	JoinedAt    time.Time `json:"joined_at"`
}

// Create 创建项目；创建者成为项目管理员。
func (s *Service) Create(ctx context.Context, operator *model.User, name, enName, description string) (*View, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, apperrors.BadRequest("project name is required")
	}
	if len([]rune(name)) > maxProjectNameRunes {
		return nil, apperrors.BadRequest("project name is too long")
	}
	// 部门名称在旧控制面是库层唯一（Project.Name uniqueIndex），这里补回同样的约束：
	// 名称重复会让「项目下拉」出现两个完全一样的条目，且无法通过标识区分。
	if taken, err := s.projects.NameTaken(ctx, name, 0); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "check project name failed", err)
	} else if taken {
		return nil, apperrors.Conflict("部门名称已存在")
	}
	enName = strings.TrimSpace(enName)
	// 部门「标识」在控制台是区分同名部门的唯一依据（项目下拉只显示名称），
	// 允许重复会出现两个看起来完全一样的部门，故在这里做唯一性校验。
	if taken, err := s.projects.EnNameTaken(ctx, enName, 0); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "check en_name failed", err)
	} else if taken {
		return nil, apperrors.Conflict("部门标识已存在")
	}
	project := &model.Project{
		Name:        name,
		EnName:      enName,
		Description: strings.TrimSpace(description),
		OwnerID:     operator.ID,
	}
	member := &model.ProjectMember{UserID: operator.ID, Role: model.ProjectRoleAdmin}
	if err := s.projects.CreateWithMember(ctx, project, member); err != nil {
		// 并发双击时两个请求可能都通过了上面的判重，最终由唯一索引拦下；
		// 这种情况对用户是"重名"，不能暴露成 500。
		if isDuplicateKey(err) {
			return nil, apperrors.Conflict("部门名称已存在")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create project failed", err)
	}
	return &View{
		ID:           project.ID,
		Name:         project.Name,
		EnName:       project.EnName,
		Organization: project.Organization,
		Description:  project.Description,
		OwnerID:      project.OwnerID,
		MyRole:       model.ProjectRoleAdmin,
		MemberCount:  1,
		CreatedAt:    project.CreatedAt,
		UpdatedAt:    project.UpdatedAt,
	}, nil
}

// List 分页查询当前用户可见的项目。
func (s *Service) List(ctx context.Context, operator *model.User, page, pageSize int,
	keyword string) ([]*View, int64, int, int, error) {
	if operator == nil {
		return nil, 0, 0, 0, apperrors.Unauthorized("login required")
	}
	page, pageSize = paging.Normalize(page, pageSize, defaultPageSize, maxPageSize)

	// A machine account ID is not a user ID. Never look up its memberships.
	bound, err := authsvc.ReadProject(ctx, authsvc.ScopeReadAgents)
	if err != nil {
		return nil, 0, page, pageSize, err
	}
	if bound != 0 {
		item, err := s.Get(ctx, operator, bound)
		if err != nil {
			return nil, 0, page, pageSize, err
		}
		if !strings.Contains(strings.ToLower(item.Name), strings.ToLower(strings.TrimSpace(keyword))) {
			return []*View{}, 0, page, pageSize, nil
		}
		if page > 1 {
			return []*View{}, 1, page, pageSize, nil
		}
		return []*View{item}, 1, page, pageSize, nil
	}

	// Only a person can have project memberships. Unbound read/write
	// credentials have no user identity to use for directory lookups.
	if _, machine := authsvc.ServiceAccountFrom(ctx); machine && !operator.IsSuperAdmin {
		return []*View{}, 0, page, pageSize, nil
	}

	var (
		projects []*model.Project
		total    int64
	)
	if operator.IsSuperAdmin {
		projects, total, err = s.projects.ListAll(ctx, page, pageSize, strings.TrimSpace(keyword))
	} else {
		projects, total, err = s.projects.ListForUser(ctx, operator.ID, page, pageSize, strings.TrimSpace(keyword))
	}
	if err != nil {
		return nil, 0, page, pageSize, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}

	ids := make([]uint64, 0, len(projects))
	for _, item := range projects {
		ids = append(ids, item.ID)
	}
	counts, err := s.projects.MemberCounts(ctx, ids)
	if err != nil {
		return nil, 0, page, pageSize, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	var roles map[uint64]string
	if !operator.IsSuperAdmin {
		roles, err = s.projects.MemberRoles(ctx, operator.ID, ids)
		if err != nil {
			return nil, 0, page, pageSize, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
		}
	}

	views := make([]*View, 0, len(projects))
	for _, item := range projects {
		role := roles[item.ID]
		if operator.IsSuperAdmin {
			role = GlobalRole
		}
		views = append(views, &View{
			ID:           item.ID,
			Name:         item.Name,
			EnName:       item.EnName,
			Organization: item.Organization,
			Description:  item.Description,
			OwnerID:      item.OwnerID,
			MyRole:       role,
			MemberCount:  counts[item.ID],
			CreatedAt:    item.CreatedAt,
			UpdatedAt:    item.UpdatedAt,
		})
	}
	return views, total, page, pageSize, nil
}

// Get 查询单个项目（成员或超级管理员）。
func (s *Service) Get(ctx context.Context, operator *model.User, projectID uint64) (*View, error) {
	if bound, restricted := authsvc.BoundProject(ctx); restricted {
		sa, _ := authsvc.ServiceAccountFrom(ctx)
		if operator == nil || bound == 0 || bound != projectID || sa.Scopes == authsvc.ScopeObserveAgents {
			return nil, apperrors.Forbidden("no permission for project")
		}
		item, err := s.loadProject(ctx, bound)
		if err != nil {
			return nil, err
		}
		return &View{ID: item.ID, Name: item.Name}, nil
	}
	project, err := s.loadProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	role, err := s.accessRole(ctx, operator, projectID)
	if err != nil {
		return nil, err
	}
	counts, err := s.projects.MemberCounts(ctx, []uint64{projectID})
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return &View{
		ID:           project.ID,
		Name:         project.Name,
		EnName:       project.EnName,
		Organization: project.Organization,
		Description:  project.Description,
		OwnerID:      project.OwnerID,
		MyRole:       role,
		MemberCount:  counts[projectID],
		CreatedAt:    project.CreatedAt,
		UpdatedAt:    project.UpdatedAt,
	}, nil
}

// Update 修改项目（项目管理员或超级管理员）。name 为空表示不改名；description 按传入值覆盖。
func (s *Service) Update(ctx context.Context, operator *model.User, projectID uint64,
	name, description string) (*View, error) {
	if _, err := s.loadProject(ctx, projectID); err != nil {
		return nil, err
	}
	role, err := s.accessRole(ctx, operator, projectID)
	if err != nil {
		return nil, err
	}
	if role != GlobalRole && role != model.ProjectRoleAdmin {
		return nil, apperrors.Forbidden("project admin required")
	}
	fields := map[string]any{"description": strings.TrimSpace(description)}
	name = strings.TrimSpace(name)
	if name != "" {
		if len([]rune(name)) > maxProjectNameRunes {
			return nil, apperrors.BadRequest("project name is too long")
		}
		if taken, err := s.projects.NameTaken(ctx, name, projectID); err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "check project name failed", err)
		} else if taken {
			return nil, apperrors.Conflict("部门名称已存在")
		}
		fields["name"] = name
	}
	if err := s.projects.Update(ctx, projectID, fields); err != nil {
		if isDuplicateKey(err) {
			return nil, apperrors.Conflict("部门名称已存在")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "update project failed", err)
	}
	return s.Get(ctx, operator, projectID)
}

// isDuplicateKey 识别 MySQL(1062)/SQLite 的唯一约束冲突，
// 让并发写入撞到唯一索引时返回 409，而不是把竞态暴露成 500。
func isDuplicateKey(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Duplicate entry") ||
		strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "duplicate key value")
}

// UpdateProfile 更新项目英文简称与所属组织（旧 ModifyProjectBasic 字段）。
//
// PATCH 语义：nil = 本次不改这个字段，空串 = 明确清空。此前是值语义——
// 请求里没带 en_name 时会把 en_name 写成空串，没带 organization 时同理，
// 只改一个字段会静默抹掉另一个（43 环境实测过一次真实丢数据）。
func (s *Service) UpdateProfile(ctx context.Context, operator *model.User, projectID uint64,
	enName, organization *string) (*View, error) {
	if _, err := s.loadProject(ctx, projectID); err != nil {
		return nil, err
	}
	role, err := s.accessRole(ctx, operator, projectID)
	if err != nil {
		return nil, err
	}
	if role != GlobalRole && role != model.ProjectRoleAdmin {
		return nil, apperrors.Forbidden("project admin required")
	}
	fields := make(map[string]any, 2)
	if enName != nil {
		value := strings.TrimSpace(*enName)
		if len([]rune(value)) > maxProjectNameRunes {
			return nil, apperrors.BadRequest("en_name or organization is too long")
		}
		if taken, err := s.projects.EnNameTaken(ctx, value, projectID); err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "check en_name failed", err)
		} else if taken {
			return nil, apperrors.Conflict("部门标识已存在")
		}
		fields["en_name"] = value
	}
	if organization != nil {
		value := strings.TrimSpace(*organization)
		if len([]rune(value)) > maxProjectNameRunes {
			return nil, apperrors.BadRequest("en_name or organization is too long")
		}
		fields["organization"] = value
	}
	if len(fields) == 0 {
		// 空 PATCH：没有要改的字段，直接回当前视图，别写一行空更新。
		return s.Get(ctx, operator, projectID)
	}
	if err := s.projects.Update(ctx, projectID, fields); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "update project profile failed", err)
	}
	return s.Get(ctx, operator, projectID)
}

// AddMember 添加或更新项目成员（项目管理员或超级管理员）。
func (s *Service) AddMember(ctx context.Context, operator *model.User, projectID, userID uint64,
	role string) (*MemberView, error) {
	role = strings.TrimSpace(role)
	if role != model.ProjectRoleAdmin && role != model.ProjectRoleMember {
		return nil, apperrors.BadRequest("role must be admin or member")
	}
	project, err := s.loadProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	current, err := s.accessRole(ctx, operator, projectID)
	if err != nil {
		return nil, err
	}
	if current != GlobalRole && current != model.ProjectRoleAdmin {
		return nil, apperrors.Forbidden("project admin required")
	}
	// 项目所有者必须保持管理员：允许被降级会让部门陷入「无人可管理」的自锁状态。
	if userID == project.OwnerID && role != model.ProjectRoleAdmin {
		return nil, apperrors.BadRequest("cannot change the project owner's role")
	}
	target, err := s.users.GetByID(ctx, userID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("user not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	member := &model.ProjectMember{ProjectID: projectID, UserID: userID, Role: role}
	if err := s.projects.AddMember(ctx, member); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "add member failed", err)
	}
	joined, err := s.projects.GetMember(ctx, projectID, userID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return &MemberView{
		UserID:      target.ID,
		Username:    target.Username,
		DisplayName: target.DisplayName,
		Role:        joined.Role,
		JoinedAt:    joined.CreatedAt,
	}, nil
}

// RemoveMember 把成员移出项目（项目管理员或超级管理员）。
//
// 只解除成员关系，不删除用户账号；项目所有者与操作者本人不能被移除，
// 避免把自己或所有者锁在部门之外。
func (s *Service) RemoveMember(ctx context.Context, operator *model.User, projectID, userID uint64) error {
	project, err := s.loadProject(ctx, projectID)
	if err != nil {
		return err
	}
	current, err := s.accessRole(ctx, operator, projectID)
	if err != nil {
		return err
	}
	if current != GlobalRole && current != model.ProjectRoleAdmin {
		return apperrors.Forbidden("project admin required")
	}
	if userID == 0 {
		return apperrors.BadRequest("user_id is required")
	}
	if userID == project.OwnerID {
		return apperrors.BadRequest("cannot remove the project owner")
	}
	if operator != nil && userID == operator.ID {
		return apperrors.BadRequest("cannot remove yourself")
	}
	removed, err := s.projects.RemoveMember(ctx, projectID, userID)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "remove member failed", err)
	}
	if removed == 0 {
		return apperrors.NotFound("member not found")
	}
	return nil
}

// ListMembers 查询项目成员（成员或超级管理员）。
func (s *Service) ListMembers(ctx context.Context, operator *model.User, projectID uint64) ([]*MemberView, error) {
	if _, err := s.loadProject(ctx, projectID); err != nil {
		return nil, err
	}
	if _, err := s.accessRole(ctx, operator, projectID); err != nil {
		return nil, err
	}
	members, err := s.projects.ListMembers(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	views := make([]*MemberView, 0, len(members))
	for _, member := range members {
		view := &MemberView{UserID: member.UserID, Role: member.Role, JoinedAt: member.CreatedAt}
		if user, err := s.users.GetByID(ctx, member.UserID); err == nil {
			view.Username = user.Username
			view.DisplayName = user.DisplayName
		}
		views = append(views, view)
	}
	return views, nil
}

func (s *Service) loadProject(ctx context.Context, projectID uint64) (*model.Project, error) {
	project, err := s.projects.GetByID(ctx, projectID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("project not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return project, nil
}

// AccessRole 返回当前用户在项目内的角色；超级管理员返回 GlobalRole。
// 供其他领域（仓库、任务等）做项目级权限校验。
func (s *Service) AccessRole(ctx context.Context, operator *model.User, projectID uint64) (string, error) {
	return s.accessRole(ctx, operator, projectID)
}

// RequireAdmin 校验项目存在且当前用户是项目管理员或超级管理员。
// instance/repository/org 三域各自手写的 requireProjectAdmin/requireAdmin
// 的语义单源（operator 为 nil 视为未登录）。
func (s *Service) RequireAdmin(ctx context.Context, operator *model.User, projectID uint64) error {
	if _, err := s.Get(ctx, operator, projectID); err != nil {
		return err
	}
	role, err := s.AccessRole(ctx, operator, projectID)
	if err != nil {
		return err
	}
	if role != GlobalRole && role != model.ProjectRoleAdmin {
		return apperrors.Forbidden("project admin required")
	}
	return nil
}

// accessRole 返回当前用户在项目内的角色；超级管理员返回 GlobalRole。
func (s *Service) accessRole(ctx context.Context, operator *model.User, projectID uint64) (string, error) {
	if operator == nil {
		return "", apperrors.Unauthorized("login required")
	}
	if _, restricted := authsvc.BoundProject(ctx); restricted {
		return "", apperrors.Forbidden("no permission for project")
	}
	if operator.IsSuperAdmin {
		return GlobalRole, nil
	}
	// Service-account IDs and user IDs are independent sequences. Project
	// credentials use the explicit operation checks above, never user roles.
	if _, machine := authsvc.ServiceAccountFrom(ctx); machine {
		return "", apperrors.Forbidden("no permission for project")
	}
	member, err := s.projects.GetMember(ctx, projectID, operator.ID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", apperrors.Forbidden("no permission for project")
		}
		return "", apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return member.Role, nil
}

// ParseID 解析路径中的项目 ID。
func ParseID(raw string) (uint64, error) {
	id, err := ids.Parse(raw)
	if err != nil {
		return 0, apperrors.BadRequest("project_id must be a positive integer")
	}
	return id, nil
}

// Delete 删除项目；仍有节点/仓库/命令时拒绝，避免悬空资源。
func (s *Service) Delete(ctx context.Context, operator *model.User, projectID uint64) error {
	if _, err := s.loadProject(ctx, projectID); err != nil {
		return err
	}
	role, err := s.accessRole(ctx, operator, projectID)
	if err != nil {
		return err
	}
	if role != GlobalRole && role != model.ProjectRoleAdmin {
		return apperrors.Forbidden("project admin required")
	}
	agents, err := dao.NewAgentRepository().CountByProject(ctx, projectID)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "count agents failed", err)
	}
	if agents > 0 {
		return apperrors.Conflict("project still has agents")
	}
	if _, total, err := dao.NewRepositoryRepository().ListByProject(ctx, projectID, 1, 1, "", ""); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "count repositories failed", err)
	} else if total > 0 {
		return apperrors.Conflict("project still has repositories")
	}
	commands, err := dao.NewCommandRepository().CountCustomByProject(ctx, projectID)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "count commands failed", err)
	}
	if commands > 0 {
		return apperrors.Conflict("project still has custom commands")
	}
	if err := s.projects.Delete(ctx, projectID); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "delete project failed", err)
	}
	return nil
}

// ProjectIDsForUser 返回用户可见的项目 ID 集合；超级管理员返回 nil 哨兵
// （调用方按「不过滤」处理）。统一任务查询面（internal/app/task）的
// 数据范围过滤单源。
func (s *Service) ProjectIDsForUser(ctx context.Context, operator *model.User) ([]uint64, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	if operator.IsSuperAdmin {
		return nil, nil
	}
	ids, err := s.projects.ListProjectIDsForUser(ctx, operator.ID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return ids, nil
}
