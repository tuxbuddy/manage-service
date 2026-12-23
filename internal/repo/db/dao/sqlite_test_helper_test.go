package dao

import (
	"testing"

	"github.com/oekit/gormx"
	"github.com/oekit/gormx/sqlitedrv"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// openTestSQLite 用 oekit/gormx/sqlitedrv 打开测试 SQLite（与生产同一驱动入口），
// 静默 gormx 默认日志并给共享内存库保留并发连接。
func openTestSQLite(t testing.TB, dsn string) (*gorm.DB, error) {
	t.Helper()
	db, err := sqlitedrv.Open(dsn,
		gormx.WithConnectionPool(8, 2, 0),
		gormx.WithLogger(gormlogger.Discard))
	if err != nil {
		return nil, err
	}
	pool, err := db.DB()
	if err != nil {
		return nil, err
	}
	// 同名共享内存库会一直保留到最后一个连接关闭。隔离 -count 多轮执行。
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close SQLite test pool: %v", err)
		}
	})
	return db, nil
}
