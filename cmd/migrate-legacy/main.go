// Command migrate-legacy 把旧 旧系统 的 MySQL 核心数据迁移到 manage-service。
//
// 覆盖：用户/登录密码（保留旧 SHA-512 兼容哈希，首次登录自动升级 bcrypt）、
// 项目/成员/超级管理员、集群、实例资产、软件仓库与上游 URL。
// 不迁移：包索引（建议迁移后重新 sync）、任务历史、审计日志、指标。
//
// 用法：
//
//	MYSQL_DSN='user:pass@tcp(127.0.0.1:3306)/footstone?parseTime=true&charset=utf8mb4' \
//	DB_DRIVER=sqlite DB_NAME=./data/app.db \
//	go run ./cmd/migrate-legacy -dry-run
package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/yi-nology/manage-service/internal/conf"
	"github.com/yi-nology/manage-service/internal/repo/db"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

type sourceUser struct {
	ID           int64
	LoginName    string
	FullName     string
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
	if *dryRun {
		return
	}

	cfg, err := conf.Load()
	if err != nil {
		log.Fatalf("load target config: %v", err)
	}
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
	if err := migrateRepositories(ctx, repos, projectMap); err != nil {
		log.Fatalf("migrate repositories: %v", err)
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
		len(userMap), len(projectMap), len(clusterMap), len(instances), len(repos))
}

func readUsers(ctx context.Context, src *sql.DB) ([]sourceUser, error) {
	rows, err := src.QueryContext(ctx, `SELECT u.id, u.login_name, COALESCE(u.full_name,''),
		COALESCE(l.password,''), COALESCE(l.salt,'')
		FROM users u LEFT JOIN login_users l ON l.user_id = u.id ORDER BY u.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sourceUser
	for rows.Next() {
		var item sourceUser
		if err := rows.Scan(&item.ID, &item.LoginName, &item.FullName, &item.Password, &item.Salt); err != nil {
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
	ID           int64
	UUID         string
	IP           string
	Agent        int
	AgentVersion string
	LastMonitor  sql.NullTime
	Hostname     string
	AssetID      string
	OSName       string
	OSKernel     string
	MachineType  int
	Maintainer   string
	MaintainerBk string
}

func readInstances(ctx context.Context, src *sql.DB) ([]sourceInstance, error) {
	rows, err := src.QueryContext(ctx, `SELECT id, COALESCE(uuid,''), COALESCE(ip,''), COALESCE(agent,1),
		COALESCE(agent_version,''), last_monitor_at, COALESCE(hostname,''), COALESCE(asset_id,''),
		COALESCE(os_name,''), COALESCE(os_kernel,''), COALESCE(machine_type,0),
		COALESCE(maintainer,''), COALESCE(maintainer_bak,'')
		FROM instances ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sourceInstance
	for rows.Next() {
		var item sourceInstance
		if err := rows.Scan(&item.ID, &item.UUID, &item.IP, &item.Agent, &item.AgentVersion,
			&item.LastMonitor, &item.Hostname, &item.AssetID, &item.OSName, &item.OSKernel,
			&item.MachineType, &item.Maintainer, &item.MaintainerBk); err != nil {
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
			updates := map[string]any{"is_super_admin": superUsers[item.ID], "display_name": item.FullName}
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
		agent := &model.Agent{
			ID: uint64(item.ID), AgentUUID: agentUUID, ProjectID: projectID, ClusterID: clusterID,
			AssetID: item.AssetID, Hostname: item.Hostname, IP: item.IP, MAC: "",
			OSName: item.OSName, OSKernel: item.OSKernel, ServerSubType: subType,
			AgentInstalled: item.Agent == 2, Maintainer: item.Maintainer, MaintainerBak: item.MaintainerBk,
			AgentVersion: item.AgentVersion, Status: model.AgentStatusAllowed,
			RegisteredAt: lastSeen, LastSeenAt: lastSeen, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		if err := gormDB.WithContext(ctx).Create(agent).Error; err != nil {
			agent.ID = 0
			agent.AgentUUID = fmt.Sprintf("legacy-%d", item.ID)
			if err := gormDB.WithContext(ctx).Create(agent).Error; err != nil {
				log.Printf("skip instance %d: %v", item.ID, err)
			}
		}
	}
	return nil
}

func migrateRepositories(ctx context.Context, repos []sourceRepo, projectMap map[int64]uint64) error {
	gormDB := db.GetDB()
	for _, item := range repos {
		newProject, ok := projectMap[item.ProjectID]
		if !ok {
			continue
		}
		status := model.RepositoryStatusEnabled
		if item.Enabled != 1 || strings.EqualFold(item.Status, "DISABLED") {
			status = model.RepositoryStatusDisabled
		}
		repo := &model.Repository{
			ProjectID: newProject, Name: item.Name, PackageFormat: model.PackageFormatRPM,
			Arch: item.Arch, MirrorPath: "/legacy/" + item.ID, Description: item.Description,
			Status: status, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		if err := gormDB.WithContext(ctx).Create(repo).Error; err != nil {
			log.Printf("skip repository %s: %v", item.Name, err)
			continue
		}
		if strings.TrimSpace(item.UpstreamURL) != "" {
			_ = gormDB.WithContext(ctx).Create(&model.UpstreamSource{
				RepositoryID: repo.ID, Name: "legacy-upstream", URL: item.UpstreamURL,
				PackageFormat: model.PackageFormatRPM, Arch: item.Arch, Enabled: true,
				CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
			}).Error
		}
	}
	return nil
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
	err := src.QueryRowContext(ctx, `SELECT table_name FROM information_schema.tables
		WHERE table_schema = DATABASE() AND table_name = ?`, table).Scan(&name)
	return err == nil && name == table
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
