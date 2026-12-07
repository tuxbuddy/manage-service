// Command migrate-legacy 把旧 旧系统 的 MySQL 核心数据迁移到 manage-service。
//
// 覆盖：用户/登录密码（保留旧 SHA-512 兼容哈希，首次登录自动升级 bcrypt）、
// 项目/成员/超级管理员、集群、实例资产、软件仓库与上游 URL；
// 可选：仓库包体与分发目标（-mirror-root）、旧 task-manager 任务历史（-task-db）。
// 不迁移：审计日志（尽力）、指标（可选 ClickHouse）、旧 AI 会话。
//
// 用法：
//
//	MYSQL_DSN='user:pass@tcp(127.0.0.1:3306)/footstone?parseTime=true&charset=utf8mb4' \
//	DB_DRIVER=sqlite DB_NAME=./data/app.db \
//	go run ./cmd/migrate-legacy -dry-run \
//	  -mirror-root ~/.local/share/旧系统/repository-mirrors \
//	  -task-db /var/lib/task-manager/tasks.db
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "github.com/glebarez/sqlite"
	_ "github.com/go-sql-driver/mysql"
	"gorm.io/gorm/clause"

	repositorysvc "github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type sourceUser struct {
	ID           int64
	LoginName    string
	FullName     string
	Email        string
	Password     string
	Salt         string
	IsSuperAdmin bool
}

type sourceProject struct {
	ID          int64
	Name        string
	EnName      string
	Creator     string
	Description string
}

func main() {
	dsn := flag.String("source", os.Getenv("MYSQL_DSN"),
		"旧 footstone MySQL DSN，例如 user:pass@tcp(127.0.0.1:3306)/footstone?parseTime=true")
	dryRun := flag.Bool("dry-run", false, "只统计源数据，不写目标库")
	chSource := flag.String("clickhouse-source", os.Getenv("CLICKHOUSE_SOURCE_URL"), "旧 ClickHouse HTTP URL（msg_etl.os_monitor）")
	chTarget := flag.String("clickhouse-target", os.Getenv("CLICKHOUSE_TARGET_URL"), "新 ClickHouse HTTP URL（写入 manage_metrics）")
	chLimit := flag.Int("clickhouse-limit", 100000, "最多迁移多少条旧指标")
	mirrorRoot := flag.String("mirror-root", os.Getenv("LEGACY_MIRROR_ROOT"),
		"旧仓库镜像根目录（<root>/<repo_uuid>/<relative_path>）；配置后复制包体并生成可发布元数据")
	publish := flag.Bool("publish", true, "迁移包体后自动 publish，生成新 revision 供节点分发")
	taskDB := flag.String("task-db", os.Getenv("LEGACY_TASK_DB"),
		"旧 task-manager SQLite 路径（迁移 ops_tasks/task_targets 历史）")
	flag.Parse()
	if strings.TrimSpace(*dsn) == "" {
		log.Fatal("missing -source or MYSQL_DSN")
	}
	src, err := sql.Open("mysql", *dsn)
	if err != nil {
		log.Fatalf("open source: %v", err)
	}
	defer src.Close()
	ctx := context.Background()
	if err := src.PingContext(ctx); err != nil {
		log.Fatalf("ping source: %v", err)
	}

	users, err := readUsers(ctx, src)
	if err != nil {
		log.Fatalf("read users: %v", err)
	}
	projects, err := readProjects(ctx, src)
	if err != nil {
		log.Fatalf("read projects: %v", err)
	}
	roles, err := readRoles(ctx, src)
	if err != nil {
		log.Fatalf("read roles: %v", err)
	}
	clusters, err := readClusters(ctx, src)
	if err != nil {
		log.Fatalf("read clusters: %v", err)
	}
	instances, err := readInstances(ctx, src)
	if err != nil {
		log.Fatalf("read instances: %v", err)
	}
	mappings, err := readMappings(ctx, src)
	if err != nil {
		log.Fatalf("read mappings: %v", err)
	}
	repos, err := readRepositories(ctx, src)
	if err != nil {
		log.Fatalf("read repositories: %v", err)
	}

	log.Printf("source: users=%d projects=%d roles=%d clusters=%d instances=%d mappings=%d repos=%d",
		len(users), len(projects), len(roles), len(clusters), len(instances), len(mappings), len(repos))
	if strings.TrimSpace(*mirrorRoot) != "" && srcHasTable(ctx, src, "repository_packages") {
		packages, err := readLegacyPackages(ctx, src)
		if err != nil {
			log.Fatalf("read repository packages: %v", err)
		}
		distributions, err := readLegacyDistributions(ctx, src)
		if err != nil {
			log.Fatalf("read repository distributions: %v", err)
		}
		log.Printf("source repositories: packages=%d distributions=%d", len(packages), len(distributions))
	}
	if strings.TrimSpace(*taskDB) != "" {
		tasks, targets, _, err := readLegacyTasks(*taskDB)
		if err != nil {
			log.Fatalf("read legacy tasks: %v", err)
		}
		log.Printf("source tasks: tasks=%d targets=%d", len(tasks), len(targets))
	}
	if *dryRun {
		return
	}

	cfg, err := conf.Load()
	if err != nil {
		log.Fatalf("load target config: %v", err)
	}
	conf.GlobalConfig = cfg
	if err := db.Init(&cfg.Database); err != nil {
		log.Fatalf("init target db: %v", err)
	}
	if err := db.AutoMigrate(); err != nil {
		log.Fatalf("migrate target schema: %v", err)
	}

	superUsers := map[int64]bool{}
	for _, role := range roles {
		if strings.EqualFold(role.RoleID, "global") {
			superUsers[role.UserID] = true
		}
	}
	userMap, err := migrateUsers(ctx, users, superUsers)
	if err != nil {
		log.Fatalf("migrate users: %v", err)
	}
	projectMap, err := migrateProjects(ctx, projects, userMap)
	if err != nil {
		log.Fatalf("migrate projects: %v", err)
	}
	if err := migrateRoles(ctx, roles, userMap, projectMap); err != nil {
		log.Fatalf("migrate roles: %v", err)
	}
	clusterMap, err := migrateClusters(ctx, clusters, projectMap)
	if err != nil {
		log.Fatalf("migrate clusters: %v", err)
	}
	if err := migrateInstances(ctx, instances, mappings, projectMap, clusterMap); err != nil {
		log.Fatalf("migrate instances: %v", err)
	}
	repoMap, err := migrateRepositories(ctx, repos, projectMap)
	if err != nil {
		log.Fatalf("migrate repositories: %v", err)
	}
	if strings.TrimSpace(*mirrorRoot) != "" && srcHasTable(ctx, src, "repository_packages") {
		if err := migrateRepositoryContent(ctx, src, repoMap, *mirrorRoot,
			cfg.Repository.PublishRoot, *publish); err != nil {
			log.Printf("migrate repository content skipped: %v", err)
		}
	}
	migrateLegacyExtras(ctx, src, repoMap, *mirrorRoot)
	migrateMetricsMeta(ctx, src)
	migrateSysdiagnoseHistory(ctx, src)
	if strings.TrimSpace(*taskDB) != "" {
		if err := migrateLegacyTasks(ctx, *taskDB); err != nil {
			log.Printf("migrate legacy tasks skipped: %v", err)
		}
	}
	if err := migrateAuditLogs(ctx, src); err != nil {
		log.Printf("migrate audit logs skipped: %v", err)
	}
	if err := migrateFavorites(ctx, src); err != nil {
		log.Printf("migrate favorites skipped: %v", err)
	}
	if err := migrateOrganization(ctx, src); err != nil {
		log.Printf("migrate organization skipped: %v", err)
	}
	if err := migrateRepositoryProfiles(ctx, src); err != nil {
		log.Printf("migrate repository profiles skipped: %v", err)
	}
	if *chSource != "" && *chTarget != "" {
		if err := migrateMetrics(ctx, *chSource, *chTarget, *chLimit); err != nil {
			log.Printf("migrate metrics skipped: %v", err)
		}
	}
	log.Printf("migration finished: users=%d projects=%d clusters=%d instances=%d repos=%d",
		len(userMap), len(projectMap), len(clusterMap), len(instances), len(repoMap))
}

func readUsers(ctx context.Context, src *sql.DB) ([]sourceUser, error) {
	rows, err := src.QueryContext(ctx, `SELECT u.id, u.login_name, COALESCE(u.full_name,''),
		COALESCE(l.email,''), COALESCE(l.password,''), COALESCE(l.salt,'')
		FROM users u LEFT JOIN login_users l ON l.user_id = u.id ORDER BY u.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sourceUser
	for rows.Next() {
		var item sourceUser
		if err := rows.Scan(&item.ID, &item.LoginName, &item.FullName, &item.Email, &item.Password, &item.Salt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

type sourceRole struct {
	UserID   int64
	ModuleID string
	RoleID   string
	RoleName string
}

func readRoles(ctx context.Context, src *sql.DB) ([]sourceRole, error) {
	rows, err := src.QueryContext(ctx, `SELECT user_id, COALESCE(module_id,''), COALESCE(role_id,''), COALESCE(role_name,'') FROM user_roles`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sourceRole
	for rows.Next() {
		var item sourceRole
		if err := rows.Scan(&item.UserID, &item.ModuleID, &item.RoleID, &item.RoleName); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func readProjects(ctx context.Context, src *sql.DB) ([]sourceProject, error) {
	rows, err := src.QueryContext(ctx, `SELECT id, name, COALESCE(en_name,''), COALESCE(creator,''),
		COALESCE(organization,'') FROM projects ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sourceProject
	for rows.Next() {
		var item sourceProject
		if err := rows.Scan(&item.ID, &item.Name, &item.EnName, &item.Creator, &item.Description); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

type sourceCluster struct {
	ID        int64
	ProjectID int64
	Name      string
	Desc      string
}

func readClusters(ctx context.Context, src *sql.DB) ([]sourceCluster, error) {
	rows, err := src.QueryContext(ctx, `SELECT id, project_id, name, COALESCE(`+"`desc`"+`,'') FROM clusters ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sourceCluster
	for rows.Next() {
		var item sourceCluster
		if err := rows.Scan(&item.ID, &item.ProjectID, &item.Name, &item.Desc); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

type sourceInstance struct {
	ID             int64
	UUID           string
	IP             string
	InternalIP     string
	Agent          int
	AgentVersion   string
	LastMonitor    sql.NullTime
	Hostname       string
	AssetID        string
	OSName         string
	OSNameVersion  string
	OSKernel       string
	MachineType    int
	MachineSubType string
	BizDesc        string
	Maintainer     string
	MaintainerBk   string
}

func readInstances(ctx context.Context, src *sql.DB) ([]sourceInstance, error) {
	rows, err := src.QueryContext(ctx, `SELECT id, COALESCE(uuid,''), COALESCE(ip,''),
		COALESCE(internal_ip,''), COALESCE(agent,1), COALESCE(agent_version,''), last_monitor_at,
		COALESCE(hostname,''), COALESCE(asset_id,''), COALESCE(os_name,''),
		COALESCE(os_name_version,''), COALESCE(os_kernel,''), COALESCE(machine_type,0),
		COALESCE(machine_sub_type,''), COALESCE(biz_desc,''), COALESCE(maintainer,''),
		COALESCE(maintainer_bak,'')
		FROM instances ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sourceInstance
	for rows.Next() {
		var item sourceInstance
		if err := rows.Scan(&item.ID, &item.UUID, &item.IP, &item.InternalIP, &item.Agent,
			&item.AgentVersion, &item.LastMonitor, &item.Hostname, &item.AssetID, &item.OSName,
			&item.OSNameVersion, &item.OSKernel, &item.MachineType, &item.MachineSubType,
			&item.BizDesc, &item.Maintainer, &item.MaintainerBk); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

type sourceMapping struct {
	InstanceID int64
	ProjectID  int64
	ClusterID  int64
}

func readMappings(ctx context.Context, src *sql.DB) ([]sourceMapping, error) {
	rows, err := src.QueryContext(ctx, `SELECT instance_id, project_id, cluster_id
		FROM cluster_instance_mappings WHERE instance_id IS NOT NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sourceMapping
	for rows.Next() {
		var item sourceMapping
		if err := rows.Scan(&item.InstanceID, &item.ProjectID, &item.ClusterID); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

type sourceRepo struct {
	ID          string
	ProjectID   int64
	Name        string
	Description string
	Arch        string
	UpstreamURL string
	Enabled     int
	Status      string
}

func readRepositories(ctx context.Context, src *sql.DB) ([]sourceRepo, error) {
	rows, err := src.QueryContext(ctx, `SELECT id, project_id, name, COALESCE(description,''),
		COALESCE(architecture,'x86_64'), COALESCE(upstream_url,''), COALESCE(enabled,1), COALESCE(status,'')
		FROM software_repositories ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sourceRepo
	for rows.Next() {
		var item sourceRepo
		if err := rows.Scan(&item.ID, &item.ProjectID, &item.Name, &item.Description, &item.Arch,
			&item.UpstreamURL, &item.Enabled, &item.Status); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func migrateUsers(ctx context.Context, users []sourceUser, superUsers map[int64]bool) (map[int64]uint64, error) {
	gormDB := db.GetDB()
	out := make(map[int64]uint64, len(users))
	for _, item := range users {
		password := item.Password
		if password != "" && !strings.HasPrefix(password, "$2") && !strings.HasPrefix(password, "sha512:") {
			password = "sha512:" + item.Salt + ":" + password
		}
		user := &model.User{
			ID:           uint64(item.ID),
			Username:     item.LoginName,
			PasswordHash: password,
			Email:        item.Email,
			DisplayName:  item.FullName,
			IsSuperAdmin: superUsers[item.ID],
			Status:       model.UserStatusActive,
			CreatedAt:    time.Now().UTC(),
			UpdatedAt:    time.Now().UTC(),
		}
		if password == "" {
			user.Status = model.UserStatusDisabled
		}
		if err := gormDB.WithContext(ctx).Create(user).Error; err != nil {
			var existing model.User
			if err := gormDB.WithContext(ctx).Where("username = ?", item.LoginName).First(&existing).Error; err != nil {
				return nil, fmt.Errorf("create user %s: %w", item.LoginName, err)
			}
			updates := map[string]any{"is_super_admin": superUsers[item.ID], "display_name": item.FullName, "email": item.Email}
			_ = gormDB.WithContext(ctx).Model(&existing).Updates(updates).Error
			out[item.ID] = existing.ID
			continue
		}
		out[item.ID] = user.ID
	}
	return out, nil
}

func migrateProjects(ctx context.Context, projects []sourceProject, userMap map[int64]uint64) (map[int64]uint64, error) {
	gormDB := db.GetDB()
	out := make(map[int64]uint64, len(projects))
	for _, item := range projects {
		ownerID := uint64(0)
		for _, newID := range userMap {
			var user model.User
			if err := gormDB.WithContext(ctx).Where("id = ?", newID).First(&user).Error; err == nil &&
				user.Username == item.Creator {
				ownerID = newID
				break
			}
		}
		project := &model.Project{
			ID: uint64(item.ID), Name: item.Name, EnName: item.EnName,
			Description: item.Description, OwnerID: ownerID, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		if err := gormDB.WithContext(ctx).Create(project).Error; err != nil {
			var existing model.Project
			if err := gormDB.WithContext(ctx).Where("name = ?", item.Name).First(&existing).Error; err != nil {
				return nil, fmt.Errorf("create project %s: %w", item.Name, err)
			}
			out[item.ID] = existing.ID
			if ownerID > 0 {
				_ = gormDB.WithContext(ctx).Create(&model.ProjectMember{
					ProjectID: existing.ID, UserID: ownerID, Role: model.ProjectRoleAdmin,
				}).Error
			}
			continue
		}
		out[item.ID] = project.ID
		if ownerID > 0 {
			_ = gormDB.WithContext(ctx).Create(&model.ProjectMember{
				ProjectID: project.ID, UserID: ownerID, Role: model.ProjectRoleAdmin,
			}).Error
		}
	}
	return out, nil
}

func migrateRoles(ctx context.Context, roles []sourceRole, userMap, projectMap map[int64]uint64) error {
	gormDB := db.GetDB()
	for _, role := range roles {
		if strings.EqualFold(role.RoleID, "global") {
			continue
		}
		projectID, err := strconv.ParseInt(strings.TrimSpace(role.ModuleID), 10, 64)
		if err != nil || projectID <= 0 {
			continue
		}
		newProject, ok := projectMap[projectID]
		if !ok {
			continue
		}
		newUser, ok := userMap[role.UserID]
		if !ok {
			continue
		}
		roleName := strings.ToLower(role.RoleName)
		memberRole := model.ProjectRoleMember
		if strings.Contains(roleName, "管理") || strings.Contains(strings.ToLower(role.RoleID), "admin") {
			memberRole = model.ProjectRoleAdmin
		}
		if err := gormDB.WithContext(ctx).Where("project_id = ? AND user_id = ?", newProject, newUser).
			Assign("role", memberRole).
			FirstOrCreate(&model.ProjectMember{ProjectID: newProject, UserID: newUser, Role: memberRole}).Error; err != nil {
			return err
		}
	}
	return nil
}

func migrateClusters(ctx context.Context, clusters []sourceCluster, projectMap map[int64]uint64) (map[int64]uint64, error) {
	gormDB := db.GetDB()
	out := make(map[int64]uint64, len(clusters))
	for _, item := range clusters {
		newProject, ok := projectMap[item.ProjectID]
		if !ok {
			continue
		}
		cluster := &model.Cluster{ID: uint64(item.ID), ProjectID: newProject, Name: item.Name,
			Description: item.Desc, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
		if err := gormDB.WithContext(ctx).Create(cluster).Error; err != nil {
			var existing model.Cluster
			if err := gormDB.WithContext(ctx).Where("project_id = ? AND name = ?", newProject, item.Name).
				First(&existing).Error; err != nil {
				continue
			}
			out[item.ID] = existing.ID
			continue
		}
		out[item.ID] = cluster.ID
	}
	return out, nil
}

func migrateInstances(ctx context.Context, instances []sourceInstance, mappings []sourceMapping,
	projectMap, clusterMap map[int64]uint64,
) error {
	gormDB := db.GetDB()
	mappingByInstance := map[int64]sourceMapping{}
	for _, item := range mappings {
		if _, ok := mappingByInstance[item.InstanceID]; !ok {
			mappingByInstance[item.InstanceID] = item
		}
	}
	for _, item := range instances {
		projectID, clusterID := uint64(0), uint64(0)
		if mapping, ok := mappingByInstance[item.ID]; ok {
			projectID = projectMap[mapping.ProjectID]
			clusterID = clusterMap[mapping.ClusterID]
		}
		lastSeen := time.Now().UTC()
		if item.LastMonitor.Valid {
			lastSeen = item.LastMonitor.Time
		}
		agentUUID := strings.TrimSpace(item.UUID)
		if agentUUID == "" {
			agentUUID = fmt.Sprintf("legacy-%d", item.ID)
		}
		subType := "unknown"
		switch item.MachineType {
		case 1:
			subType = "physical"
		case 2:
			subType = "virtual"
		case 3:
			subType = "container"
		}
		if raw := strings.TrimSpace(item.MachineSubType); raw != "" && raw != "-" {
			subType = raw
		}
		agent := &model.Agent{
			ID: uint64(item.ID), AgentUUID: agentUUID, ProjectID: projectID, ClusterID: clusterID,
			AssetID: item.AssetID, Hostname: item.Hostname, IP: item.IP, MAC: "",
			OSName: item.OSName, OSVersionID: truncateValue(item.OSNameVersion, 32),
			OSKernel: item.OSKernel, ServerSubType: truncateValue(subType, 32),
			AgentInstalled: item.Agent == 2, Maintainer: item.Maintainer, MaintainerBak: item.MaintainerBk,
			Description: item.BizDesc, AgentVersion: item.AgentVersion, Status: model.AgentStatusAllowed,
			RegisteredAt: lastSeen, LastSeenAt: lastSeen, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		if err := gormDB.WithContext(ctx).Create(agent).Error; err != nil {
			agent.ID = 0
			agent.AgentUUID = fmt.Sprintf("legacy-%d", item.ID)
			if err := gormDB.WithContext(ctx).Create(agent).Error; err != nil {
				log.Printf("skip instance %d: %v", item.ID, err)
				continue
			}
		}
		migrateInstanceIPs(ctx, agent.ID, item.IP, item.InternalIP)
	}
	return nil
}

// migrateInstanceIPs 把旧 instances.internal_ip（逗号分隔）写入 IP 映射，
// 主 IP 保留 is_primary=false 的附加映射，避免与 Agent.IP 重复展示。
func migrateInstanceIPs(ctx context.Context, agentID uint64, primary, internal string) {
	gormDB := db.GetDB()
	seen := map[string]bool{}
	if primary = strings.TrimSpace(primary); primary != "" {
		seen[primary] = true
	}
	for _, raw := range strings.Split(internal, ",") {
		ip := strings.TrimSpace(raw)
		if ip == "" || seen[ip] {
			continue
		}
		seen[ip] = true
		_ = gormDB.WithContext(ctx).Where("agent_id = ? AND ip = ?", agentID, ip).
			FirstOrCreate(&model.InstanceIPMapping{
				AgentID: agentID, IP: ip, IsPrimary: false, CreatedAt: time.Now().UTC(),
			}).Error
	}
}

func truncateValue(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}

func migrateRepositories(ctx context.Context, repos []sourceRepo,
	projectMap map[int64]uint64,
) (map[string]uint64, error) {
	gormDB := db.GetDB()
	out := make(map[string]uint64, len(repos))
	for _, item := range repos {
		newProject, ok := projectMap[item.ProjectID]
		if !ok {
			continue
		}
		status := model.RepositoryStatusEnabled
		if item.Enabled != 1 || strings.EqualFold(item.Status, "DISABLED") {
			status = model.RepositoryStatusDisabled
		}
		mirrorPath := "/legacy/" + item.ID
		repo := &model.Repository{
			ProjectID: newProject, Name: item.Name, PackageFormat: model.PackageFormatRPM,
			Arch: item.Arch, MirrorPath: mirrorPath, Description: item.Description,
			Status: status, AllowUpload: true,
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		if err := gormDB.WithContext(ctx).Create(repo).Error; err != nil {
			// 重复执行或 mirror_path 冲突时复用已迁移的仓库，保证幂等。
			var existing model.Repository
			if findErr := gormDB.WithContext(ctx).
				Where("project_id = ? AND mirror_path = ?", newProject, mirrorPath).
				First(&existing).Error; findErr != nil {
				log.Printf("skip repository %s: %v", item.Name, err)
				continue
			}
			out[item.ID] = existing.ID
			continue
		}
		out[item.ID] = repo.ID
		if strings.TrimSpace(item.UpstreamURL) != "" {
			_ = gormDB.WithContext(ctx).Create(&model.UpstreamSource{
				RepositoryID: repo.ID, Name: "legacy-upstream", URL: item.UpstreamURL,
				PackageFormat: model.PackageFormatRPM, Arch: item.Arch, Enabled: true,
				CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
			}).Error
		}
	}
	return out, nil
}

type legacyPackage struct {
	ID           string
	RepositoryID string
	RevisionID   string
	Name         string
	Epoch        string
	Version      string
	Release      string
	Arch         string
	NEVRA        string
	FileName     string
	RelativePath string
	Size         int64
	SHA256       string
	Source       string
}

func readLegacyPackages(ctx context.Context, src *sql.DB) ([]legacyPackage, error) {
	rows, err := src.QueryContext(ctx, `SELECT id, repository_id, COALESCE(revision_id,''), name,
		COALESCE(epoch,'0'), version, package_release, architecture, COALESCE(nevra,''),
		COALESCE(file_name,''), relative_path, size_bytes, COALESCE(sha256,''), COALESCE(package_source,'')
		FROM repository_packages ORDER BY repository_id, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []legacyPackage
	for rows.Next() {
		var item legacyPackage
		if err := rows.Scan(&item.ID, &item.RepositoryID, &item.RevisionID, &item.Name, &item.Epoch,
			&item.Version, &item.Release, &item.Arch, &item.NEVRA, &item.FileName, &item.RelativePath,
			&item.Size, &item.SHA256, &item.Source); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

type legacyDistributionTarget struct {
	DistributionID string
	TargetIP       string
	AgentID        uint64
	Status         string
	ExitCode       int
	ErrorMessage   string
	CreatedAt      int64
}

type legacyDistribution struct {
	ID           string
	RepositoryID string
	RevisionID   string
	Status       string
	RequestedBy  string
	Error        string
	CreatedAt    int64
	Targets      []legacyDistributionTarget
}

func readLegacyDistributions(ctx context.Context, src *sql.DB) ([]legacyDistribution, error) {
	if !srcHasTable(ctx, src, "repository_distributions") {
		return nil, nil
	}
	rows, err := src.QueryContext(ctx, `SELECT id, repository_id, COALESCE(revision_id,''), status,
		COALESCE(requested_by,''), COALESCE(error_message,''), created_at
		FROM repository_distributions ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []legacyDistribution
	index := map[string]int{}
	for rows.Next() {
		var item legacyDistribution
		var createdAt any
		if err := rows.Scan(&item.ID, &item.RepositoryID, &item.RevisionID, &item.Status,
			&item.RequestedBy, &item.Error, &createdAt); err != nil {
			return nil, err
		}
		item.CreatedAt = legacyUnix(createdAt)
		index[item.ID] = len(out)
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !srcHasTable(ctx, src, "repository_distribution_targets") {
		return out, nil
	}
	targetRows, err := src.QueryContext(ctx, `SELECT distribution_id, target_ip, agent_id, status,
		COALESCE(exit_code,0), COALESCE(error_message,''), created_at
		FROM repository_distribution_targets`)
	if err != nil {
		return nil, err
	}
	defer targetRows.Close()
	for targetRows.Next() {
		var item legacyDistributionTarget
		var createdAt any
		if err := targetRows.Scan(&item.DistributionID, &item.TargetIP, &item.AgentID, &item.Status,
			&item.ExitCode, &item.ErrorMessage, &createdAt); err != nil {
			return nil, err
		}
		item.CreatedAt = legacyUnix(createdAt)
		if pos, ok := index[item.DistributionID]; ok {
			out[pos].Targets = append(out[pos].Targets, item)
		}
	}
	return out, targetRows.Err()
}

// migrateRepositoryContent 复制旧包体、生成可发布元数据、发布 revision 并迁移分发目标。
func migrateRepositoryContent(ctx context.Context, src *sql.DB, repoMap map[string]uint64,
	mirrorRoot, publishRoot string, publish bool,
) error {
	packages, err := readLegacyPackages(ctx, src)
	if err != nil {
		return fmt.Errorf("read packages: %w", err)
	}
	gormDB := db.GetDB()
	inserted, payloads := 0, 0
	reposWithContent := map[uint64]bool{}
	for _, pkg := range packages {
		repoID, ok := repoMap[pkg.RepositoryID]
		if !ok || repoID == 0 {
			continue
		}
		location := sanitizeLegacyLocation(pkg.RelativePath)
		if location == "" {
			log.Printf("skip package %s: unsafe relative path %q", pkg.Name, pkg.RelativePath)
			continue
		}
		repoRoot := filepath.Join(publishRoot, "repos", strconv.FormatUint(repoID, 10))
		dest := filepath.Join(repoRoot, "packages", filepath.FromSlash(location))
		if _, statErr := os.Stat(dest); statErr != nil {
			sourcePath := filepath.Join(mirrorRoot, pkg.RepositoryID, filepath.FromSlash(pkg.RelativePath))
			if err := copyLegacyPayload(sourcePath, dest); err != nil {
				log.Printf("skip package %s: copy payload: %v", pkg.Name, err)
				continue
			}
			payloads++
		}
		checksum := strings.TrimSpace(pkg.SHA256)
		size := pkg.Size
		if checksum == "" || size <= 0 {
			if sum, fileSize, err := fileSHA256(dest); err == nil {
				if checksum == "" {
					checksum = sum
				}
				if size <= 0 {
					size = fileSize
				}
			}
		}
		metaName := legacyMetadataName(repoID, location)
		metaPath := filepath.Join(repoRoot, "meta", "migrated", metaName)
		if err := writeLegacyRPMMetadataFromFile(metaPath, pkg, location, checksum, size, dest); err != nil {
			log.Printf("skip package %s: write metadata: %v", pkg.Name, err)
			continue
		}
		row := &model.RepositoryPackage{
			RepositoryID: repoID, Name: pkg.Name, Version: pkg.Version, Release: pkg.Release,
			Epoch: normalizeLegacyEpoch(pkg.Epoch), Arch: pkg.Arch, Location: location,
			ChecksumType: "sha256", Checksum: checksum, Size: size,
			Summary: pkg.FileName, MetadataPath: metaPath, Origin: "migration",
		}
		result := gormDB.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(row)
		if result.Error != nil {
			log.Printf("skip package %s: %v", pkg.Name, result.Error)
			continue
		}
		if result.RowsAffected > 0 {
			inserted++
		}
		reposWithContent[repoID] = true
	}
	log.Printf("repository content: packages=%d payloads_copied=%d rows_inserted=%d",
		len(packages), payloads, inserted)

	revisionByRepo := map[uint64]uint64{}
	if publish && len(reposWithContent) > 0 {
		var admin model.User
		if err := gormDB.WithContext(ctx).Where("is_super_admin = ?", true).
			Order("id ASC").First(&admin).Error; err != nil {
			log.Printf("skip publish: no super admin user: %v", err)
		} else {
			repoSvc := repositorysvc.NewService()
			for repoID := range reposWithContent {
				if _, err := repoSvc.Publish(ctx, &admin, repoID); err != nil {
					log.Printf("publish repository %d failed: %v", repoID, err)
					continue
				}
				var revision model.RepositoryRevision
				if err := gormDB.WithContext(ctx).Where("repository_id = ?", repoID).
					Order("id DESC").First(&revision).Error; err == nil {
					revisionByRepo[repoID] = revision.ID
				}
			}
			log.Printf("repository publish: revisions=%d", len(revisionByRepo))
		}
	}

	legacyRevisions := migrateLegacyRevisionHistory(ctx, src, repoMap)

	distributions, err := readLegacyDistributions(ctx, src)
	if err != nil {
		return fmt.Errorf("read distributions: %w", err)
	}
	migratedTargets := 0
	for _, dist := range distributions {
		repoID, ok := repoMap[dist.RepositoryID]
		if !ok || repoID == 0 {
			continue
		}
		revisionID := revisionByRepo[repoID]
		if revisionID == 0 {
			var revision model.RepositoryRevision
			if err := gormDB.WithContext(ctx).Where("repository_id = ?", repoID).
				Order("id DESC").First(&revision).Error; err != nil {
				continue
			}
			revisionID = revision.ID
		}
		for _, target := range dist.Targets {
			agentID := target.AgentID
			if agentID == 0 && target.TargetIP != "" {
				var agent model.Agent
				if err := gormDB.WithContext(ctx).Where("ip = ?", target.TargetIP).
					First(&agent).Error; err == nil {
					agentID = agent.ID
				}
			}
			if agentID == 0 {
				continue
			}
			if legacyRevisionID := legacyRevisions[dist.RevisionID]; legacyRevisionID != 0 {
				legacyRow := &model.RepositoryDistribution{
					RepositoryID: repoID, RevisionID: legacyRevisionID, AgentID: agentID,
					Status:    model.DistributionLegacy,
					Message:   fmt.Sprintf("legacy distribution %s status %s", legacyShortID(dist.ID), target.Status),
					CreatedAt: time.Unix(dist.CreatedAt, 0).UTC(), UpdatedAt: time.Now().UTC(),
				}
				_ = gormDB.WithContext(ctx).
					Where("repository_id = ? AND revision_id = ? AND agent_id = ?", repoID, legacyRevisionID, agentID).
					FirstOrCreate(legacyRow).Error
			}
			status := mapLegacyDistributionStatus(target.Status)
			message := target.ErrorMessage
			row := &model.RepositoryDistribution{
				RepositoryID: repoID, RevisionID: revisionID, AgentID: agentID,
				Status: status, Message: message,
				CreatedAt: time.Unix(dist.CreatedAt, 0).UTC(), UpdatedAt: time.Now().UTC(),
			}
			if err := gormDB.WithContext(ctx).
				Where("repository_id = ? AND agent_id = ? AND status <> ?", repoID, agentID, model.DistributionLegacy).
				Assign(map[string]any{"revision_id": revisionID, "status": status, "message": message,
					"updated_at": time.Now().UTC()}).
				FirstOrCreate(row).Error; err != nil {
				log.Printf("skip distribution target %s/%s: %v", dist.ID, target.TargetIP, err)
				continue
			}
			migratedTargets++
		}
	}
	log.Printf("repository distributions: targets=%d", migratedTargets)
	return nil
}

func sanitizeLegacyLocation(raw string) string {
	rel := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	rel = strings.TrimPrefix(rel, "./")
	rel = strings.TrimPrefix(rel, "/")
	clean := filepath.ToSlash(filepath.Clean(rel))
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return ""
	}
	return clean
}

func normalizeLegacyEpoch(raw string) string {
	epoch := strings.TrimSpace(raw)
	if epoch == "" {
		return "0"
	}
	return epoch
}

func legacyMetadataName(repoID uint64, location string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d|%s", repoID, location)))
	return hex.EncodeToString(sum[:]) + ".xml"
}

func writeLegacyRPMMetadata(path string, pkg legacyPackage, location, checksum string, size int64) error {
	summary := pkg.FileName
	if strings.TrimSpace(summary) == "" {
		summary = pkg.Name
	}
	element := fmt.Sprintf(`<package type="rpm">
  <name>%s</name>
  <arch>%s</arch>
  <version epoch="%s" ver="%s" rel="%s"/>
  <checksum type="sha256" pkgid="YES">%s</checksum>
  <summary>%s</summary>
  <description>%s</description>
  <packager></packager>
  <url></url>
  <time file="0" build="0"/>
  <size package="%d" installed="0" archive="0"/>
  <location href="packages/%s"/>
  <format>
    <rpm:license></rpm:license>
    <rpm:vendor></rpm:vendor>
    <rpm:group></rpm:group>
    <rpm:buildhost></rpm:buildhost>
    <rpm:sourcerpm></rpm:sourcerpm>
    <rpm:header-range start="0" end="0"/>
  </format>
</package>`, escapeLegacyXML(pkg.Name), escapeLegacyXML(pkg.Arch), escapeLegacyXML(normalizeLegacyEpoch(pkg.Epoch)),
		escapeLegacyXML(pkg.Version), escapeLegacyXML(pkg.Release), escapeLegacyXML(checksum),
		escapeLegacyXML(summary), escapeLegacyXML(summary), size, escapeLegacyXML(location))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(element), 0o644)
}

func escapeLegacyXML(value string) string {
	replacer := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return replacer.Replace(value)
}

func copyLegacyPayload(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

func fileSHA256(path string) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	hasher := sha256.New()
	size, err := io.Copy(hasher, file)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), size, nil
}

// legacyUnix 兼容 MySQL driver 的 time.Time、未开 parseTime 的字符串/字节，
// 以及 SQLite 测试库的文本时间。
func legacyUnix(value any) int64 {
	switch typed := value.(type) {
	case time.Time:
		return typed.Unix()
	case string:
		return parseLegacyUnix(typed)
	case []byte:
		return parseLegacyUnix(string(typed))
	case int64:
		return typed
	case int32:
		return int64(typed)
	case float64:
		return int64(typed)
	default:
		return 0
	}
}

func parseLegacyUnix(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999", "2006-01-02 15:04:05",
		"2006-01-02T15:04:05Z07:00", "2006-01-02",
	} {
		if parsed, err := time.ParseInLocation(layout, raw, time.UTC); err == nil {
			return parsed.Unix()
		}
	}
	if value, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return value
	}
	return 0
}

func mapLegacyDistributionStatus(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "SUCCESS", "APPLIED", "COMPLETED", "DONE":
		return model.DistributionApplied
	case "FAILED", "ERROR":
		return model.DistributionFailed
	default:
		return model.DistributionPending
	}
}

type legacyTask struct {
	ID           string
	Action       string
	Creator      string
	Status       string
	DeployStatus string
	TotalTargets int
	TimeoutSec   int
	ContentMD5   string
	CreatedAt    int64
	UpdatedAt    int64
	CancelledAt  int64
}

type legacyTaskTarget struct {
	TaskID       string
	AgentID      uint64
	Status       string
	ErrorMessage string
	ExitCode     int
	AckResult    []byte
	Result       []byte
	IP           string
	CreatedAt    int64
	StartedAt    int64
	EndedAt      int64
	AckAt        int64
}

func readLegacyTasks(path string) ([]legacyTask, []legacyTaskTarget, map[string]string, error) {
	taskSrc, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, nil, nil, err
	}
	defer taskSrc.Close()
	ctx := context.Background()
	if err := taskSrc.PingContext(ctx); err != nil {
		return nil, nil, nil, err
	}
	var count int
	if err := taskSrc.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='ops_tasks'`).Scan(&count); err != nil {
		return nil, nil, nil, err
	}
	if count == 0 {
		return nil, nil, nil, fmt.Errorf("%s has no ops_tasks table", path)
	}
	payloads := map[string]string{}
	if err := taskSrc.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='content_blob'`).Scan(&count); err == nil && count > 0 {
		payloadRows, err := taskSrc.QueryContext(ctx, `SELECT md5, body FROM content_blob`)
		if err == nil {
			for payloadRows.Next() {
				var md5 string
				var body []byte
				if scanErr := payloadRows.Scan(&md5, &body); scanErr != nil {
					continue
				}
				if len(body) > 0 && json.Valid(body) {
					payloads[md5] = string(body)
				}
			}
			_ = payloadRows.Close()
		}
	}
	rows, err := taskSrc.QueryContext(ctx, `SELECT task_id, action, COALESCE(creator,''), status,
		COALESCE(deploy_status,''), COALESCE(total_targets,0), COALESCE(timeout_seconds,600),
		COALESCE(content_md5,''), COALESCE(CAST(strftime('%s', created_at) AS INTEGER),0),
		COALESCE(CAST(strftime('%s', updated_at) AS INTEGER),0), COALESCE(CAST(strftime('%s', cancelled_at) AS INTEGER),0)
		FROM ops_tasks ORDER BY created_at`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	var tasks []legacyTask
	for rows.Next() {
		var item legacyTask
		if err := rows.Scan(&item.ID, &item.Action, &item.Creator, &item.Status, &item.DeployStatus,
			&item.TotalTargets, &item.TimeoutSec, &item.ContentMD5, &item.CreatedAt, &item.UpdatedAt,
			&item.CancelledAt); err != nil {
			return nil, nil, nil, err
		}
		tasks = append(tasks, item)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}
	targetRows, err := taskSrc.QueryContext(ctx, `SELECT task_id, agent_id, status,
		COALESCE(error_message,''), COALESCE(exit_code,0), ack_result, result, COALESCE(ip,''),
		COALESCE(CAST(strftime('%s', created_at) AS INTEGER),0), COALESCE(CAST(strftime('%s', started_at) AS INTEGER),0),
		COALESCE(CAST(strftime('%s', ended_at) AS INTEGER),0), COALESCE(CAST(strftime('%s', ack_at) AS INTEGER),0)
		FROM task_targets`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer targetRows.Close()
	var targets []legacyTaskTarget
	for targetRows.Next() {
		var item legacyTaskTarget
		if err := targetRows.Scan(&item.TaskID, &item.AgentID, &item.Status, &item.ErrorMessage,
			&item.ExitCode, &item.AckResult, &item.Result, &item.IP, &item.CreatedAt, &item.StartedAt,
			&item.EndedAt, &item.AckAt); err != nil {
			return nil, nil, nil, err
		}
		targets = append(targets, item)
	}
	return tasks, targets, payloads, targetRows.Err()
}

// migrateLegacyTasks 把旧 task-manager 的 ops_tasks/task_targets 迁移到新运维任务表。
// 旧任务没有 project 字段，按目标节点归属推导项目；无法推导的任务会被跳过。
func migrateLegacyTasks(ctx context.Context, path string) error {
	tasks, targets, payloads, err := readLegacyTasks(path)
	if err != nil {
		return err
	}
	gormDB := db.GetDB()
	targetsByTask := map[string][]legacyTaskTarget{}
	for _, target := range targets {
		targetsByTask[target.TaskID] = append(targetsByTask[target.TaskID], target)
	}
	loadPayload := func(md5 string) string {
		if payload, ok := payloads[md5]; ok {
			return payload
		}
		return "{}"
	}
	migratedTasks, migratedTargets, skipped := 0, 0, 0
	for _, task := range tasks {
		action := normalizeLegacyAction(task.Action)
		if action == "" {
			skipped++
			continue
		}
		projectID := uint64(0)
		for _, target := range targetsByTask[task.ID] {
			var agent model.Agent
			if err := gormDB.WithContext(ctx).First(&agent, target.AgentID).Error; err == nil &&
				agent.ProjectID > 0 {
				projectID = agent.ProjectID
				break
			}
			if target.AgentID == 0 && target.IP != "" {
				if err := gormDB.WithContext(ctx).Where("ip = ?", target.IP).
					First(&agent).Error; err == nil && agent.ProjectID > 0 {
					projectID = agent.ProjectID
					break
				}
			}
		}
		if projectID == 0 {
			skipped++
			continue
		}
		summary := fmt.Sprintf("legacy task %s: %s", legacyShortID(task.ID), action)
		var existing int64
		gormDB.WithContext(ctx).Model(&model.OpsTask{}).Where("summary = ?", summary).Count(&existing)
		if existing > 0 {
			continue
		}
		status := mapLegacyTaskStatus(task.DeployStatus, task.Status)
		createdAt := time.Unix(task.CreatedAt, 0).UTC()
		if task.CreatedAt == 0 {
			createdAt = time.Now().UTC()
		}
		row := &model.OpsTask{
			ProjectID: projectID, Action: action, Status: status,
			PayloadJSON: loadPayload(task.ContentMD5), Summary: summary,
			CreatorName: task.Creator, CreatedAt: createdAt,
		}
		if status == model.OpsTaskSuccess || status == model.OpsTaskPartialSuccess ||
			status == model.OpsTaskFailed || status == model.OpsTaskCanceled {
			finished := time.Unix(task.UpdatedAt, 0).UTC()
			if task.UpdatedAt == 0 {
				finished = createdAt
			}
			row.FinishedAt = &finished
		}
		if err := gormDB.WithContext(ctx).Create(row).Error; err != nil {
			log.Printf("skip legacy task %s: %v", task.ID, err)
			skipped++
			continue
		}
		migratedTasks++
		for _, target := range targetsByTask[task.ID] {
			agentID := target.AgentID
			if agentID == 0 && target.IP != "" {
				var agent model.Agent
				if err := gormDB.WithContext(ctx).Where("ip = ?", target.IP).First(&agent).Error; err == nil {
					agentID = agent.ID
				}
			}
			if agentID == 0 {
				continue
			}
			targetStatus := mapLegacyTargetStatus(target.Status)
			message := target.ErrorMessage
			if message == "" && target.ExitCode != 0 {
				message = fmt.Sprintf("exit code %d", target.ExitCode)
			}
			result := legacyResultJSON(target.AckResult, target.Result, target.ExitCode)
			targetRow := &model.OpsTaskTarget{
				TaskID: row.ID, AgentID: agentID, Status: targetStatus, Message: truncateMessage(message),
				ResultJSON: result, CreatedAt: createdAt, UpdatedAt: createdAt,
			}
			if target.StartedAt > 0 {
				started := time.Unix(target.StartedAt, 0).UTC()
				targetRow.StartedAt = &started
			}
			if target.EndedAt > 0 || target.AckAt > 0 {
				finishedAt := target.EndedAt
				if finishedAt == 0 {
					finishedAt = target.AckAt
				}
				finished := time.Unix(finishedAt, 0).UTC()
				targetRow.FinishedAt = &finished
			}
			if err := gormDB.WithContext(ctx).Create(targetRow).Error; err != nil {
				log.Printf("skip legacy target %s/%d: %v", task.ID, target.AgentID, err)
				continue
			}
			migratedTargets++
		}
	}
	log.Printf("legacy tasks: tasks=%d targets=%d skipped=%d", migratedTasks, migratedTargets, skipped)
	return nil
}

func normalizeLegacyAction(raw string) string {
	action := strings.ToLower(strings.TrimSpace(raw))
	action = strings.TrimPrefix(action, "action_")
	switch action {
	case model.OpsActionUpgrade, model.OpsActionConfigPush, model.OpsActionConfigFetch,
		model.OpsActionRestart, model.OpsActionRunArtifact, model.OpsActionPackageInstall,
		model.OpsActionFilePull, model.OpsActionPlugin:
		return action
	default:
		return ""
	}
}

func mapLegacyTaskStatus(deployStatus, status string) string {
	value := strings.ToUpper(strings.TrimSpace(deployStatus))
	if value == "" {
		value = strings.ToUpper(strings.TrimSpace(status))
	}
	switch value {
	case "PENDING":
		return model.OpsTaskPending
	case "DISPATCHING", "RUNNING":
		return model.OpsTaskRunning
	case "SUCCESS", "SUCCEEDED":
		return model.OpsTaskSuccess
	case "PARTIAL_SUCCESS":
		return model.OpsTaskPartialSuccess
	case "CANCELED", "CANCELLED":
		return model.OpsTaskCanceled
	default:
		return model.OpsTaskFailed
	}
}

func mapLegacyTargetStatus(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "PENDING", "SENT":
		return model.OpsTargetPending
	case "RUNNING":
		return model.OpsTargetRunning
	case "SUCCESS", "SUCCEEDED":
		return model.OpsTargetSuccess
	case "TIMEOUT":
		return model.OpsTargetTimeout
	case "CANCELED", "CANCELLED":
		return model.OpsTargetCanceled
	default:
		return model.OpsTargetFailed
	}
}

func legacyResultJSON(values ...any) string {
	for _, value := range values {
		switch typed := value.(type) {
		case []byte:
			if len(typed) > 0 && json.Valid(typed) {
				return string(typed)
			}
		case string:
			if strings.TrimSpace(typed) != "" && json.Valid([]byte(typed)) {
				return typed
			}
		}
	}
	return ""
}

func legacyShortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func truncateMessage(message string) string {
	if len(message) > 512 {
		return message[:512]
	}
	return message
}

func migrateAuditLogs(ctx context.Context, src *sql.DB) error {
	gormDB := db.GetDB()
	if !srcHasTable(ctx, src, "visit_raw_logs") {
		return nil
	}
	rows, err := src.QueryContext(ctx, `SELECT staff_name, request_path, COALESCE(permission_name,''),
		COALESCE(module_id,''), COALESCE(http_body,''), created_at
		FROM visit_raw_logs ORDER BY id DESC LIMIT 50000`)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var username, path, name, moduleID, body string
		var createdAt time.Time
		if err := rows.Scan(&username, &path, &name, &moduleID, &body, &createdAt); err != nil {
			return err
		}
		_ = gormDB.WithContext(ctx).Create(&model.AuditLog{
			Username: username, Action: model.AuditActionWrite, Method: "LEGACY",
			Path: path, ModuleID: moduleID, Detail: name + " " + body, CreatedAt: createdAt,
		}).Error
		count++
	}
	if srcHasTable(ctx, src, "user_visit_from_logs") {
		visits, err := src.QueryContext(ctx, `SELECT staff_name, url, COALESCE(from_path,''),
			COALESCE(module_id,''), created_at FROM user_visit_from_logs ORDER BY id DESC LIMIT 50000`)
		if err == nil {
			defer visits.Close()
			for visits.Next() {
				var username, url, from, moduleID string
				var createdAt time.Time
				if err := visits.Scan(&username, &url, &from, &moduleID, &createdAt); err != nil {
					break
				}
				_ = gormDB.WithContext(ctx).Create(&model.AuditLog{
					Username: username, Action: model.AuditActionBrowse, Method: "BROWSE",
					Path: url, ModuleID: moduleID, Detail: from, CreatedAt: createdAt,
				}).Error
				count++
			}
		}
	}
	log.Printf("migrated audit logs: %d", count)
	return nil
}

func srcHasTable(ctx context.Context, src *sql.DB, table string) bool {
	var name string
	if err := src.QueryRowContext(ctx, `SELECT table_name FROM information_schema.tables
		WHERE table_schema = DATABASE() AND table_name = ?`, table).Scan(&name); err == nil {
		return name == table
	}
	// SQLite 兼容路径：迁移命令的单元测试与小型旧库可直接使用 SQLite。
	var count int
	if err := src.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&count); err == nil {
		return count > 0
	}
	return false
}

type chOldMetric struct {
	UUID      string            `json:"uuid"`
	IP        string            `json:"ip"`
	Metric    string            `json:"metrics_name"`
	Value     float64           `json:"num_data"`
	Tags      map[string]string `json:"tags"`
	LocalTime string            `json:"local_time"`
}

func migrateMetrics(ctx context.Context, sourceURL, targetURL string, limit int) error {
	if limit <= 0 {
		limit = 100000
	}
	var agentRows []model.Agent
	if err := db.GetDB().WithContext(ctx).Find(&agentRows).Error; err != nil {
		return err
	}
	byUUID := map[string]uint64{}
	byIP := map[string]uint64{}
	for _, agent := range agentRows {
		byUUID[agent.AgentUUID] = agent.ID
		if agent.IP != "" {
			byIP[agent.IP] = agent.ID
		}
	}
	query := fmt.Sprintf("SELECT uuid, ip, metrics_name, num_data, tags, local_time FROM msg_etl.os_monitor LIMIT %d FORMAT JSON", limit)
	body, err := chRequest(ctx, sourceURL, query)
	if err != nil {
		return err
	}
	var payload struct {
		Data []chOldMetric `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return err
	}
	if err := chEnsureTarget(ctx, targetURL); err != nil {
		return err
	}
	batch := make([]map[string]any, 0, 1000)
	migrated := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := chInsert(ctx, targetURL, batch); err != nil {
			return err
		}
		migrated += len(batch)
		batch = batch[:0]
		return nil
	}
	for _, row := range payload.Data {
		agentID := byUUID[row.UUID]
		if agentID == 0 {
			agentID = byIP[row.IP]
		}
		if agentID == 0 || row.Metric == "" {
			continue
		}
		ts := parseCHTime(row.LocalTime)
		batch = append(batch, map[string]any{
			"agent_id": agentID, "metric": row.Metric, "value": row.Value,
			"tags": encodeTags(row.Tags), "ts": ts.Format("2006-01-02 15:04:05.000"),
		})
		if len(batch) >= 1000 {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := flush(); err != nil {
		return err
	}
	log.Printf("migrated metrics: %d", migrated)
	return nil
}

func chRequest(ctx context.Context, baseURL, query string) ([]byte, error) {
	endpoint := strings.TrimRight(baseURL, "/") + "/?database=msg_etl&output_format_json_quote_64bit_integers=0&query=" +
		url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("clickhouse source HTTP %d: %s", resp.StatusCode, string(body))
	}
	return body, nil
}

func chEnsureTarget(ctx context.Context, baseURL string) error {
	query := `CREATE TABLE IF NOT EXISTS msg_etl.manage_metrics (
		agent_id UInt64, metric String, value Float64, tags String, ts DateTime64(3)
	) ENGINE = MergeTree ORDER BY (agent_id, metric, ts)`
	_, err := chRequest(ctx, baseURL, query)
	return err
}

func chInsert(ctx context.Context, baseURL string, rows []map[string]any) error {
	var buf bytes.Buffer
	for _, row := range rows {
		raw, err := json.Marshal(row)
		if err != nil {
			return err
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	endpoint := strings.TrimRight(baseURL, "/") + "/?database=msg_etl&query=" +
		url.QueryEscape("INSERT INTO msg_etl.manage_metrics (agent_id, metric, value, tags, ts) FORMAT JSONEachRow")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(buf.Bytes()))
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("clickhouse target HTTP %d: %s", resp.StatusCode, string(body))
	}
	return nil
}

func encodeTags(tags map[string]string) string {
	parts := make([]string, 0, len(tags))
	for key, value := range tags {
		parts = append(parts, key+"="+value)
	}
	return strings.Join(parts, ",")
}

func parseCHTime(value string) time.Time {
	for _, layout := range []string{"2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05", time.RFC3339} {
		if parsed, err := time.ParseInLocation(layout, value, time.UTC); err == nil {
			return parsed
		}
	}
	return time.Now().UTC()
}

func migrateFavorites(ctx context.Context, src *sql.DB) error {
	if !srcHasTable(ctx, src, "user_favorites") {
		return nil
	}
	rows, err := src.QueryContext(ctx, `SELECT login_name, page_key, json_value FROM user_favorites`)
	if err != nil {
		return err
	}
	defer rows.Close()
	gormDB := db.GetDB()
	count := 0
	for rows.Next() {
		var username, pageKey, value string
		if err := rows.Scan(&username, &pageKey, &value); err != nil {
			return err
		}
		var user model.User
		if err := gormDB.WithContext(ctx).Where("username = ?", username).First(&user).Error; err != nil {
			continue
		}
		_ = gormDB.WithContext(ctx).Create(&model.UserFavorite{
			UserID: user.ID, PageKey: pageKey, ValueJSON: value,
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}).Error
		count++
	}
	log.Printf("migrated favorites: %d", count)
	return nil
}

func migrateOrganization(ctx context.Context, src *sql.DB) error {
	gormDB := db.GetDB()
	if srcHasTable(ctx, src, "business_hierarchies") {
		rows, err := src.QueryContext(ctx, `SELECT business_id, COALESCE(parent_id,0), level,
			business_name, COALESCE(responser,''), COALESCE(cluster_id,0) FROM business_hierarchies`)
		if err == nil {
			defer rows.Close()
			count := 0
			for rows.Next() {
				var id, parent, clusterID uint64
				var level int
				var name, responser string
				if err := rows.Scan(&id, &parent, &level, &name, &responser, &clusterID); err != nil {
					break
				}
				projectID := uint64(0)
				var cluster model.Cluster
				if err := gormDB.WithContext(ctx).Where("id = ?", clusterID).First(&cluster).Error; err == nil {
					projectID = cluster.ProjectID
				}
				_ = gormDB.WithContext(ctx).Create(&model.BusinessHierarchy{
					ID: id, ProjectID: projectID, ParentID: parent, Level: level, Name: name,
					Responser: responser, ClusterID: clusterID,
					CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
				}).Error
				count++
			}
			log.Printf("migrated business hierarchies: %d", count)
		}
	}
	if srcHasTable(ctx, src, "departments") {
		rows, err := src.QueryContext(ctx, `SELECT department_id, COALESCE(parent_id,0), level, department_name FROM departments`)
		if err == nil {
			defer rows.Close()
			count := 0
			for rows.Next() {
				var id, parent uint64
				var level int
				var name string
				if err := rows.Scan(&id, &parent, &level, &name); err != nil {
					break
				}
				_ = gormDB.WithContext(ctx).Create(&model.Department{
					ID: id, ParentID: parent, Level: level, Name: name,
					CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
				}).Error
				count++
			}
			log.Printf("migrated departments: %d", count)
		}
	}
	return nil
}

func migrateRepositoryProfiles(ctx context.Context, src *sql.DB) error {
	if !srcHasTable(ctx, src, "repository_upstream_profiles") {
		return nil
	}
	rows, err := src.QueryContext(ctx, `SELECT project_id, name, COALESCE(description,''),
		COALESCE(system_product,''), COALESCE(channel,''), url_template,
		COALESCE(default_include_packages,'[]'), COALESCE(default_exclude_packages,'[]'),
		COALESCE(enabled,1) FROM repository_upstream_profiles`)
	if err != nil {
		return err
	}
	defer rows.Close()
	gormDB := db.GetDB()
	count := 0
	for rows.Next() {
		var projectID uint64
		var name, description, product, channel, urlTemplate, include, exclude string
		var enabled int
		if err := rows.Scan(&projectID, &name, &description, &product, &channel, &urlTemplate,
			&include, &exclude, &enabled); err != nil {
			return err
		}
		var project model.Project
		if err := gormDB.WithContext(ctx).Where("id = ?", projectID).First(&project).Error; err != nil {
			continue
		}
		_ = gormDB.WithContext(ctx).Create(&model.RepositoryUpstreamProfile{
			ProjectID: project.ID, Name: name, Description: description, SystemProduct: product,
			Channel: channel, URLTemplate: urlTemplate, IncludePackages: include,
			ExcludePackages: exclude, Enabled: enabled == 1,
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}).Error
		count++
	}
	log.Printf("migrated repository profiles: %d", count)
	return nil
}

// migrateLegacyRevisionHistory 把旧 revision 以 legacy 状态保留为元数据历史。
// 旧文件布局与新发布目录不同，租户需要重新 sync/publish 才能提供文件。
func migrateLegacyRevisionHistory(ctx context.Context, src *sql.DB,
	repoMap map[string]uint64,
) map[string]uint64 {
	out := map[string]uint64{}
	if !srcHasTable(ctx, src, "repository_revisions") {
		return out
	}
	rows, err := src.QueryContext(ctx, `SELECT id, repository_id, COALESCE(package_count,0),
		COALESCE(status,''), created_at FROM repository_revisions ORDER BY created_at`)
	if err != nil {
		log.Printf("skip legacy revisions: %v", err)
		return out
	}
	defer rows.Close()
	gormDB := db.GetDB()
	for rows.Next() {
		var revisionUUID, repoUUID, status string
		var packageCount int32
		var createdAt any
		if err := rows.Scan(&revisionUUID, &repoUUID, &packageCount, &status, &createdAt); err != nil {
			break
		}
		repoID, ok := repoMap[repoUUID]
		if !ok || repoID == 0 {
			continue
		}
		key := truncateValue("legacy-"+revisionUUID, 64)
		row := &model.RepositoryRevision{
			RepositoryID: repoID, RevisionKey: key, Status: model.RevisionStatusLegacy,
			PackageFormat: model.PackageFormatRPM, PackageCount: packageCount,
			CreatedAt: time.Unix(legacyUnix(createdAt), 0).UTC(),
		}
		if row.CreatedAt.Year() < 2000 {
			row.CreatedAt = time.Now().UTC()
		}
		if err := gormDB.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(row).Error; err != nil {
			continue
		}
		var saved model.RepositoryRevision
		if err := gormDB.WithContext(ctx).Where("repository_id = ? AND revision_key = ?", repoID, key).
			First(&saved).Error; err == nil {
			out[revisionUUID] = saved.ID
		}
	}
	return out
}

// migrateLegacyExtras 迁移旧控制面中"配置型/状态型"的仓库数据：
// GPG 公钥、同步计划、存储节点、注册 allowlist、隔离状态与仓库任务历史。
func migrateLegacyExtras(ctx context.Context, src *sql.DB, repoMap map[string]uint64,
	mirrorRoot string,
) {
	gormDB := db.GetDB()

	// GPG 公钥：旧表只存文件路径，必须配合 -mirror-root 读取。
	gpgCount := 0
	if srcHasTable(ctx, src, "repository_gpg_keys") {
		rows, err := src.QueryContext(ctx, `SELECT repository_id, key_id, fingerprint,
			COALESCE(public_key_path,'') FROM repository_gpg_keys`)
		if err == nil {
			for rows.Next() {
				var repoUUID, keyID, fingerprint, keyPath string
				if err := rows.Scan(&repoUUID, &keyID, &fingerprint, &keyPath); err != nil {
					break
				}
				repoID, ok := repoMap[repoUUID]
				if !ok || repoID == 0 || strings.TrimSpace(keyPath) == "" {
					continue
				}
				path := keyPath
				if !filepath.IsAbs(path) {
					path = filepath.Join(mirrorRoot, repoUUID, filepath.FromSlash(keyPath))
				}
				keyData, readErr := os.ReadFile(path)
				if readErr != nil {
					log.Printf("skip gpg key %s: read %s: %v", fingerprint, path, readErr)
					continue
				}
				row := &model.RepositoryGPGKey{
					RepositoryID: repoID, Name: keyID, Fingerprint: fingerprint,
					PublicKey: string(keyData), CreatedAt: time.Now().UTC(),
				}
				if err := gormDB.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).
					Create(row).Error; err == nil {
					gpgCount++
				}
			}
			_ = rows.Close()
		}
	}
	log.Printf("migrated repository gpg keys: %d", gpgCount)

	// 同步计划：DAILY/WEEKLY 转 interval 秒。
	scheduleCount := 0
	if srcHasTable(ctx, src, "repository_sync_schedules") {
		rows, err := src.QueryContext(ctx, `SELECT repository_id, cadence, status, next_run_at,
			last_run_at FROM repository_sync_schedules`)
		if err == nil {
			for rows.Next() {
				var repoUUID, cadence, status string
				var nextRun, lastRun any
				if err := rows.Scan(&repoUUID, &cadence, &status, &nextRun, &lastRun); err != nil {
					break
				}
				repoID, ok := repoMap[repoUUID]
				if !ok || repoID == 0 {
					continue
				}
				interval := 86400
				if strings.EqualFold(cadence, "WEEKLY") {
					interval = 7 * 86400
				}
				next := time.Unix(legacyUnix(nextRun), 0).UTC()
				if next.IsZero() || next.Year() < 2000 {
					next = time.Now().UTC().Add(time.Duration(interval) * time.Second)
				}
				row := &model.RepositorySyncSchedule{
					RepositoryID: repoID, IntervalSec: interval,
					Enabled: strings.EqualFold(status, "ENABLED"), NextRunAt: next,
					CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
				}
				if unix := legacyUnix(lastRun); unix > 0 {
					value := time.Unix(unix, 0).UTC()
					row.LastRunAt = &value
				}
				if err := gormDB.WithContext(ctx).Where("repository_id = ?", repoID).
					Assign(map[string]any{"interval_sec": row.IntervalSec, "enabled": row.Enabled,
						"next_run_at": row.NextRunAt, "last_run_at": row.LastRunAt,
						"updated_at": time.Now().UTC()}).
					FirstOrCreate(row).Error; err == nil {
					scheduleCount++
				}
			}
			_ = rows.Close()
		}
	}
	log.Printf("migrated repository sync schedules: %d", scheduleCount)

	// 存储节点：新节点需要在新 worker 上重新注册，先保留名称/地址。
	nodeCount := 0
	nodeMap := map[string]uint64{}
	nodeProjects := map[string]uint64{}
	if srcHasTable(ctx, src, "repository_storage_nodes") {
		rows, err := src.QueryContext(ctx, `SELECT id, project_id, name, COALESCE(description,''),
			COALESCE(control_base_url,''), COALESCE(status,''), COALESCE(enabled,1)
			FROM repository_storage_nodes`)
		if err == nil {
			for rows.Next() {
				var nodeUUID string
				var projectID uint64
				var name, description, baseURL, status string
				var enabled int
				if err := rows.Scan(&nodeUUID, &projectID, &name, &description, &baseURL,
					&status, &enabled); err != nil {
					break
				}
				row := &model.RepositoryStorageNode{
					ProjectID: projectID, Name: name, Kind: "remote", BaseURL: baseURL,
					Secret: legacyRandomHex(16), Status: "legacy",
					Message:   "migrated from legacy control plane; re-enroll on the node worker",
					CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
				}
				if err := gormDB.WithContext(ctx).Where("project_id = ? AND name = ?", projectID, name).
					FirstOrCreate(row).Error; err == nil {
					nodeCount++
					nodeMap[nodeUUID] = row.ID
					nodeProjects[nodeUUID] = projectID
				}
			}
			_ = rows.Close()
		}
	}
	log.Printf("migrated repository storage nodes (needs re-enroll): %d", nodeCount)

	// 注册 allowlist：旧表按 tms_agent_id 绑定，新表按 IP/主机名 pattern。
	allowCount := 0
	if srcHasTable(ctx, src, "repository_node_registration_allowlists") {
		rows, err := src.QueryContext(ctx, `SELECT project_id, tms_agent_id, COALESCE(expected_hostname,''),
			COALESCE(expected_ip,''), COALESCE(status,''), expires_at
			FROM repository_node_registration_allowlists`)
		if err == nil {
			for rows.Next() {
				var projectID, agentID uint64
				var hostname, ip, status string
				var expires any
				if err := rows.Scan(&projectID, &agentID, &hostname, &ip, &status, &expires); err != nil {
					break
				}
				if !strings.EqualFold(status, "ENABLED") {
					continue
				}
				if unix := legacyUnix(expires); unix > 0 && time.Unix(unix, 0).Before(time.Now()) {
					continue
				}
				pattern := strings.TrimSpace(ip)
				if pattern == "" {
					pattern = strings.TrimSpace(hostname)
				}
				if pattern == "" {
					var agent model.Agent
					if err := gormDB.WithContext(ctx).First(&agent, agentID).Error; err == nil {
						pattern = agent.IP
						if pattern == "" {
							pattern = agent.Hostname
						}
					}
				}
				if pattern == "" {
					continue
				}
				row := &model.RepositoryRegistrationAllowlist{
					ProjectID: projectID, Pattern: pattern,
					Note: fmt.Sprintf("migrated tms_agent_id=%d", agentID), CreatedAt: time.Now().UTC(),
				}
				if err := gormDB.WithContext(ctx).Where("project_id = ? AND pattern = ?", projectID, pattern).
					FirstOrCreate(row).Error; err == nil {
					allowCount++
				}
			}
			_ = rows.Close()
		}
	}
	log.Printf("migrated repository registration allowlists: %d", allowCount)

	// 安装源：旧表只记录 architecture 绑定，没有 URL；迁为禁用占位，待重新填写 URL。
	installSourceCount := 0
	if srcHasTable(ctx, src, "repository_node_install_sources") {
		rows, err := src.QueryContext(ctx, `SELECT repository_id, architecture, status
			FROM repository_node_install_sources`)
		if err == nil {
			for rows.Next() {
				var repoUUID, arch, status string
				if err := rows.Scan(&repoUUID, &arch, &status); err != nil {
					break
				}
				repoID, ok := repoMap[repoUUID]
				if !ok || repoID == 0 {
					continue
				}
				row := &model.RepositoryInstallSource{
					RepositoryID: repoID, Name: "legacy-" + arch, URL: "", Enabled: false,
					CreatedAt: time.Now().UTC(),
				}
				if err := gormDB.WithContext(ctx).Where("repository_id = ? AND name = ?", repoID, row.Name).
					FirstOrCreate(row).Error; err == nil {
					installSourceCount++
				}
			}
			_ = rows.Close()
		}
	}
	log.Printf("migrated legacy install sources (disabled placeholders): %d", installSourceCount)

	// enrollment：旧令牌已绑定旧节点证书，迁为不可用历史记录（used_at=now）。
	enrollmentCount := 0
	if srcHasTable(ctx, src, "repository_node_enrollments") {
		rows, err := src.QueryContext(ctx, `SELECT node_id, expires_at FROM repository_node_enrollments`)
		if err == nil {
			for rows.Next() {
				var nodeUUID string
				var expires any
				if err := rows.Scan(&nodeUUID, &expires); err != nil {
					break
				}
				nodeID := nodeMap[nodeUUID]
				projectID := nodeProjects[nodeUUID]
				if nodeID == 0 || projectID == 0 {
					continue
				}
				var repo model.Repository
				if err := gormDB.WithContext(ctx).Where("project_id = ?", projectID).
					First(&repo).Error; err != nil {
					continue
				}
				expiresAt := time.Unix(legacyUnix(expires), 0).UTC()
				if expiresAt.Year() < 2000 {
					expiresAt = time.Now().UTC()
				}
				used := time.Now().UTC()
				row := &model.RepositoryNodeEnrollment{
					RepositoryID: repo.ID, NodeID: nodeID,
					TokenHash: legacyRandomHex(32), TokenPrefix: "legacy",
					ExpiresAt: expiresAt, UsedAt: &used, CreatedAt: time.Now().UTC(),
				}
				if err := gormDB.WithContext(ctx).
					Where("repository_id = ? AND node_id = ? AND token_prefix = ?", repo.ID, nodeID, "legacy").
					FirstOrCreate(row).Error; err == nil {
					enrollmentCount++
				}
			}
			_ = rows.Close()
		}
	}
	log.Printf("migrated legacy enrollments (inactive history): %d", enrollmentCount)

	// 隔离状态：旧 quarantine 表一行代表一个被隔离的包，迁移为包索引上的 quarantine 标记。
	quarantineCount := 0
	if srcHasTable(ctx, src, "repository_quarantine_items") {
		rows, err := src.QueryContext(ctx, `SELECT repository_id, COALESCE(sha256,''),
			COALESCE(reason_message,''), COALESCE(detected_nevra,'') FROM repository_quarantine_items`)
		if err == nil {
			for rows.Next() {
				var repoUUID, checksum, reason, nevra string
				if err := rows.Scan(&repoUUID, &checksum, &reason, &nevra); err != nil {
					break
				}
				repoID, ok := repoMap[repoUUID]
				if !ok || repoID == 0 {
					continue
				}
				query := gormDB.WithContext(ctx).Model(&model.RepositoryPackage{}).
					Where("repository_id = ?", repoID)
				if checksum != "" {
					query = query.Where("checksum = ?", checksum)
				} else {
					parts := strings.SplitN(nevra, "-", 3)
					if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
						continue
					}
					query = query.Where("name = ?", parts[0])
				}
				message := reason
				if message == "" {
					message = "quarantined in legacy control plane"
				}
				result := query.Updates(map[string]any{
					"quarantined": true, "quarantine_reason": truncateMessage(message),
				})
				if result.Error == nil && result.RowsAffected > 0 {
					quarantineCount++
				}
			}
			_ = rows.Close()
		}
	}
	log.Printf("migrated repository quarantine flags: %d", quarantineCount)

	// 旧 install source/enrollment/node artifact 绑定旧节点的 TLS 身份与本地目录，
	// 新 worker 需要重新注册；这里显式提示而不是静默丢弃。
	for _, table := range []string{"repository_node_bootstrap_tokens", "repository_node_certificates",
		"repository_node_artifacts"} {
		if srcHasTable(ctx, src, table) {
			log.Printf("legacy %s is node-bound; re-create it on the new repository node worker", table)
		}
	}

	migrateLegacyRepositoryTasks(ctx, src, repoMap)
}

func migrateLegacyRepositoryTasks(ctx context.Context, src *sql.DB, repoMap map[string]uint64) {
	if !srcHasTable(ctx, src, "repository_tasks") {
		return
	}
	gormDB := db.GetDB()
	stats := map[string][2]int{}
	if srcHasTable(ctx, src, "repository_task_targets") {
		rows, err := src.QueryContext(ctx, `SELECT task_id, status FROM repository_task_targets`)
		if err == nil {
			for rows.Next() {
				var taskID, status string
				if err := rows.Scan(&taskID, &status); err != nil {
					break
				}
				value := stats[taskID]
				value[0]++
				if strings.EqualFold(status, "SUCCESS") || strings.EqualFold(status, "SUCCEEDED") {
					value[1]++
				}
				stats[taskID] = value
			}
			_ = rows.Close()
		}
	}
	rows, err := src.QueryContext(ctx, `SELECT id, repository_id, COALESCE(task_type,''),
		COALESCE(status,''), COALESCE(current_step,''), COALESCE(error_message,''),
		created_at, finished_at FROM repository_tasks ORDER BY created_at`)
	if err != nil {
		log.Printf("skip legacy repository tasks: %v", err)
		return
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var taskUUID, repoUUID, taskType, status, step, message string
		var createdAt, finishedAt any
		if err := rows.Scan(&taskUUID, &repoUUID, &taskType, &status, &step, &message,
			&createdAt, &finishedAt); err != nil {
			break
		}
		repoID, ok := repoMap[repoUUID]
		if !ok || repoID == 0 {
			continue
		}
		summary := fmt.Sprintf("legacy repo task %s: %s", legacyShortID(taskUUID), taskType)
		var existing int64
		gormDB.WithContext(ctx).Model(&model.RepositoryTask{}).Where("summary = ?", summary).Count(&existing)
		if existing > 0 {
			continue
		}
		stat := stats[taskUUID]
		row := &model.RepositoryTask{
			RepositoryID: repoID, Type: mapLegacyRepositoryTaskType(taskType),
			Status: mapLegacyRepositoryTaskStatus(status), Summary: truncateMessageOf(summary, 255),
			Detail: truncateMessage(message), Total: int32(stat[0]), Succeeded: int32(stat[1]),
			Failed: int32(stat[0] - stat[1]), CreatedAt: time.Unix(legacyUnix(createdAt), 0).UTC(),
		}
		if unix := legacyUnix(finishedAt); unix > 0 {
			row.FinishedAt = time.Unix(unix, 0).UTC()
		}
		if row.CreatedAt.Year() < 2000 {
			row.CreatedAt = time.Now().UTC()
		}
		if err := gormDB.WithContext(ctx).Create(row).Error; err == nil {
			count++
		}
	}
	log.Printf("migrated legacy repository tasks: %d", count)
}

func mapLegacyRepositoryTaskType(raw string) string {
	value := strings.ToUpper(strings.TrimSpace(raw))
	switch {
	case strings.Contains(value, "SYNC"):
		return model.TaskTypeRepositorySync
	case strings.Contains(value, "PUBLISH"):
		return model.TaskTypeRepositoryPublish
	case strings.Contains(value, "CHECK"), strings.Contains(value, "PREFLIGHT"):
		return model.TaskTypeRepositoryCheck
	default:
		return strings.ToLower(value)
	}
}

func mapLegacyRepositoryTaskStatus(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "SUCCESS", "SUCCEEDED", "COMPLETED":
		return model.TaskStatusSuccess
	case "PARTIAL_SUCCESS", "PARTIAL":
		return model.TaskStatusPartial
	case "CANCELED", "CANCELLED":
		return model.TaskStatusCanceled
	case "PENDING", "QUEUED", "DISPATCHING", "RUNNING":
		return model.TaskStatusRunning
	default:
		return model.TaskStatusFailed
	}
}

func legacyRandomHex(size int) string {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return hex.EncodeToString([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))[:size*2]
	}
	return hex.EncodeToString(buf)
}

func truncateMessageOf(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}

// migrateMetricsMeta 迁移旧指标中文名、单位、描述与 tag 配置。
func migrateMetricsMeta(ctx context.Context, src *sql.DB) {
	gormDB := db.GetDB()
	descCount, tagCount := 0, 0
	if srcHasTable(ctx, src, "metrics_description") {
		rows, err := src.QueryContext(ctx, `SELECT plugin_name, COALESCE(group_name,''),
			COALESCE(group_ch_name,''), metrics_name, COALESCE(metrics_ch_name,''),
			COALESCE(unit,''), COALESCE(description,'') FROM metrics_description`)
		if err == nil {
			for rows.Next() {
				var plugin, group, groupCh, metric, metricCh, unit, description string
				if err := rows.Scan(&plugin, &group, &groupCh, &metric, &metricCh, &unit, &description); err != nil {
					break
				}
				if strings.TrimSpace(metric) == "" {
					continue
				}
				row := &model.MetricDescription{
					PluginName: plugin, GroupName: group, GroupChName: groupCh,
					MetricsName: metric, MetricsChName: metricCh, Unit: unit, Description: description,
					CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
				}
				if err := gormDB.WithContext(ctx).Clauses(clause.OnConflict{
					Columns:   []clause.Column{{Name: "plugin_name"}, {Name: "metrics_name"}},
					DoUpdates: clause.AssignmentColumns([]string{"group_name", "group_ch_name", "metrics_ch_name", "unit", "description", "updated_at"}),
				}).Create(row).Error; err == nil {
					descCount++
				}
			}
			_ = rows.Close()
		}
	}
	if srcHasTable(ctx, src, "metrics_tag_info") {
		rows, err := src.QueryContext(ctx, `SELECT plugin_name, metrics_name, COALESCE(convert_unit,''),
			COALESCE(tags,''), COALESCE(default_tag,''), COALESCE(default_tag_value,'')
			FROM metrics_tag_info`)
		if err == nil {
			for rows.Next() {
				var plugin, metric, convertUnit, tags, defaultTag, defaultValue string
				if err := rows.Scan(&plugin, &metric, &convertUnit, &tags, &defaultTag, &defaultValue); err != nil {
					break
				}
				row := &model.MetricTagInfo{
					PluginName: plugin, MetricsName: metric, ConvertUnit: convertUnit,
					Tags: tags, DefaultTag: defaultTag, DefaultTagValue: defaultValue,
					CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
				}
				if err := gormDB.WithContext(ctx).Clauses(clause.OnConflict{
					Columns:   []clause.Column{{Name: "plugin_name"}, {Name: "metrics_name"}},
					DoUpdates: clause.AssignmentColumns([]string{"convert_unit", "tags", "default_tag", "default_tag_value", "updated_at"}),
				}).Create(row).Error; err == nil {
					tagCount++
				}
			}
			_ = rows.Close()
		}
	}
	log.Printf("migrated metrics meta: descriptions=%d tags=%d", descCount, tagCount)
}

// migrateSysdiagnoseHistory 迁移旧 sysdiagnose 的 txsql 执行历史到 command_actions。
// 旧表没有命令模板/退出码，字段按 best-effort 映射；同一 tms_id 只迁一次。
func migrateSysdiagnoseHistory(ctx context.Context, src *sql.DB) {
	if !srcHasTable(ctx, src, "txsql") {
		return
	}
	gormDB := db.GetDB()
	rows, err := src.QueryContext(ctx, `SELECT instance_id, COALESCE(cluster_id,0), COALESCE(operator,''),
		COALESCE(tms_id,0), COALESCE(cmd_id,0), COALESCE(task_log,''), COALESCE(task_param,''),
		COALESCE(push_type,0), updated_at, end_time FROM txsql ORDER BY updated_at`)
	if err != nil {
		log.Printf("skip sysdiagnose history: %v", err)
		return
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var instanceID, clusterID, tmsID, cmdID, pushType int64
		var operator, taskLog, taskParam string
		var updatedAt, endTime any
		if err := rows.Scan(&instanceID, &clusterID, &operator, &tmsID, &cmdID, &taskLog,
			&taskParam, &pushType, &updatedAt, &endTime); err != nil {
			break
		}
		var agent model.Agent
		if err := gormDB.WithContext(ctx).First(&agent, instanceID).Error; err != nil ||
			agent.ProjectID == 0 {
			continue
		}
		batchID := truncateValue(fmt.Sprintf("legacy-txsql-%d", tmsID), 32)
		if tmsID == 0 {
			batchID = truncateValue(fmt.Sprintf("legacy-tx-%d-%d", instanceID, legacyUnix(updatedAt)), 32)
		}
		var existing int64
		gormDB.WithContext(ctx).Model(&model.CommandAction{}).
			Where("batch_id = ? AND agent_id = ?", batchID, agent.ID).Count(&existing)
		if existing > 0 {
			continue
		}
		createdAt := time.Unix(legacyUnix(updatedAt), 0).UTC()
		if createdAt.Year() < 2000 {
			createdAt = time.Now().UTC()
		}
		status := model.CommandActionFailed
		var finishedAt *time.Time
		if unix := legacyUnix(endTime); unix > 0 {
			status = model.CommandActionSuccess
			value := time.Unix(unix, 0).UTC()
			finishedAt = &value
		}
		row := &model.CommandAction{
			BatchID: batchID, ProjectID: agent.ProjectID, CommandID: uint64(cmdID),
			CommandTitle: truncateValue(fmt.Sprintf("legacy-cmd-%d", cmdID), 128),
			OperatorName: truncateValue(operator, 64), AgentID: agent.ID,
			AgentHostname: agent.Hostname, AgentIP: agent.IP,
			ParamsJSON: truncateValue(taskParam, 1<<20), CommandLine: truncateValue(taskParam, 1<<20),
			Status: status, Output: truncateValue(taskLog, 1<<20), FinishedAt: finishedAt,
			TimeoutSec: 120, CreatedAt: createdAt, UpdatedAt: createdAt,
		}
		if pushType == 1 {
			row.OutputTruncated = false
		}
		if err := gormDB.WithContext(ctx).Create(row).Error; err == nil {
			count++
		}
	}
	log.Printf("migrated sysdiagnose history: %d", count)
}
