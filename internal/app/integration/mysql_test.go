package integration

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"testing"
	"time"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
	instancesvc "github.com/tuxbuddy/manage-service/internal/app/instance"
	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestMySQLControlPlaneIntegration 使用真实 MySQL 跑一遍核心链路：
// AutoMigrate → 资产 → 指标 → 运维任务 → 插件快照落库。
func TestMySQLControlPlaneIntegration(t *testing.T) {
	host := os.Getenv("MYSQL_TEST_HOST")
	if host == "" {
		t.Skip("MYSQL_TEST_HOST is not set")
	}
	port := 3306
	if raw := os.Getenv("MYSQL_TEST_PORT"); raw != "" {
		if value, err := strconv.Atoi(raw); err == nil {
			port = value
		}
	}
	cfg := &conf.DatabaseConfig{
		Driver: "mysql", Host: host, Port: port,
		User:     getenvDefault("MYSQL_TEST_USER", "root"),
		Password: getenvDefault("MYSQL_TEST_PASSWORD", "manage"),
		DBName:   getenvDefault("MYSQL_TEST_DATABASE", "manage_e2e"),
	}
	if err := db.Init(cfg); err != nil {
		t.Fatalf("init mysql: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Auth:     conf.AuthConfig{JWTSecret: "mysql-it", TokenTTLHours: 1, AdminInitialPassword: "mysql-it"},
		Artifact: conf.ArtifactConfig{Root: t.TempDir(), MaxBytes: 1 << 20, ChunkBytes: 4096},
		Repository: conf.RepositoryConfig{
			PublishRoot: t.TempDir(), MaxPackageBytes: 1 << 20, DownloadWorkers: 1,
		},
		Command: conf.CommandConfig{DefaultTimeoutSec: 30, MaxTimeoutSec: 300, MaxOutputBytes: 4096,
			PendingTTLMinutes: 60},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	admin := &model.User{Username: "mysql-" + suffix, PasswordHash: "x", IsSuperAdmin: true,
		Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	project := &model.Project{Name: "mysql-" + suffix, OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	// truncate 到分钟:两采样(now / now+1s)必须落进同一 60s 聚合桶,
	// 否则 now 恰逢 :59 时跨桶得 2 点,1/60 概率误红(存量 flake)。
	now := time.Now().UTC().Truncate(time.Minute)
	agent := &model.Agent{AgentUUID: "mysql-agent-" + suffix, ProjectID: project.ID,
		Hostname: "mysql-node", IP: "10.98.0.1", MAC: "02:98:00:00:00:01",
		Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}

	metricSvc := metricsvc.NewService()
	if err := metricSvc.Ingest(ctx, agent.ID, []metricsvc.Sample{
		{Metric: "cpu_usage", Value: 12.5, TS: now.Unix()},
		{Metric: "cpu_usage", Value: 15.0, TS: now.Add(time.Second).Unix()},
	}); err != nil {
		t.Fatalf("ingest metrics: %v", err)
	}
	rows, err := metricSvc.Query(ctx, admin, metricsvc.Query{
		ProjectID: project.ID, AgentID: agent.ID, Metric: "cpu_usage",
		From: now.Add(-time.Minute), To: now.Add(time.Minute),
	})
	if err != nil || len(rows) != 2 {
		t.Fatalf("query metrics = %d err %v", len(rows), err)
	}
	points, coverage, err := metricSvc.Aggregate(ctx, admin, metricsvc.Query{
		ProjectID: project.ID, AgentID: agent.ID, Metric: "cpu_usage",
		From: now.Add(-time.Minute), To: now.Add(time.Minute),
	}, 60, "avg")
	if err != nil || len(points) != 1 {
		t.Fatalf("aggregate = %+v err %v", points, err)
	}
	// 覆盖信息（issue #69）：两样本同桶、全部参与、无截断。
	if coverage.Truncated || coverage.SampledRows != 2 {
		t.Fatalf("coverage = %+v, want sampled_rows=2 truncated=false", coverage)
	}

	opsSvc := opssvc.NewService()
	task, err := opsSvc.Create(ctx, admin, project.ID, model.OpsActionPlugin, []uint64{agent.ID},
		json.RawMessage(`{"plugin":"demo","action":"list"}`))
	if err != nil {
		t.Fatalf("create plugin task: %v", err)
	}
	tasks, err := opsSvc.Pull(ctx, agent.ID, 5)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("pull = %+v err %v", tasks, err)
	}
	if err := opsSvc.Report(ctx, agent.ID, tasks[0].TargetID, model.OpsTargetSuccess, "ok",
		json.RawMessage(`{"plugins":[{"name":"demo","enabled":true,"running":true,"status":"running"}]}`)); err != nil {
		t.Fatalf("report: %v", err)
	}
	inventory, err := instancesvc.NewService().GetInventory(ctx, admin, agent.ID)
	if err != nil || len(inventory.Plugins) != 1 || !inventory.Plugins[0].Running {
		t.Fatalf("inventory = %+v err %v", inventory, err)
	}
	got, err := opsSvc.Get(ctx, admin, task.ID)
	if err != nil || got.Status != model.OpsTaskSuccess {
		t.Fatalf("task = %+v err %v", got, err)
	}
	// 资产注册/心跳在 MySQL 上同样可用。
	if _, err := agentsvc.NewService().Heartbeat(ctx, agent.ID, "mysql-it", nil, nil, nil); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
}

func getenvDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
