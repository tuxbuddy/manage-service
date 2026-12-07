package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func setupTarget(t *testing.T) (root string) {
	t.Helper()
	root = t.TempDir()
	cfg := &conf.DatabaseConfig{Driver: "sqlite", DBName: filepath.Join(root, "target.db")}
	if err := db.Init(cfg); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Repository: conf.RepositoryConfig{
		PublishRoot: filepath.Join(root, "publish"), MaxPackageBytes: 1 << 20, DownloadWorkers: 1,
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })
	return root
}

func TestMigrateRepositoryContent(t *testing.T) {
	root := setupTarget(t)
	ctx := context.Background()
	gormDB := db.GetDB()
	admin := &model.User{Username: "admin", PasswordHash: "x", DisplayName: "admin",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := gormDB.Create(admin).Error; err != nil {
		t.Fatalf("create admin: %v", err)
	}
	project := &model.Project{Name: "demo", OwnerID: admin.ID}
	if err := gormDB.Create(project).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	agent := &model.Agent{ID: 7, AgentUUID: "agent-7", ProjectID: project.ID,
		Hostname: "node-7", IP: "10.0.0.7", Status: model.AgentStatusAllowed, AgentInstalled: true}
	if err := gormDB.Create(agent).Error; err != nil {
		t.Fatalf("create agent: %v", err)
	}
	repo := &model.Repository{ID: 5, ProjectID: project.ID, Name: "legacy-repo",
		PackageFormat: model.PackageFormatRPM, Arch: "x86_64", MirrorPath: "/legacy/uuid-repo",
		Status: model.RepositoryStatusEnabled}
	if err := gormDB.Create(repo).Error; err != nil {
		t.Fatalf("create repository: %v", err)
	}

	mirrorRoot := filepath.Join(root, "mirrors")
	payload := []byte("legacy rpm payload")
	relative := "revisions-private/uuid-repo/rev-1/demo-1.0-1.x86_64.rpm"
	payloadPath := filepath.Join(mirrorRoot, "uuid-repo", filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(payloadPath), 0o755); err != nil {
		t.Fatalf("mkdir payload: %v", err)
	}
	if err := os.WriteFile(payloadPath, payload, 0o644); err != nil {
		t.Fatalf("write payload: %v", err)
	}

	srcPath := filepath.Join(root, "legacy.db")
	src, err := sql.Open("sqlite", srcPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	defer src.Close()
	statements := []string{
		`CREATE TABLE repository_packages (
			id TEXT PRIMARY KEY, repository_id TEXT, revision_id TEXT, name TEXT, epoch TEXT,
			version TEXT, package_release TEXT, architecture TEXT, nevra TEXT, file_name TEXT,
			relative_path TEXT, size_bytes INTEGER, sha256 TEXT, package_source TEXT)`,
		`CREATE TABLE repository_revisions (
			id TEXT PRIMARY KEY, repository_id TEXT, package_count INTEGER, status TEXT, created_at TEXT)`,
		`CREATE TABLE repository_distributions (
			id TEXT PRIMARY KEY, repository_id TEXT, project_id INTEGER, revision_id TEXT,
			status TEXT, requested_by TEXT, error_message TEXT, created_at TEXT)`,
		`CREATE TABLE repository_distribution_targets (
			id TEXT PRIMARY KEY, distribution_id TEXT, target_ip TEXT, agent_id INTEGER,
			status TEXT, exit_code INTEGER, error_message TEXT, created_at TEXT)`,
	}
	for _, statement := range statements {
		if _, err := src.Exec(statement); err != nil {
			t.Fatalf("create legacy table: %v", err)
		}
	}
	if _, err := src.Exec(`INSERT INTO repository_packages VALUES (
		'pkg-1','uuid-repo','rev-1','demo','0','1.0','1','x86_64','demo-1.0-1.x86_64',
		'demo-1.0-1.x86_64.rpm', ?, ?, '', 'migration')`,
		relative, len(payload)); err != nil {
		t.Fatalf("insert package: %v", err)
	}
	if _, err := src.Exec(`INSERT INTO repository_revisions VALUES (
		'rev-1','uuid-repo',1,'READY','2026-01-01 00:00:00')`); err != nil {
		t.Fatalf("insert revision: %v", err)
	}
	if _, err := src.Exec(`INSERT INTO repository_distributions VALUES (
		'dist-1','uuid-repo',1,'rev-1','SUCCESS','admin','', '2026-01-01 00:00:00')`); err != nil {
		t.Fatalf("insert distribution: %v", err)
	}
	if _, err := src.Exec(`INSERT INTO repository_distribution_targets VALUES (
		'target-1','dist-1','10.0.0.7',7,'SUCCESS',0,'', '2026-01-01 00:00:00')`); err != nil {
		t.Fatalf("insert distribution target: %v", err)
	}

	repoMap := map[string]uint64{"uuid-repo": repo.ID}
	if err := migrateRepositoryContent(ctx, src, repoMap, mirrorRoot,
		conf.GlobalConfig.Repository.PublishRoot, true); err != nil {
		t.Fatalf("migrate repository content: %v", err)
	}

	var packages []*model.RepositoryPackage
	if err := gormDB.Where("repository_id = ?", repo.ID).Find(&packages).Error; err != nil {
		t.Fatalf("list packages: %v", err)
	}
	if len(packages) != 1 || packages[0].MetadataPath == "" || packages[0].Size != int64(len(payload)) {
		t.Fatalf("packages = %+v", packages)
	}
	if _, err := os.Stat(packages[0].MetadataPath); err != nil {
		t.Fatalf("metadata file: %v", err)
	}
	stored := filepath.Join(conf.GlobalConfig.Repository.PublishRoot, "repos", "5", "packages",
		filepath.FromSlash(packages[0].Location))
	if data, err := os.ReadFile(stored); err != nil || string(data) != string(payload) {
		t.Fatalf("stored payload = %q err %v", data, err)
	}
	var revisions []*model.RepositoryRevision
	if err := gormDB.Where("repository_id = ?", repo.ID).Find(&revisions).Error; err != nil || len(revisions) != 2 {
		t.Fatalf("revisions = %+v err %v", revisions, err)
	}
	publishedRevisionID := uint64(0)
	for _, revision := range revisions {
		if revision.Status == model.RevisionStatusPublished {
			publishedRevisionID = revision.ID
		}
	}
	if publishedRevisionID == 0 {
		t.Fatalf("published revision missing: %+v", revisions)
	}
	var distributions []*model.RepositoryDistribution
	if err := gormDB.Where("repository_id = ?", repo.ID).Find(&distributions).Error; err != nil {
		t.Fatalf("distributions: %v", err)
	}
	if len(distributions) != 2 {
		t.Fatalf("distributions = %+v", distributions)
	}
	statuses := map[string]bool{}
	for _, distribution := range distributions {
		if distribution.AgentID != agent.ID {
			t.Fatalf("distribution agent = %+v", distribution)
		}
		statuses[distribution.Status] = true
	}
	if !statuses[model.DistributionApplied] || !statuses[model.DistributionLegacy] {
		t.Fatalf("distribution statuses = %+v", distributions)
	}
}

func TestMigrateLegacyTasks(t *testing.T) {
	root := setupTarget(t)
	ctx := context.Background()
	gormDB := db.GetDB()
	admin := &model.User{Username: "admin", PasswordHash: "x", IsSuperAdmin: true,
		Status: model.UserStatusActive}
	_ = gormDB.Create(admin).Error
	project := &model.Project{Name: "demo", OwnerID: admin.ID}
	_ = gormDB.Create(project).Error
	agent := &model.Agent{ID: 9, AgentUUID: "agent-9", ProjectID: project.ID,
		Hostname: "node-9", IP: "10.0.0.9", Status: model.AgentStatusAllowed, AgentInstalled: true}
	if err := gormDB.Create(agent).Error; err != nil {
		t.Fatalf("create agent: %v", err)
	}

	taskPath := filepath.Join(root, "tasks.db")
	taskDB, err := sql.Open("sqlite", taskPath)
	if err != nil {
		t.Fatalf("open task db: %v", err)
	}
	defer taskDB.Close()
	statements := []string{
		`CREATE TABLE ops_tasks (
			task_id TEXT PRIMARY KEY, action TEXT, creator TEXT, status TEXT, deploy_status TEXT,
			total_targets INTEGER, timeout_seconds INTEGER, content_md5 TEXT,
			created_at TEXT, updated_at TEXT, cancelled_at TEXT)`,
		`CREATE TABLE task_targets (
			task_id TEXT, agent_id INTEGER, status TEXT, error_message TEXT, exit_code INTEGER,
			ack_result BLOB, result BLOB, ip TEXT, created_at TEXT, started_at TEXT,
			ended_at TEXT, ack_at TEXT)`,
		`CREATE TABLE content_blob (md5 TEXT PRIMARY KEY, body BLOB)`,
	}
	for _, statement := range statements {
		if _, err := taskDB.Exec(statement); err != nil {
			t.Fatalf("create task table: %v", err)
		}
	}
	if _, err := taskDB.Exec(`INSERT INTO content_blob VALUES ('m1', '{"reason":"legacy"}')`); err != nil {
		t.Fatalf("insert blob: %v", err)
	}
	if _, err := taskDB.Exec(`INSERT INTO ops_tasks VALUES (
		'task-abcdef123456','RESTART','admin','SUCCESS','SUCCESS',1,300,'m1',
		'2026-01-01 10:00:00','2026-01-01 10:05:00',NULL)`); err != nil {
		t.Fatalf("insert task: %v", err)
	}
	if _, err := taskDB.Exec(`INSERT INTO task_targets VALUES (
		'task-abcdef123456',9,'SUCCESS','',0,'{"restart":true}','{"restart":true}','10.0.0.9',
		'2026-01-01 10:00:00','2026-01-01 10:00:10','2026-01-01 10:00:20','2026-01-01 10:00:20')`); err != nil {
		t.Fatalf("insert target: %v", err)
	}

	if err := migrateLegacyTasks(ctx, taskPath); err != nil {
		t.Fatalf("migrate tasks: %v", err)
	}
	var task model.OpsTask
	if err := gormDB.Where("project_id = ?", project.ID).First(&task).Error; err != nil {
		t.Fatalf("load task: %v", err)
	}
	if task.Action != model.OpsActionRestart || task.Status != model.OpsTaskSuccess ||
		task.PayloadJSON != `{"reason":"legacy"}` || task.CreatorName != "admin" {
		t.Fatalf("task = %+v", task)
	}
	var targets []*model.OpsTaskTarget
	if err := gormDB.Where("task_id = ?", task.ID).Find(&targets).Error; err != nil {
		t.Fatalf("load targets: %v", err)
	}
	if len(targets) != 1 || targets[0].AgentID != agent.ID ||
		targets[0].Status != model.OpsTargetSuccess ||
		targets[0].ResultJSON != `{"restart":true}` {
		t.Fatalf("targets = %+v", targets)
	}

	// 重复执行不应产生重复任务。
	if err := migrateLegacyTasks(ctx, taskPath); err != nil {
		t.Fatalf("migrate tasks again: %v", err)
	}
	var count int64
	gormDB.Model(&model.OpsTask{}).Where("project_id = ?", project.ID).Count(&count)
	if count != 1 {
		t.Fatalf("task count after rerun = %d", count)
	}
}

func TestMigrateLegacyExtras(t *testing.T) {
	root := setupTarget(t)
	ctx := context.Background()
	gormDB := db.GetDB()
	project := &model.Project{Name: "extra", OwnerID: 0}
	if err := gormDB.Create(project).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	agent := &model.Agent{ID: 7, AgentUUID: "extra-agent", ProjectID: project.ID,
		Hostname: "node-7", IP: "10.0.0.7", Status: model.AgentStatusAllowed,
		RegisteredAt: time.Now().UTC(), LastSeenAt: time.Now().UTC()}
	_ = gormDB.Create(agent).Error
	repo := &model.Repository{ID: 5, ProjectID: project.ID, Name: "legacy-extra",
		PackageFormat: model.PackageFormatRPM, Arch: "x86_64", MirrorPath: "/legacy/extra",
		Status: model.RepositoryStatusEnabled}
	_ = gormDB.Create(repo).Error
	pkg := &model.RepositoryPackage{RepositoryID: 5, Name: "demo", Version: "1.0", Release: "1",
		Arch: "x86_64", ChecksumType: "sha256", Checksum: "checksum-1", Origin: "migration"}
	if err := gormDB.Create(pkg).Error; err != nil {
		t.Fatalf("create package: %v", err)
	}

	mirrorRoot := filepath.Join(root, "mirrors")
	keyPath := filepath.Join(mirrorRoot, "uuid-repo", "keys", "key.asc")
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o755); err != nil {
		t.Fatalf("mkdir key: %v", err)
	}
	if err := os.WriteFile(keyPath, []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----\nkey\n"), 0o644); err != nil {
		t.Fatalf("write key: %v", err)
	}

	srcPath := filepath.Join(root, "extras.db")
	src, err := sql.Open("sqlite", srcPath)
	if err != nil {
		t.Fatalf("open source: %v", err)
	}
	defer src.Close()
	statements := []string{
		`CREATE TABLE repository_gpg_keys (repository_id TEXT, key_id TEXT, fingerprint TEXT, public_key_path TEXT)`,
		`CREATE TABLE repository_sync_schedules (repository_id TEXT, cadence TEXT, status TEXT, next_run_at TEXT, last_run_at TEXT)`,
		`CREATE TABLE repository_storage_nodes (id TEXT, project_id INTEGER, name TEXT, description TEXT,
			control_base_url TEXT, status TEXT, enabled INTEGER)`,
		`CREATE TABLE repository_node_registration_allowlists (project_id INTEGER, tms_agent_id INTEGER,
			expected_hostname TEXT, expected_ip TEXT, status TEXT, expires_at TEXT)`,
		`CREATE TABLE repository_quarantine_items (repository_id TEXT, sha256 TEXT, reason_message TEXT,
			detected_nevra TEXT)`,
		`CREATE TABLE repository_tasks (id TEXT, repository_id TEXT, task_type TEXT, status TEXT,
			current_step TEXT, error_message TEXT, created_at TEXT, finished_at TEXT)`,
		`CREATE TABLE repository_task_targets (task_id TEXT, status TEXT)`,
		`CREATE TABLE metrics_description (plugin_name TEXT, group_name TEXT, group_ch_name TEXT,
			metrics_name TEXT, metrics_ch_name TEXT, unit TEXT, description TEXT)`,
		`CREATE TABLE metrics_tag_info (plugin_name TEXT, metrics_name TEXT, convert_unit TEXT,
			tags TEXT, default_tag TEXT, default_tag_value TEXT)`,
		`CREATE TABLE txsql (instance_id INTEGER, cluster_id INTEGER, operator TEXT, tms_id INTEGER,
			cmd_id INTEGER, task_log TEXT, task_param TEXT, push_type INTEGER, updated_at TEXT, end_time TEXT)`,
	}
	for _, statement := range statements {
		if _, err := src.Exec(statement); err != nil {
			t.Fatalf("create table: %v", err)
		}
	}
	inserts := []string{
		`INSERT INTO repository_gpg_keys VALUES ('uuid-repo','KEY1','fp-1','keys/key.asc')`,
		`INSERT INTO repository_sync_schedules VALUES ('uuid-repo','WEEKLY','ENABLED',
			'2026-01-01 00:00:00','2025-12-25 00:00:00')`,
		`INSERT INTO repository_storage_nodes VALUES ('node-1',1,'node-a','desc','http://10.0.0.8:19090',
			'HEALTHY',1)`,
		`INSERT INTO repository_node_registration_allowlists VALUES (1,7,'','10.0.0.7','ENABLED',
			'2027-01-01 00:00:00')`,
		`INSERT INTO repository_quarantine_items VALUES ('uuid-repo','checksum-1','bad signature','demo-1.0-1')`,
		`INSERT INTO repository_tasks VALUES ('task-1','uuid-repo','SYNC','SUCCESS','done','',
			'2026-01-01 00:00:00','2026-01-01 00:10:00')`,
		`INSERT INTO repository_task_targets VALUES ('task-1','SUCCESS')`,
		`INSERT INTO metrics_description VALUES ('os_monitor','cpu','CPU','cpu_usage','CPU 使用率','%','cpu desc')`,
		`INSERT INTO metrics_tag_info VALUES ('os_monitor','cpu_usage','%','host;core','host','a')`,
		`INSERT INTO txsql VALUES (7,0,'admin',100,1,'command output','{"path":"/tmp"}',0,
			'2026-01-01 10:00:00','2026-01-01 10:00:05')`,
	}
	for _, statement := range inserts {
		if _, err := src.Exec(statement); err != nil {
			t.Fatalf("insert fixture: %v", err)
		}
	}

	repoMap := map[string]uint64{"uuid-repo": 5}
	migrateLegacyExtras(ctx, src, repoMap, mirrorRoot)
	migrateMetricsMeta(ctx, src)
	migrateSysdiagnoseHistory(ctx, src)

	var key model.RepositoryGPGKey
	if err := gormDB.Where("repository_id = ?", 5).First(&key).Error; err != nil ||
		!strings.Contains(key.PublicKey, "PGP PUBLIC KEY") {
		t.Fatalf("gpg key = %+v err %v", key, err)
	}
	var schedule model.RepositorySyncSchedule
	if err := gormDB.Where("repository_id = ?", 5).First(&schedule).Error; err != nil ||
		schedule.IntervalSec != 7*86400 || !schedule.Enabled {
		t.Fatalf("schedule = %+v err %v", schedule, err)
	}
	var node model.RepositoryStorageNode
	if err := gormDB.Where("name = ?", "node-a").First(&node).Error; err != nil ||
		node.BaseURL != "http://10.0.0.8:19090" || node.Status != "legacy" {
		t.Fatalf("storage node = %+v err %v", node, err)
	}
	var allow model.RepositoryRegistrationAllowlist
	if err := gormDB.Where("project_id = ?", project.ID).First(&allow).Error; err != nil ||
		allow.Pattern != "10.0.0.7" {
		t.Fatalf("allowlist = %+v err %v", allow, err)
	}
	var quarantined model.RepositoryPackage
	if err := gormDB.First(&quarantined, pkg.ID).Error; err != nil || !quarantined.Quarantined {
		t.Fatalf("package quarantine = %+v err %v", quarantined, err)
	}
	var task model.RepositoryTask
	if err := gormDB.Where("repository_id = ?", 5).First(&task).Error; err != nil ||
		task.Status != model.TaskStatusSuccess || task.Total != 1 || task.Succeeded != 1 {
		t.Fatalf("repo task = %+v err %v", task, err)
	}
	var description model.MetricDescription
	if err := gormDB.Where("metrics_name = ?", "cpu_usage").First(&description).Error; err != nil ||
		description.MetricsChName != "CPU 使用率" {
		t.Fatalf("metric meta = %+v err %v", description, err)
	}
	var tagMeta model.MetricTagInfo
	if err := gormDB.Where("metrics_name = ?", "cpu_usage").First(&tagMeta).Error; err != nil ||
		tagMeta.Tags != "host;core" {
		t.Fatalf("metric tag meta = %+v err %v", tagMeta, err)
	}
	var action model.CommandAction
	if err := gormDB.Where("agent_id = ?", agent.ID).First(&action).Error; err != nil ||
		action.Status != model.CommandActionSuccess || action.Output != "command output" {
		t.Fatalf("command action = %+v err %v", action, err)
	}
}

// TestMySQLLegacySourceReads 验证迁移 SQL 在真实 MySQL 方言下可执行，
// 覆盖 datetime 扫描、information_schema 表探测与仓库配置迁移。
func TestMySQLLegacySourceReads(t *testing.T) {
	host := os.Getenv("MYSQL_TEST_HOST")
	if host == "" {
		t.Skip("MYSQL_TEST_HOST is not set")
	}
	port := os.Getenv("MYSQL_TEST_PORT")
	if port == "" {
		port = "3306"
	}
	user := os.Getenv("MYSQL_TEST_USER")
	if user == "" {
		user = "root"
	}
	password := os.Getenv("MYSQL_TEST_PASSWORD")
	if password == "" {
		password = "manage"
	}
	database := "manage_migrate_e2e"
	rootDSN := fmt.Sprintf("%s:%s@tcp(%s:%s)/", user, password, host, port)
	admin, err := sql.Open("mysql", rootDSN)
	if err != nil {
		t.Fatalf("open mysql: %v", err)
	}
	defer admin.Close()
	if _, err := admin.Exec("DROP DATABASE IF EXISTS " + database); err != nil {
		t.Fatalf("drop database: %v", err)
	}
	if _, err := admin.Exec("CREATE DATABASE " + database + " CHARACTER SET utf8mb4"); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP DATABASE IF EXISTS " + database) })
	src, err := sql.Open("mysql", rootDSN+database+"?parseTime=true&charset=utf8mb4")
	if err != nil {
		t.Fatalf("open source: %v", err)
	}
	defer src.Close()

	ddl := []string{
		`CREATE TABLE users (id BIGINT PRIMARY KEY, login_name VARCHAR(64), full_name VARCHAR(128))`,
		`CREATE TABLE login_users (user_id BIGINT, email VARCHAR(255), password VARCHAR(255), salt VARCHAR(255))`,
		`CREATE TABLE projects (id BIGINT PRIMARY KEY, name VARCHAR(128), en_name VARCHAR(128),
			creator VARCHAR(128), organization VARCHAR(128))`,
		`CREATE TABLE instances (id BIGINT PRIMARY KEY, uuid VARCHAR(64), ip VARCHAR(64),
			internal_ip TEXT, agent INT, agent_version VARCHAR(64), last_monitor_at DATETIME(3),
			hostname VARCHAR(128), asset_id VARCHAR(128), os_name VARCHAR(128),
			os_name_version VARCHAR(128), os_kernel VARCHAR(128), machine_type INT,
			machine_sub_type VARCHAR(64), biz_desc TEXT, maintainer VARCHAR(128), maintainer_bak TEXT)`,
		`CREATE TABLE software_repositories (id CHAR(36) PRIMARY KEY, project_id BIGINT, name VARCHAR(128),
			description VARCHAR(512), architecture VARCHAR(32), upstream_url VARCHAR(1024),
			enabled TINYINT, status VARCHAR(32), created_at DATETIME(3))`,
		`CREATE TABLE repository_gpg_keys (repository_id CHAR(36), key_id VARCHAR(32),
			fingerprint VARCHAR(64), public_key_path VARCHAR(512))`,
		`CREATE TABLE repository_sync_schedules (repository_id CHAR(36), cadence VARCHAR(16),
			status VARCHAR(32), next_run_at DATETIME(3), last_run_at DATETIME(3))`,
		`CREATE TABLE repository_tasks (id CHAR(36) PRIMARY KEY, repository_id CHAR(36),
			task_type VARCHAR(32), status VARCHAR(32), current_step VARCHAR(128),
			error_message VARCHAR(2048), created_at DATETIME(3), finished_at DATETIME(3))`,
		`CREATE TABLE repository_task_targets (task_id CHAR(36), status VARCHAR(32))`,
		`CREATE TABLE txsql (instance_id BIGINT, cluster_id BIGINT, operator VARCHAR(256), tms_id BIGINT,
			cmd_id BIGINT, task_log TEXT, task_param JSON, push_type INT,
			updated_at DATETIME(3), end_time DATETIME(3))`,
	}
	for _, statement := range ddl {
		if _, err := src.Exec(statement); err != nil {
			t.Fatalf("ddl: %v", err)
		}
	}
	rows := []string{
		`INSERT INTO users VALUES (7,'admin','Admin')`,
		`INSERT INTO login_users VALUES (7,'admin@example.com','$2a$hash','salt')`,
		`INSERT INTO projects VALUES (3,'demo','org','admin','org')`,
		`INSERT INTO instances VALUES (7,'uuid-7','10.0.0.7','10.0.0.7,10.1.0.7',2,'1.0',
			'2026-01-01 00:00:00','node-7','asset-7','OpenCloudOS','9','6.6.1',1,'physical',
			'biz desc','admin','')`,
		`INSERT INTO software_repositories VALUES ('uuid-repo',3,'repo','desc','x86_64',
			'https://mirror.example/os','1','ENABLED','2026-01-01 00:00:00')`,
		`INSERT INTO repository_gpg_keys VALUES ('uuid-repo','KEY1','fp-1','keys/key.asc')`,
		`INSERT INTO repository_sync_schedules VALUES ('uuid-repo','DAILY','ENABLED',
			'2026-01-02 00:00:00','2026-01-01 00:00:00')`,
		`INSERT INTO repository_tasks VALUES ('task-1','uuid-repo','SYNC','SUCCESS','done','',
			'2026-01-01 00:00:00','2026-01-01 00:10:00')`,
		`INSERT INTO repository_task_targets VALUES ('task-1','SUCCESS')`,
		`INSERT INTO txsql VALUES (7,0,'admin',9,2,'ok','{"a":1}',0,
			'2026-01-01 00:00:00','2026-01-01 00:00:05')`,
	}
	for _, statement := range rows {
		if _, err := src.Exec(statement); err != nil {
			t.Fatalf("fixture: %v", err)
		}
	}

	users, err := readUsers(context.Background(), src)
	if err != nil || len(users) != 1 || users[0].Email != "admin@example.com" {
		t.Fatalf("readUsers = %+v err %v", users, err)
	}
	instances, err := readInstances(context.Background(), src)
	if err != nil || len(instances) != 1 || instances[0].InternalIP != "10.0.0.7,10.1.0.7" {
		t.Fatalf("readInstances = %+v err %v", instances, err)
	}
	repos, err := readRepositories(context.Background(), src)
	if err != nil || len(repos) != 1 || repos[0].Name != "repo" {
		t.Fatalf("readRepositories = %+v err %v", repos, err)
	}

	root := setupTarget(t)
	mirrorRoot := filepath.Join(root, "mirrors")
	keyPath := filepath.Join(mirrorRoot, "uuid-repo", "keys", "key.asc")
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o755); err != nil {
		t.Fatalf("mkdir key: %v", err)
	}
	_ = os.WriteFile(keyPath, []byte("key-material"), 0o644)
	migrateLegacyExtras(context.Background(), src, map[string]uint64{"uuid-repo": 5}, mirrorRoot)
	var keyCount, scheduleCount, taskCount int64
	gormDB := db.GetDB()
	gormDB.Model(&model.RepositoryGPGKey{}).Count(&keyCount)
	gormDB.Model(&model.RepositorySyncSchedule{}).Count(&scheduleCount)
	gormDB.Model(&model.RepositoryTask{}).Count(&taskCount)
	if keyCount != 1 || scheduleCount != 1 || taskCount != 1 {
		t.Fatalf("extras counts: gpg=%d schedule=%d task=%d", keyCount, scheduleCount, taskCount)
	}
}

func TestEnrichedRPMMetadata(t *testing.T) {
	path := os.Getenv("RPMKEYS_TEST_SIGNED_RPM")
	if path == "" {
		t.Skip("RPMKEYS_TEST_SIGNED_RPM is not set")
	}
	metaPath := filepath.Join(t.TempDir(), "primary.xml")
	if err := writeLegacyRPMMetadataFromFile(metaPath,
		legacyPackage{Name: "manage-e2e", Version: "1.0", Release: "1", Arch: "noarch"},
		"manage-e2e-1.0-1.noarch.rpm", "checksum", 1, path); err != nil {
		t.Fatalf("write metadata: %v", err)
	}
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("read metadata: %v", err)
	}
	text := string(raw)
	for _, want := range []string{"<package type=\"rpm\">", "manage-e2e", "<rpm:license>MIT</rpm:license>",
		"<rpm:provides>", "<rpm:requires>", "<rpm:header-range"} {
		if !strings.Contains(text, want) {
			t.Fatalf("metadata missing %q:\n%s", want, text)
		}
	}
}
