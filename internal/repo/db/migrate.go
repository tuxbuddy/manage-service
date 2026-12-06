package db

import "github.com/yi-nology/manage-service/internal/repo/db/model"

// AutoMigrate 建表 / 增量迁移。新增领域时在此追加模型。
func AutoMigrate() error {
	return DB.AutoMigrate(
		&model.Agent{},
		&model.AgentRegisterToken{},
		&model.AgentCertificate{},
		&model.Cluster{},
		&model.InstancePackage{},
		&model.InstancePatch{},
		&model.InstancePlugin{},
		&model.InstanceSystemArg{},
		&model.OpsTask{},
		&model.OpsTaskTarget{},
		&model.Artifact{},
		&model.ArtifactUpload{},
		&model.ArtifactChunk{},
		&model.MetricSample{},
		&model.AuditLog{},
		&model.UserPermission{},
		&model.AISession{},
		&model.AIMessage{},
		&model.UserFavorite{},
		&model.User{},
		&model.Project{},
		&model.ProjectMember{},
		&model.Repository{},
		&model.UpstreamSource{},
		&model.RepositoryTask{},
		&model.RepositoryPackage{},
		&model.RepositoryRevision{},
		&model.RepositoryDistribution{},
		&model.RepositoryTaskLog{},
		&model.RepositorySyncSchedule{},
		&model.RepositoryGPGKey{},
		&model.RepositoryUpload{},
		&model.RepositoryUploadChunk{},
		&model.RepositoryStorageNode{},
		&model.RepositoryPreflightRecord{},
		&model.RepositoryNodeEnrollment{},
		&model.RepositoryInstallSource{},
		&model.RepositoryRegistrationAllowlist{},
		&model.Command{},
		&model.CommandAction{},
	)
}
