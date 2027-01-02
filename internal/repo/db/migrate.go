package db

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/oekit/logx"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"gorm.io/gorm"
)

// ===== 迁移模式（issue #26：prod 可关闭启动期迁移）=====
//
// MIGRATION_MODE 环境变量显式覆盖（auto | skip，大小写不敏感）；
// 未设置时按 SERVER_MODE 推导：
//   - release（生产）→ skip：启动期不迁移，由运维显式执行（make migrate），
//     启动时只做只读 schema 校验，缺表/缺列拒绝启动（fail fast，避免带着
//     错误 schema 起服务后在请求路径上炸）；
//   - 其余（dev / 测试）→ auto：启动期执行迁移。
//
// 非法值直接报错（fail fast，绝不静默按错误模式迁移）。
const (
	MigrationModeAuto = "auto"
	MigrationModeSkip = "skip"
)

// resolveMigrationMode 解析迁移模式（见上）。
func resolveMigrationMode(serverMode string) (string, error) {
	if v := strings.TrimSpace(os.Getenv("MIGRATION_MODE")); v != "" {
		switch m := strings.ToLower(v); m {
		case MigrationModeAuto, MigrationModeSkip:
			return m, nil
		default:
			return "", fmt.Errorf("invalid MIGRATION_MODE %q (want %s|%s)",
				v, MigrationModeAuto, MigrationModeSkip)
		}
	}
	if strings.EqualFold(strings.TrimSpace(serverMode), "release") {
		return MigrationModeSkip, nil
	}
	return MigrationModeAuto, nil
}

// StartupMigrate 是启动路径入口（bootstrap 调用）：按迁移模式决定
// 「执行迁移」还是「只读校验后跳过」。模式解析 / 加锁 / 分阶段执行都在
// db 包内完成，调用方只传已解析好的 SERVER_MODE（conf 兼顾 env 与 YAML）。
func StartupMigrate(serverMode string) error {
	mode, err := resolveMigrationMode(serverMode)
	if err != nil {
		return err
	}
	if mode == MigrationModeSkip {
		// 只读校验，不取锁：schema 与模型不一致 ⇒ 拒绝启动，
		// 提示运维显式执行迁移（issue #26 判据 4）。
		if err := VerifySchema(); err != nil {
			return fmt.Errorf("MIGRATION_MODE=skip but schema mismatch: %w "+
				"(run `make migrate` or set MIGRATION_MODE=auto)", err)
		}
		logx.Info("startup migration skipped; schema verified",
			"mode", MigrationModeSkip, "server_mode", serverMode)
		return nil
	}
	logx.Info("running startup migration", "mode", MigrationModeAuto,
		"server_mode", serverMode)
	return Migrate()
}

// Migrate 执行一次完整迁移（加跨副本锁）：schema 阶段 → 数据修复阶段。
// 幂等可重入：重复执行结果一致，中断后可安全重跑（阶段内各自幂等，
// 见 MigrateSchema / RepairData 注释）。
func Migrate() error {
	// 迁移前备份提示（issue #26 判据 5）：schema 变更不可自动回滚。
	logx.Info("migrating: ensure a database backup exists before schema changes " +
		"(see deploy/README.md)")
	return runMigrations(MigrateSchema, RepairData)
}

// AutoMigrate 是旧入口的兼容别名（= Migrate，含跨副本锁）。
// 供 cmd/migrate-legacy 与存量测试调用；新代码请用 Migrate /
// StartupMigrate 以显式表达意图。
func AutoMigrate() error { return Migrate() }

// runMigrations 按序执行两个阶段（先 schema 后数据修复），全程持有
// 迁移锁；schema 失败则不进修复阶段，修复失败原样上抛（下次重跑）。
// 两个阶段作为参数注入，便于测试断言执行顺序与互斥（issue #26 判据 1/2）。
func runMigrations(schema, repair func() error) error {
	release, err := acquireMigrationLock()
	if err != nil {
		return fmt.Errorf("acquire migration lock: %w", err)
	}
	defer release()
	if err := schema(); err != nil {
		return fmt.Errorf("schema phase: %w", err)
	}
	if err := repair(); err != nil {
		return fmt.Errorf("data-repair phase: %w", err)
	}
	return nil
}

// ===== schema 阶段（DDL，幂等）=====

// MigrateSchema 是 schema 阶段：旧表改名 + AutoMigrate 建表/增列。
// 全部为幂等 DDL（存在即跳过 / 缺列补齐），重复执行与中断重跑都安全。
// 数据修复（DML）刻意不在本阶段 —— DDL 与 DML 分离（issue #26 判据 3），
// 只读副本 / 运维窗口可单独执行其中任一阶段。
func MigrateSchema() error {
	if err := renameLegacyTables(); err != nil {
		return err
	}
	if err := autoMigrateTables(); err != nil {
		return err
	}
	if err := verifyAuditWriteKey(); err != nil {
		return err
	}
	// MySQL 的 DATETIME 不保留写入时的时区。还原或更换本地时区后，
	// 汇总与过期都按 epoch 秒检索，原覆盖索引前两列是节点和指标，
	// 无法支持跨全部节点的时间范围查询。其他数据库复用原 ts 索引。
	if DB.Name() == "mysql" && !DB.Migrator().HasIndex(&model.MetricSample{}, "idx_metric_samples_epoch") {
		return DB.Exec("CREATE INDEX idx_metric_samples_epoch ON metric_samples (ts_unix)").Error
	}
	return nil
}

// renameLegacyTables 旧表名向新表名迁移（存在旧表且新表不存在时 RENAME，
// SQLite / MySQL 语法一致），保留存量对话与分析数据。幂等：任一表已就位即跳过。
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

func autoMigrateTables() error {
	return DB.AutoMigrate(schemaModels()...)
}

// schemaModels 是全部领域模型清单（唯一真相源）：AutoMigrate 建表与
// VerifySchema 只读校验共用，避免两份清单漂移。新增领域在此追加。
func schemaModels() []any {
	return []any{
		&model.Agent{},
		&model.AgentRegisterToken{},
		&model.AgentCertificate{},
		&model.AgentSelfUpdateEvent{},
		&model.Cluster{},
		&model.InstancePackage{},
		&model.InstancePatch{},
		&model.InstancePlugin{},
		&model.InstanceSystemArg{},
		&model.InstanceUser{},
		&model.InstanceNIC{},
		&model.InstanceDisk{},
		&model.InstancePCIDevice{},
		&model.InstancePluginData{},
		&model.EdgePlanRun{},
		&model.BPFHistogramSample{},
		&model.BPFHistogramBucket{},
		&model.BPFHistogramRollup{},
		&model.BPFKernelEvent{},
		&model.AlertRule{},
		&model.AlertInstance{},
		&model.AlertChannel{},
		&model.Incident{},
		&model.IncidentEvent{},
		&model.DutyPolicy{},
		&model.DutyReview{},
		&model.DutyRetentionMark{},
		&model.AlertSilence{},
		&model.AlertDelivery{},
		&model.TerminalSession{},
		&model.TerminalInput{},
		&model.TerminalOutput{},
		&model.OpsTask{},
		&model.OpsTaskTarget{},
		&model.DiagnosisTask{},
		&model.Artifact{},
		&model.ArtifactUpload{},
		&model.ArtifactChunk{},
		&model.MetricSample{},
		&model.MetricUploadReceipt{},
		&model.PluginUploadReceipt{},
		&model.MetricUploadReplayPage{},
		&model.MetricCatalog{},
		&model.MetricDescription{},
		&model.MetricTagInfo{},
		&model.MetricRollup{},
		&model.MetricRollupState{},
		&model.MetricLatest{},
		&model.RepositoryAIAnalysis{},
		&model.RepositoryNodeArtifact{},
		&model.AuditLog{},
		&model.UserPermission{},
		&model.AISession{},
		&model.AIMessage{},
		&model.AIAttachment{},
		&model.UserFavorite{},
		&model.User{},
		&model.UserSession{},
		&model.OIDCLogoutJTI{},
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
		&model.RepositoryControlLease{},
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
		&model.ServiceAccount{},
		&model.EventSubscription{},
		&model.EventDelivery{},
		&model.AgentPresenceState{},
		&model.IdempotencyRecord{},
		&model.LeaderLease{},
		&model.VerificationTask{},
		&model.VerificationAttempt{},
		&model.ApprovalCredential{},
		&model.K8sResource{},
		&model.VulnerabilityFinding{},
		&model.VulnScanRun{},
		&model.BaselineFinding{},
		&model.BaselineScanRun{},
		&model.AuthLoginThrottle{},
		&model.AuthCacheGeneration{},
		&model.VulnAdvisory{},
		&model.RelayNode{},
		&model.RelayCertificate{},
		&model.RelayACLRule{},
		&model.RelayOpenEvent{},
		&model.RelayIngressConfig{},
		&model.JobScript{}, &model.JobScriptVersion{},
		&model.JobPlaybook{}, &model.JobPlaybookVersion{}, &model.JobPlaybookStep{},
		&model.JobTargetSelector{}, &model.JobSchedule{},
		&model.JobExecution{}, &model.JobExecutionTarget{}, &model.JobExecutionStep{},
		&model.JobDangerRule{},
		&model.PatchCatalog{}, &model.PatchBaseline{}, &model.PatchAssessmentRun{},
		&model.PatchAssessment{}, &model.PatchAssessmentItem{}, &model.PatchPlan{},
		&model.PatchPlanTarget{}, &model.PatchSchedule{},
	}
}

// VerifySchema 只读校验 schema 与模型清单是否一致（不改任何数据）：
// 逐模型检查表存在性与列完整性（库中缺模型列 ⇒ 报缺失；库中多列不报，
// gorm AutoMigrate 只增不减）。供 MIGRATION_MODE=skip 的启动校验与运维
// 排查使用。返回的 error 列出全部不一致项（截断到前 10 条避免刷屏）。
func VerifySchema() error {
	var problems []string
	for _, m := range schemaModels() {
		if !DB.Migrator().HasTable(m) {
			problems = append(problems, tableNameOf(m)+"(missing table)")
			continue
		}
		stmt := &gorm.Statement{DB: DB}
		if err := stmt.Parse(m); err != nil {
			problems = append(problems, fmt.Sprintf("%T(parse: %v)", m, err))
			continue
		}
		types, err := DB.Migrator().ColumnTypes(stmt.Schema.Table)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s(column introspect: %v)",
				stmt.Schema.Table, err))
			continue
		}
		actual := make(map[string]bool, len(types))
		for _, t := range types {
			actual[strings.ToLower(t.Name())] = true
		}
		var missing []string
		for _, col := range stmt.Schema.DBNames {
			if !actual[strings.ToLower(col)] {
				missing = append(missing, col)
			}
		}
		if len(missing) > 0 {
			problems = append(problems,
				fmt.Sprintf("%s(missing columns: %s)", stmt.Schema.Table,
					strings.Join(missing, ",")))
		} else if _, ok := m.(*model.AuditLog); ok {
			if err := verifyAuditWriteKey(); err != nil {
				problems = append(problems, err.Error())
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	shown := problems
	if len(shown) > 10 {
		shown = shown[:10]
	}
	return fmt.Errorf("%d schema mismatches (first %d): %s",
		len(problems), len(shown), strings.Join(shown, "; "))
}

// tableNameOf 取模型对应的表名（走 gorm 命名解析，含 TableName() 覆盖）。
func tableNameOf(m any) string {
	stmt := &gorm.Statement{DB: DB}
	if err := stmt.Parse(m); err != nil {
		return fmt.Sprintf("%T", m)
	}
	return stmt.Schema.Table
}

// ===== 数据修复阶段（DML，幂等）=====

// RepairData 是数据修复阶段：清理历史遗留的孤儿数据。
// 每个修复任务单独门控（目标表不存在则跳过 —— 单独执行本阶段也安全）
// 且幂等（DELETE 语句，重复执行结果一致，中断后可安全重跑）。
// 与 schema 阶段分离（issue #26 判据 3），可作为独立可审计任务执行。
func RepairData() error {
	repairs := []struct {
		name string
		fn   func() error
	}{
		// 旧版删除用户只删 users 行，project_members 会留下没有用户名的
		// 「幽灵成员」（成员数虚高，主键复用后还会让新用户凭空继承部门）。
		{"cleanOrphanProjectMembers", cleanOrphanProjectMembers},
		// 同理：旧版删除用户不清理 user_permissions，主键复用后新用户会
		// 凭空继承这些路径权限。
		{"cleanOrphanUserPermissions", cleanOrphanUserPermissions},
		// 旧版删除节点不清理 IP 映射与资产清单，会留下指向已删节点的孤儿记录。
		{"cleanOrphanAgentAssets", cleanOrphanAgentAssets},
		// 旧版删除仓库不清理 repository_ai_analyses，每条含问答全文（2~4KB）。
		{"cleanOrphanRepositoryAnalyses", cleanOrphanRepositoryAnalyses},
		// issue #68：存量采样表的指标名一次性回填到 metric_catalog 维度表
		//（空表门控：只在维度表为空时扫全表，后续启动计数即跳过）。
		{"backfillMetricCatalog", backfillMetricCatalog},
		// issue #68：项目删除后指标名维度行无归属，随孤儿清理一并删除。
		{"cleanOrphanMetricCatalog", cleanOrphanMetricCatalog},
		// issue #69 性能回归：采样点 ts_unix（epoch 秒）存量回填，供
		// idx_metric_epoch_cover 覆盖索引做无解析分桶（空回填门控：已就绪即跳过）。
		{"backfillMetricTSUnix", backfillMetricTSUnix},
		{"repairReceiptLatest", repairReceiptLatest},
		// OIDC 身份主键从 sub 收紧为 (iss, sub)：存量 oidc_sub 补 issuer、
		// 空串归一为 NULL，并清理旧非唯一索引下的重复绑定（幂等）。
		{"backfillUserOIDCIssuer", backfillUserOIDCIssuer},
		// issue #96：终端输入投递语义从 delivered 布尔换成 租约+确认 三列。
		// 旧列 delivered=true 的行（旧语义「已投递、永不再投」）回填
		// acked_at，升级后不会被重新投递给 agent 重放历史命令。
		{"backfillTerminalInputAcks", backfillTerminalInputAcks},
	}
	for _, r := range repairs {
		if err := r.fn(); err != nil {
			return fmt.Errorf("%s: %w", r.name, err)
		}
	}
	return nil
}

// cleanOrphanProjectMembers 清理指向已不存在用户的部门成员记录；幂等。
func cleanOrphanProjectMembers() error {
	if !DB.Migrator().HasTable(&model.ProjectMember{}) {
		return nil
	}
	return DB.Exec("DELETE FROM project_members WHERE user_id NOT IN (SELECT id FROM users)").Error
}

// cleanOrphanUserPermissions 清理指向已不存在用户的路径级权限；幂等。
func cleanOrphanUserPermissions() error {
	if !DB.Migrator().HasTable(&model.UserPermission{}) {
		return nil
	}
	return DB.Exec("DELETE FROM user_permissions WHERE user_id NOT IN (SELECT id FROM users)").Error
}

// cleanOrphanAgentAssets 清理节点已不存在的资产侧数据；幂等。
// IP 映射、软件包/补丁/插件清单、节点证书都挂在节点上，节点删除后必须一并清掉。
// 逐表门控：单独执行修复阶段时缺表即跳过该条。
//
// 属于一次性旧数据修复：当前 AgentRepository.Delete 已级联清理这些表，
// 完成后记入 schema_data_repairs，后续启动不再重复扫描大表（instance_plugin_data
// 可达千万行）。
func cleanOrphanAgentAssets() error {
	if !DB.Migrator().HasTable(&model.Agent{}) {
		return nil
	}
	done, err := repairRecorded("cleanOrphanAgentAssets")
	if err != nil {
		return err
	}
	if done {
		return nil
	}
	statements := []struct {
		table string
		sql   string
	}{
		{"instance_ip_mappings", "DELETE FROM instance_ip_mappings WHERE agent_id NOT IN (SELECT id FROM agents)"},
		{"instance_packages", "DELETE FROM instance_packages WHERE agent_id NOT IN (SELECT id FROM agents)"},
		{"instance_patches", "DELETE FROM instance_patches WHERE agent_id NOT IN (SELECT id FROM agents)"},
		{"instance_plugins", "DELETE FROM instance_plugins WHERE agent_id NOT IN (SELECT id FROM agents)"},
		{"instance_system_args", "DELETE FROM instance_system_args WHERE agent_id NOT IN (SELECT id FROM agents)"},
		{"instance_users", "DELETE FROM instance_users WHERE agent_id NOT IN (SELECT id FROM agents)"},
		{"instance_nics", "DELETE FROM instance_nics WHERE agent_id NOT IN (SELECT id FROM agents)"},
		{"instance_disks", "DELETE FROM instance_disks WHERE agent_id NOT IN (SELECT id FROM agents)"},
		{"instance_pci", "DELETE FROM instance_pci WHERE agent_id NOT IN (SELECT id FROM agents)"},
		{"instance_plugin_data", "DELETE FROM instance_plugin_data WHERE agent_id NOT IN (SELECT id FROM agents)"},
		{"agent_certificates", "DELETE FROM agent_certificates WHERE agent_id NOT IN (SELECT id FROM agents)"},
		{"agent_selfupdate_events", "DELETE FROM agent_selfupdate_events WHERE agent_id NOT IN (SELECT id FROM agents)"},
	}
	for _, stmt := range statements {
		if !DB.Migrator().HasTable(stmt.table) {
			continue
		}
		if err := DB.Exec(stmt.sql).Error; err != nil {
			return err
		}
	}
	return recordRepair("cleanOrphanAgentAssets")
}

// cleanOrphanRepositoryAnalyses 清理仓库已不存在、但分析历史仍残留的记录；幂等。
// 这一批是「删除仓库级联清理」上线前留下的数据，不清会永久占用存储。
func cleanOrphanRepositoryAnalyses() error {
	if !DB.Migrator().HasTable(&model.RepositoryAIAnalysis{}) {
		return nil
	}
	return DB.Exec("DELETE FROM repository_ai_analyses WHERE repository_id NOT IN (SELECT id FROM repositories)").Error
}

// backfillMetricCatalog 把存量采样表里出现过的 (project_id, metric) 一次性
// 回填到指标名维度表（issue #68）：升级后 names 查询立刻走快路径，不必等
// 各项目首轮上报/查询兜底。
//
// 门控：仅维度表为空时执行——首次迁移（schema 阶段刚建空表）才扫全表，
// 后续启动 COUNT 即跳过，不给启动路径加 300 万行扫描。维度表非空即视为
// 已由本修复或 Ingest 上报维护；若回填曾中断留下部分行，缺口由查询面
// 兜底自愈（Names 发现项目维度为空时回源旧查询并回填）。
func backfillMetricCatalog() error {
	if !DB.Migrator().HasTable(&model.MetricCatalog{}) {
		return nil
	}
	var count int64
	if err := DB.Model(&model.MetricCatalog{}).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	return DB.Exec(`INSERT INTO metric_catalog (project_id, metric)
		SELECT DISTINCT a.project_id, m.metric
		FROM metric_samples m JOIN agents a ON a.id = m.agent_id
		WHERE a.project_id <> 0`).Error
}

// cleanOrphanMetricCatalog 清理项目已删除的指标名维度行；幂等。
// 维度表只有几十行/项目，NOT IN 子查询开销可忽略。
func cleanOrphanMetricCatalog() error {
	if !DB.Migrator().HasTable(&model.MetricCatalog{}) {
		return nil
	}
	return DB.Exec("DELETE FROM metric_catalog WHERE project_id NOT IN (SELECT id FROM projects)").Error
}

// metricTSUnixBackfillChunk 是 ts_unix 回填的单批行数：300 万行分成 30 批，
// 每批独立提交，限制 WAL 峰值（实测 89 万行 ≈10MB WAL / 3s；300 万行量级
// 十几秒，仅首次升级启动发生一次）。
const metricTSUnixBackfillChunk = 100000

// backfillMetricTSUnix 给存量 metric_samples 回填 ts_unix = unixepoch(ts)；
// 幂等（WHERE ts_unix = 0 门控，已就绪时 COUNT 即返回），新写入由
// MetricSample.BeforeCreate 自动填充。
//
// 属于一次性存量回填：ts_unix=0 的 COUNT 在千万行表上没有可用索引（会全表
// 扫描约 48s），完成后记入 schema_data_repairs，后续启动直接跳过。
//
// 顺带清理 2026-12-15 过渡期的 idx_metric_cover(agent_id, metric, ts, value)：
// 它已被带整数 epoch 的 idx_metric_epoch_cover 取代，留着只占空间并拖慢写入。
func backfillMetricTSUnix() error {
	if !DB.Migrator().HasTable(&model.MetricSample{}) {
		return nil
	}
	done, err := repairRecorded("backfillMetricTSUnix")
	if err != nil {
		return err
	}
	if done {
		return nil
	}
	if DB.Migrator().HasIndex(&model.MetricSample{}, "idx_metric_cover") {
		if err := DB.Migrator().DropIndex(&model.MetricSample{}, "idx_metric_cover"); err != nil {
			return err
		}
	}
	var pending int64
	if err := DB.Model(&model.MetricSample{}).Where("ts_unix = 0").Count(&pending).Error; err != nil {
		return err
	}
	if pending == 0 {
		return recordRepair("backfillMetricTSUnix")
	}
	// 各数据库方言的 epoch 表达式；只用于存量回填，新数据由钩子写入。
	expr := ""
	switch DB.Name() {
	case "mysql":
		expr = "UNIX_TIMESTAMP(ts)"
	case "postgres":
		expr = "CAST(EXTRACT(EPOCH FROM ts) AS bigint)"
	default:
		expr = "CAST(strftime('%s', ts) AS INTEGER)"
	}
	for {
		var res *gorm.DB
		if DB.Name() == "mysql" {
			res = DB.Exec("UPDATE metric_samples SET ts_unix = "+expr+
				" WHERE ts_unix = 0 ORDER BY id LIMIT ?", metricTSUnixBackfillChunk)
		} else {
			res = DB.Exec("UPDATE metric_samples SET ts_unix = "+expr+
				" WHERE id IN (SELECT id FROM metric_samples WHERE ts_unix = 0 LIMIT ?)",
				metricTSUnixBackfillChunk)
		}
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			break
		}
	}
	return recordRepair("backfillMetricTSUnix")
}

// backfillUserOIDCIssuer 把存量 OIDC 绑定迁移到 (iss, sub) 复合主键形态：
//  1. 旧模型 oidc_sub 是非指针 string，本地账号存量行可能是空串 ” 而非
//     NULL —— 先归一为 NULL，避免复合唯一索引/绑定条件把本地账号当成已绑定；
//  2. 旧非唯一索引下并发 JIT 可能产生同一 sub 绑多行 —— 保留最早一行、
//     其余解除绑定（否则回填 issuer 会撞复合唯一索引；管理员可重新绑定）；
//  3. 配置了 AUTH_OIDC_ISSUER_URL 时，为 oidc_sub 非空且 issuer 为空的存量
//     行回填 issuer（单 issuer 部署的迁移口径；未配置则跳过并告警，待带
//     issuer 配置执行迁移/重启后补齐）。
//
// 幂等：重复执行行数不变。
func backfillUserOIDCIssuer() error {
	if !DB.Migrator().HasTable(&model.User{}) ||
		!DB.Migrator().HasColumn(&model.User{}, "oidc_issuer") {
		return nil
	}
	if err := DB.Model(&model.User{}).Where("oidc_sub = ?", "").
		Update("oidc_sub", nil).Error; err != nil {
		return err
	}
	var dupSubs []string
	if err := DB.Model(&model.User{}).
		Where("oidc_sub IS NOT NULL AND oidc_issuer IS NULL").
		Group("oidc_sub").Having("COUNT(*) > 1").
		Pluck("oidc_sub", &dupSubs).Error; err != nil {
		return err
	}
	for _, sub := range dupSubs {
		var ids []uint64
		if err := DB.Model(&model.User{}).
			Where("oidc_sub = ? AND oidc_issuer IS NULL", sub).
			Order("id ASC").Pluck("id", &ids).Error; err != nil {
			return err
		}
		if len(ids) <= 1 {
			continue
		}
		if err := DB.Model(&model.User{}).Where("id IN ?", ids[1:]).
			Update("oidc_sub", nil).Error; err != nil {
			return err
		}
		logx.Warn("duplicate legacy oidc_sub bindings cleared (keep earliest)",
			"subject", sub, "kept_user_id", ids[0], "cleared", len(ids)-1)
	}
	issuer := ""
	if conf.GlobalConfig != nil {
		issuer = strings.TrimSpace(conf.GlobalConfig.Auth.OIDC.IssuerURL)
	}
	var pending int64
	if err := DB.Model(&model.User{}).
		Where("oidc_sub IS NOT NULL AND oidc_issuer IS NULL").Count(&pending).Error; err != nil {
		return err
	}
	if pending == 0 {
		return nil
	}
	if issuer == "" {
		logx.Warn("legacy oidc_sub rows need issuer backfill; set AUTH_OIDC_ISSUER_URL and re-run migration",
			"pending", pending)
		return nil
	}
	res := DB.Model(&model.User{}).
		Where("oidc_sub IS NOT NULL AND oidc_issuer IS NULL").
		Update("oidc_issuer", issuer)
	if res.Error != nil {
		return res.Error
	}
	logx.Info("backfilled legacy oidc issuer", "issuer", issuer, "rows", res.RowsAffected)
	return nil
}

// backfillTerminalInputAcks 把旧投递语义（delivered 布尔）迁移到租约+确认
// 语义（issue #96）：delivered=true 的存量行回填 acked_at（= created_at，
// 语义「已投递即视同已确认、永不再投」），避免升级后这些历史输入因
// acked_at IS NULL 而被重新投给 agent 重放。幂等（WHERE delivered = TRUE AND
// acked_at IS NULL 门控 + 旧列缺失即跳过——全新库没有 delivered 列）。
// 布尔字面量用 TRUE 而不是 1：PostgreSQL 的 delivered 列是 boolean（= 1 报
// operator does not exist: boolean = integer），SQLite/MySQL 同样接受 TRUE。
func backfillTerminalInputAcks() error {
	if !DB.Migrator().HasTable(&model.TerminalInput{}) ||
		!DB.Migrator().HasColumn(&model.TerminalInput{}, "delivered") {
		return nil
	}
	res := DB.Exec("UPDATE terminal_inputs SET acked_at = created_at " +
		"WHERE delivered = TRUE AND acked_at IS NULL")
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		logx.Info("backfilled terminal input acks from legacy delivered flag",
			"rows", res.RowsAffected)
	}
	return nil
}
