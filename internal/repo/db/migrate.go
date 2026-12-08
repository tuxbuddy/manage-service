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
	if err := autoMigrateTables(); err != nil {
		return err
	}
	// 修复历史数据：旧版删除用户只删 users 行，project_members 会留下
	// 没有用户名的「幽灵成员」（成员数虚高，主键复用后还会让新用户凭空继承部门）。
	if err := cleanOrphanProjectMembers(); err != nil {
		return err
	}
	// 同理：旧版删除仓库不清理 repository_ai_analyses，每条含问答全文（2~4KB）。
	return cleanOrphanRepositoryAnalyses()
}

// cleanOrphanProjectMembers 清理指向已不存在用户的部门成员记录；幂等。
func cleanOrphanProjectMembers() error {
	return DB.Exec("DELETE FROM project_members WHERE user_id NOT IN (SELECT id FROM users)").Error
}

// cleanOrphanRepositoryAnalyses 清理仓库已不存在、但分析历史仍残留的记录；幂等。
// 这一批是「删除仓库级联清理」上线前留下的数据，不清会永久占用存储。
func cleanOrphanRepositoryAnalyses() error {
	return DB.Exec("DELETE FROM repository_ai_analyses WHERE repository_id NOT IN (SELECT id FROM repositories)").Error
}

func autoMigrateTables() error {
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
