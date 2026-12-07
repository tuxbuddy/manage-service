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
	if strings.TrimSpace(in.Name) == "" {
		return nil, apperrors.BadRequest("name is required")
	}
	if in.Level <= 0 {
		in.Level = 1
	}
	row := &model.BusinessHierarchy{ProjectID: projectID, ParentID: in.ParentID, Level: in.Level,
		Name: in.Name, Responser: in.Responser, ClusterID: in.ClusterID,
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
	fields := map[string]any{"parent_id": in.ParentID, "level": in.Level, "name": in.Name,
		"responser": in.Responser, "cluster_id": in.ClusterID, "updated_at": time.Now().UTC()}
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
	if strings.TrimSpace(name) == "" {
		return nil, apperrors.BadRequest("name is required")
	}
	if level <= 0 {
		level = 1
	}
	row := &model.Department{ParentID: parentID, Level: level, Name: name,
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
	fields := map[string]any{"name": name, "parent_id": parentID, "level": level, "updated_at": time.Now().UTC()}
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
	if err := s.repo.DeleteDepartment(ctx, id); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "delete failed", err)
	}
	return nil
}
