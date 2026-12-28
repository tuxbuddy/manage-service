package db_test

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestMySQLAutoMigrateIntegration 连接真实 MySQL（MYSQL_TEST_HOST 等）。
// docker compose 见 deploy/e2e/compose.yaml；测试使用独立库，不清理已有数据。
func TestMySQLAutoMigrateIntegration(t *testing.T) {
	host := getenv("MYSQL_TEST_HOST", "")
	if host == "" {
		t.Skip("MYSQL_TEST_HOST is not set")
	}
	port, _ := strconv.Atoi(getenv("MYSQL_TEST_PORT", "3306"))
	cfg := &conf.DatabaseConfig{
		Driver: "mysql", Host: host, Port: port, MaxOpenConns: 4,
		User: getenv("MYSQL_TEST_USER", "root"), Password: getenv("MYSQL_TEST_PASSWORD", "manage"),
		DBName: getenv("MYSQL_TEST_DATABASE", "manage_e2e"),
	}
	if err := db.Init(cfg); err != nil {
		t.Fatalf("init MySQL: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	gormDB := db.GetDB()
	if !gormDB.Migrator().HasIndex(&model.MetricSample{}, "idx_metric_samples_epoch") {
		t.Fatal("missing MySQL cross-agent epoch index")
	}
	if err := db.MigrateSchema(); err != nil {
		t.Fatalf("repeat MySQL schema migration: %v", err)
	}
	pool, err := gormDB.DB()
	if err != nil {
		t.Fatal(err)
	}
	if got := pool.Stats().MaxOpenConnections; got != cfg.MaxOpenConns {
		t.Fatalf("mysql MaxOpenConnections = %d, want %d", got, cfg.MaxOpenConns)
	}
	username := "mysql_it_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	user := &model.User{Username: username, PasswordHash: "x", DisplayName: "mysql-it",
		Status: model.UserStatusActive}
	if err := gormDB.WithContext(context.Background()).Create(user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	t.Cleanup(func() { _ = gormDB.Delete(&model.User{}, user.ID).Error })
	var loaded model.User
	if err := gormDB.Where("username = ?", username).First(&loaded).Error; err != nil {
		t.Fatalf("load user: %v", err)
	}
	if loaded.ID != user.ID {
		t.Fatalf("user id = %d, want %d", loaded.ID, user.ID)
	}
}

func getenv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
