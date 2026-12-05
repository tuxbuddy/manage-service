package db

import "github.com/yi-nology/manage-service/internal/repo/db/model"

// AutoMigrate 建表 / 增量迁移。新增领域时在此追加模型。
func AutoMigrate() error {
	return DB.AutoMigrate(
		&model.Agent{},
		&model.User{},
		&model.Project{},
		&model.ProjectMember{},
		&model.Repository{},
		&model.UpstreamSource{},
		&model.RepositoryTask{},
		&model.RepositoryPackage{},
	)
}
