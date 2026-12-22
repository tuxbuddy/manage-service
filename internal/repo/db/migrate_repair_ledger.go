package db

import (
	"time"

	"gorm.io/gorm/clause"
)

// 一次性旧数据修复台账（cleanOrphanAgentAssets / backfillMetricTSUnix）。
//
// RepairData 在每次启动（MIGRATION_MODE=auto）都会执行；其中这两项属于升级
// 遗留数据的一次性清理/回填——当前删除路径已级联清理（AgentRepository.Delete），
// 新增采样行由 BeforeCreate 填充 ts_unix。在千万行级 SQLite 库上它们每次都
// 要全表扫描数秒到分钟，曾让启动耗时超过 liveness 窗口：进程被杀、迁移锁
// 租约残留，进而长时间 CrashLoop（2026-12-22 prod-home 20 环境事故）。完成后
// 将修复名记入本表，后续启动直接跳过。
//
// 基础设施表（与 schema_migration_locks 同列）：不进 schemaModels，skip 模式
// 的只读校验不要求它存在。
type schemaDataRepair struct {
	Name       string    `gorm:"size:128;primaryKey"`
	FinishedAt time.Time `gorm:"not null"`
}

func (schemaDataRepair) TableName() string { return "schema_data_repairs" }

// repairRecorded 查询一次性修复是否已完成；台账表不存在视为未完成。
func repairRecorded(name string) (bool, error) {
	if !DB.Migrator().HasTable(&schemaDataRepair{}) {
		return false, nil
	}
	var n int64
	if err := DB.Model(&schemaDataRepair{}).Where("name = ?", name).Count(&n).Error; err != nil {
		return false, err
	}
	return n > 0, nil
}

// recordRepair 记录一次性修复完成：先建表（幂等），插入撞唯一键时忽略。
func recordRepair(name string) error {
	if err := DB.Migrator().AutoMigrate(&schemaDataRepair{}); err != nil {
		return err
	}
	row := &schemaDataRepair{Name: name, FinishedAt: time.Now().UTC()}
	return DB.Clauses(clause.OnConflict{DoNothing: true}).Create(row).Error
}
