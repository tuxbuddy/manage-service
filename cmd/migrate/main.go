// Package main 是显式迁移入口（issue #26 判据 4：prod 由运维显式执行迁移）。
//
// 生产部署 SERVER_MODE=release 时启动期不跑迁移（MIGRATION_MODE=skip，
// 启动只做只读 schema 校验）；schema 变更窗口由运维单独执行：
//
//	make migrate          # 或 go run ./cmd/migrate
//
// 与启动路径共用 db.Migrate：跨副本迁移锁 + schema 阶段（DDL）+
// 数据修复阶段（DML），幂等可重跑，中断后再次执行即可续上。
package main

import (
	"log"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
)

func main() {
	cfg, err := conf.Load()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	conf.GlobalConfig = cfg
	if err := db.Init(&cfg.Database); err != nil {
		log.Fatalf("init database: %v", err)
	}
	defer func() { _ = db.Close() }()
	if err := db.Migrate(); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	log.Println("✓ migration completed (schema + data repair)")
}
