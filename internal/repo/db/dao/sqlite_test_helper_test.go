package dao

import (
	"github.com/oekit/gormx"
	"github.com/oekit/gormx/sqlitedrv"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// openTestSQLite 用 oekit/gormx/sqlitedrv 打开测试 SQLite（与生产同一驱动入口），
// 静默 gormx 默认日志并给共享内存库保留并发连接。
func openTestSQLite(dsn string) (*gorm.DB, error) {
	return sqlitedrv.Open(dsn,
		gormx.WithConnectionPool(8, 2, 0),
		gormx.WithLogger(gormlogger.Discard))
}
