package dao

import (
	"net"
	"os"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/oekit/gormx"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// openTestMySQL 只允许连接显式配置的专用集成测试库。
func openTestMySQL(t *testing.T) *gorm.DB {
	t.Helper()
	host := os.Getenv("MYSQL_TEST_HOST")
	if host == "" {
		t.Skip("set MYSQL_TEST_HOST to run the MySQL integration test")
	}
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd = os.Getenv("MYSQL_TEST_USER"), os.Getenv("MYSQL_TEST_PASSWORD")
	cfg.DBName, cfg.ParseTime = os.Getenv("MYSQL_TEST_DATABASE"), true
	if cfg.DBName != "manage_e2e" && cfg.DBName != "tuxbuddy_metric_test" {
		t.Fatal("expected a dedicated MySQL test database")
	}
	port := os.Getenv("MYSQL_TEST_PORT")
	if port == "" {
		port = "3306"
	}
	cfg.Net, cfg.Addr = "tcp", net.JoinHostPort(host, port)
	if host[0] == '/' {
		cfg.Net, cfg.Addr = "unix", host
	}
	db, err := gormx.OpenMySQLDSN(cfg.FormatDSN(), gormx.WithLogger(gormlogger.Discard))
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return db
}
