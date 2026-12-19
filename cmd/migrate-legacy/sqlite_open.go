package main

import (
	"database/sql"

	"github.com/oekit/gormx"
	"github.com/oekit/gormx/sqlitedrv"
	gormlogger "gorm.io/gorm/logger"
)

// openSQLite 走 oekit/gormx 的 SQLite 统一驱动入口打开旧库（只读场景），
// 同时完成 database/sql 的 "sqlite" 驱动注册（sqlitedrv 依赖的纯 Go 驱动 init）。
func openSQLite(path string) (*sql.DB, error) {
	gormDB, err := sqlitedrv.Open(path,
		gormx.WithConnectionPool(4, 2, 0),
		gormx.WithLogger(gormlogger.Discard))
	if err != nil {
		return nil, err
	}
	return gormDB.DB()
}

// openMySQL 走 oekit/gormx.OpenMySQLDSN 打开旧库（DSN 直传），避免迁移工具
// 直接 import go-sql-driver/mysql；返回底层 *sql.DB 以复用既有查询代码。
func openMySQL(dsn string) (*sql.DB, error) {
	gormDB, err := gormx.OpenMySQLDSN(dsn,
		gormx.WithConnectionPool(4, 2, 0),
		gormx.WithLogger(gormlogger.Discard))
	if err != nil {
		return nil, err
	}
	return gormDB.DB()
}
