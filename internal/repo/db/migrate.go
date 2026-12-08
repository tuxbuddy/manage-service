package db

import "github.com/tuxbuddy/manage-service/internal/repo/db/model"

// renameLegacyTables 旧表名向新表名迁移（存在旧表且新表不存在时 RENAME，
// SQLite / MySQL 语法一致），保留存量对话与分析数据。
func renameLegacyTables() error {
	pairs := [][2]string{
		{"ai_sessions", "ai_sessions"},
		{"ai_messages", "ai_messages"},
		{"ai_attachments", "ai_attachments"},
	}
	for _, p := range pairs {
		if DB.Migrator().HasTable(p[0]) && !DB.Migrator().HasTable(p[1]) {
			if err := DB.Exec("ALTER TABLE " + p[0] + " RENAME TO " + p[1]).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// AutoMigrate 建表 / 增量迁移。新增领域时在此追加模型。
func AutoMigrate() error {
	if err := renameLegacyTables(); err != nil {
		return err
	}
	return DB.AutoMigrate(
		&model.Agent{},
		&model.AgentRegisterToken{},
		&model.AgentCertificate{},
		&model.Cluster{},
		&model.InstancePackage{},
		&model.InstancePatch{},
		&model.InstancePlugin{},
		&model.InstanceSystemArg{},
		&model.InstancePluginData{},
		&model.OpsTask{},
		&model.OpsTaskTarget{},
		&model.Artifact{},
		&model.ArtifactUpload{},
		&model.ArtifactChunk{},
		&model.MetricSample{},
		&model.MetricDescription{},
		&model.MetricTagInfo{},
		&model.RepositoryAIAnalysis{},
		&model.RepositoryNodeArtifact{},
		&model.AuditLog{},
		&model.UserPermission{},
		&model.AISession{},
		&model.AIMessage{},
		&model.AIAttachment{},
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
		&model.RepositoryQuarantineRecord{},
		&model.RepositoryNodeTask{},
		&model.RepositorySyncSchedule{},
		&model.RepositoryGPGKey{},
		&model.RepositoryUpload{},
		&model.RepositoryUploadChunk{},
		&model.RepositoryStorageDistribution{},
		&model.RepositoryStorageNode{},
		&model.RepositoryPreflightRecord{},
		&model.RepositoryNodeEnrollment{},
		&model.RepositoryInstallSource{},
		&model.RepositoryRegistrationAllowlist{},
		&model.RepositoryUpstreamProfile{},
		&model.BusinessHierarchy{},
		&model.InstanceIPMapping{},
		&model.Department{},
		&model.Command{},
		&model.CommandAction{},
	)
}
