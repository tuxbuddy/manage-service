// purge.go 保留期清理的分批删除原语（manage-service#98）。
//
// SQLite 单写者：一条无界 DELETE 会长时间持写锁，阻塞心跳/指标上报等全部
// 写路径（40 万行实测持锁 3s，并发写最长等待 3s；同样行数按批删除后最长
// 等待 23ms）。审计域（audit.go）与 metric 原始样本（DeleteSamplesBatch）
// 已各自分批，本文件把同一范式收敛为共享原语供其余保留期清理使用。
package dao

import (
	"context"
	"os"
	"strconv"
	"sync"
	"time"

	"gorm.io/gorm"
)

// 批次大小与批间让出时长可用环境变量调整（大存量首清时放大批次、压测时
// 缩小批次观察锁行为）；包级 var 供测试注入。
var (
	purgeBatchRows  int
	purgeBatchPause time.Duration
	purgeEnvOnce    sync.Once
)

func purgeBatchSettings() (int, time.Duration) {
	purgeEnvOnce.Do(func() {
		purgeBatchRows = 5000
		if raw := os.Getenv("STORAGE_PURGE_BATCH_ROWS"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				purgeBatchRows = n
			}
		}
		purgeBatchPause = 20 * time.Millisecond
		if raw := os.Getenv("STORAGE_PURGE_BATCH_SLEEP_MS"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
				purgeBatchPause = time.Duration(n) * time.Millisecond
			}
		}
	})
	return purgeBatchRows, purgeBatchPause
}

// deleteBatch 在单条语句内选取并删除至多 batch 行。表名、列名和条件均为
// DAO 内部常量，所有外部值使用占位符。时间列需要索引以避免整表扫描。
func deleteBatch(ctx context.Context, db *gorm.DB, table, idColumn, condSQL string,
	batch int, args ...any,
) *gorm.DB {
	// MySQL 不允许 IN 子查询中出现 LIMIT（错误 1235），单表 DELETE 原生支持 LIMIT。
	query := "DELETE FROM " + table + " WHERE " + condSQL + " LIMIT ?"
	if db.Name() != "mysql" {
		// SQLite 未必启用 DELETE LIMIT，PostgreSQL 也需要先按主键选取一批。
		query = "DELETE FROM " + table + " WHERE " + idColumn + " IN (SELECT " +
			idColumn + " FROM " + table + " WHERE " + condSQL + " LIMIT ?)"
	}
	return db.WithContext(ctx).Exec(query, append(append([]any{}, args...), batch)...)
}

// deleteBatched 分批删除 table 中 condSQL 命中的行，批间让出写锁。
func deleteBatched(ctx context.Context, db *gorm.DB, table, idColumn, condSQL string,
	args ...any,
) (int64, error) {
	batch, pause := purgeBatchSettings()
	if batch <= 0 {
		batch = 1 // 防御：注入 0 会让 LIMIT 0 死循环
	}
	var total int64
	for {
		result := deleteBatch(ctx, db, table, idColumn, condSQL, batch, args...)
		if result.Error != nil {
			return total, result.Error
		}
		total += result.RowsAffected
		if result.RowsAffected < int64(batch) {
			return total, nil
		}
		if pause > 0 {
			select {
			case <-ctx.Done():
				return total, ctx.Err()
			case <-time.After(pause):
			}
		}
	}
}

// pauseBetween 批间让出（pluck-then-delete 形态的批次循环用）。
func pauseBetween(ctx context.Context) error {
	_, pause := purgeBatchSettings()
	if pause <= 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(pause):
		return nil
	}
}

// setPurgeBatchForTest 覆盖批次参数（包内测试注入点：先触发 env 一次性读取，
// 再覆盖，避免其它用例先把缓存初始化）。
func setPurgeBatchForTest(rows int, pause time.Duration) {
	purgeBatchSettings()
	purgeBatchRows = rows
	purgeBatchPause = pause
}
