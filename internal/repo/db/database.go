package db

import (
	"fmt"
	"time"

	"github.com/oekit/gormx"
	"github.com/oekit/gormx/sqlitedrv"
	"github.com/oekit/logx"
	"github.com/yi-nology/manage-service/internal/conf"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var DB *gorm.DB

// Init 按驱动打开数据库。
// sqlite 走 oekit/gormx/sqlitedrv（纯 Go opt-in，避免与 modernc 双注册 panic）。
// mysql 走 gormx.OpenMySQL（Host/Port fail-fast + 构造期 Ping）。
// postgres 走 gormx.Open + postgres dialector。
func Init(cfg *conf.DatabaseConfig) error {
	var (
		db  *gorm.DB
		err error
	)

	switch cfg.Driver {
	case "mysql":
		db, err = gormx.OpenMySQL(gormx.MySQLConfig{
			Host:           cfg.Host,
			Port:           cfg.Port,
			User:           cfg.User,
			Password:       cfg.Password,
			DBName:         cfg.DBName,
			MaxIdleConns:   10,
			MaxOpenConns:   100,
			ConnMaxLifeMin: 60,
		})
	case "postgres":
		db, err = gormx.Open(postgres.Open(cfg.DSN()),
			gormx.WithConnectionPool(100, 10, time.Hour))
	case "sqlite":
		db, err = sqlitedrv.Open(cfg.DBName)
	default:
		return fmt.Errorf("unsupported database driver: %s", cfg.Driver)
	}
	if err != nil {
		return fmt.Errorf("failed to connect database: %w", err)
	}

	DB = db

	// mysql/postgres 的池由 OpenMySQL/gormx 默认；sqlite 单文件限制连接数
	if cfg.Driver == "sqlite" {
		if sqlDB, err := DB.DB(); err == nil {
			sqlDB.SetMaxOpenConns(1)
		}
	} else if cfg.Driver == "postgres" {
		if sqlDB, err := DB.DB(); err == nil {
			sqlDB.SetMaxIdleConns(10)
			sqlDB.SetMaxOpenConns(100)
			sqlDB.SetConnMaxLifetime(time.Hour)
		}
	}

	logx.Info("database connected", "driver", cfg.Driver)
	return nil
}

// Close 关闭底层连接（bootstrap 已用 AddResourceTimeout 托管；测试可直调）。
func Close() error {
	if DB != nil {
		sqlDB, err := DB.DB()
		if err != nil {
			return err
		}
		return sqlDB.Close()
	}
	return nil
}

// GetDB 返回全局 *gorm.DB。
func GetDB() *gorm.DB {
	return DB
}
