package db

import (
	"errors"
	"fmt"
	"os"
	"time"

	"gorm.io/gorm"
)

// 迁移锁（issue #26 判据 2：并发迁移互斥）。
//
// 多副本同时启动会并发 AutoMigrate 与数据修复（改表名 / 删幽灵行），行为
// 未定义。这里用「租约锁表」做跨副本 single-flight，语义对齐本仓既有的
// repository_control_lease 模式（条件更新 CAS + 到期可接管）：
//
//   - schema_migration_locks 单行（id=1），条件更新抢占：
//     UPDATE ... WHERE id=1 AND expires_unix <= now —— 行锁串行化并发抢占，
//     先到者写入未来过期时刻，后到者 WHERE 不再命中 ⇒ 0 行受影响；
//   - 过期时刻存 unix 秒（BIGINT 绝对时间戳）而非 DATETIME：跨副本时区 /
//     驱动时间格式差异不影响比较，避免锁被误判提前过期；
//   - 持有者崩溃 ⇒ 租约到期后被其他副本接管（与 lease 表同语义）；
//   - 释放按 holder 条件更新，过期被接管后旧持有者的迟到释放不会误伤新持有者。
//
// 锁表本身在首次 acquire 时创建（AutoMigrate 幂等 + 竞态重试），sqlite 的
// 单写者特性也只是让这条路径更串行，不改变语义。
const (
	migrationLockRowID = 1
)

// 锁参数（变量而非常量，便于测试缩短等待）。
var (
	// migrationLockTTL 租约时长：须大于正常迁移耗时（本仓 ~60 张表，
	// 秒级），又不能太长 —— 持有者崩溃后其他实例要等它到期才能接管。
	migrationLockTTL = 10 * time.Minute
	// migrationLockTimeout 单次 acquire 的最长等待：超过即失败上抛
	// （启动失败优于并发迁移）。小于 TTL：租约被占时快速失败，
	// 由运维/下一次重启重试，而不是无限挂起。
	migrationLockTimeout = 60 * time.Second
	// migrationLockPoll 轮询间隔。
	migrationLockPoll = 200 * time.Millisecond
)

// migrationLockRow 是锁表单行模型（基础设施表，不进领域模型清单
// schemaModels —— 只读校验不需要它，skip 模式下也允许不存在）。
type migrationLockRow struct {
	ID int64 `gorm:"primaryKey"`
	// Holder 持有者标识（hostname-pid-nano），释放时条件匹配。
	Holder string `gorm:"size:128;not null"`
	// ExpiresUnix 租约到期时刻（unix 秒）；<= now 即空闲可抢占。
	ExpiresUnix int64 `gorm:"not null;default:0"`
	// AcquiredUnix 抢占时刻（unix 秒），仅供排查。
	AcquiredUnix int64 `gorm:"not null;default:0"`
}

func (migrationLockRow) TableName() string { return "schema_migration_locks" }

// acquireMigrationLock 抢占迁移锁；成功返回 release（幂等保护：只释放
// 自己持有的锁）。等待超过 migrationLockTimeout 返回错误。
func acquireMigrationLock() (release func(), err error) {
	if err := ensureMigrationLockTable(); err != nil {
		return nil, err
	}
	if err := ensureMigrationLockRow(); err != nil {
		return nil, err
	}
	holder := newMigrationHolder()
	deadline := time.Now().Add(migrationLockTimeout)
	for {
		now := time.Now().Unix()
		res := DB.Model(&migrationLockRow{}).
			Where("id = ? AND expires_unix <= ?", migrationLockRowID, now).
			Updates(map[string]any{
				"holder":        holder,
				"expires_unix":  now + int64(migrationLockTTL/time.Second),
				"acquired_unix": now,
			})
		if res.Error != nil {
			return nil, fmt.Errorf("claim migration lock: %w", res.Error)
		}
		if res.RowsAffected == 1 {
			return func() { releaseMigrationLock(holder) }, nil
		}
		// 0 行 = 被其他副本持有（租约未到期）；等到期接管或超时失败。
		if time.Now().After(deadline) {
			return nil, fmt.Errorf(
				"timeout waiting for migration lock (held by another instance; "+
					"waited %s, lease TTL %s)", migrationLockTimeout, migrationLockTTL)
		}
		time.Sleep(migrationLockPoll)
	}
}

// releaseMigrationLock 按 holder 条件释放：锁已过期被他人接管时本操作
// 匹配不到行（holder 不同），不会误释放新持有者的锁。
func releaseMigrationLock(holder string) {
	_ = DB.Model(&migrationLockRow{}).
		Where("id = ? AND holder = ?", migrationLockRowID, holder).
		Update("expires_unix", time.Now().Unix()).Error
}

// pgMigrationLockAdvisoryKey 是 PostgreSQL 事务级 advisory lock 的固定键，
// 用于串行化多副本首次建 schema_migration_locks（PG 并发 CREATE TABLE 会
// 在 pg_class 唯一索引上报 duplicate key ERROR，虽然重试可恢复但会刷错误日志）。
const pgMigrationLockAdvisoryKey int64 = 0x6d69677261

// ensureMigrationLockTable 建锁表（幂等 + 并发竞态重试）：多副本首次同时
// 启动时 CREATE 可能撞「already exists」，AutoMigrate 幂等 ⇒ 重试即可。
// PostgreSQL 用事务级 advisory lock 让并发建表排队，避免刷 ERROR 日志
// （advisory xact lock 绑定当前事务连接，提交/回滚自动释放）。
func ensureMigrationLockTable() error {
	var err error
	if DB.Name() == "postgres" {
		for i := 0; i < 5; i++ {
			err = DB.Transaction(func(tx *gorm.DB) error {
				if lockErr := tx.Exec("SELECT pg_advisory_xact_lock(?)", pgMigrationLockAdvisoryKey).Error; lockErr != nil {
					return lockErr
				}
				return tx.Migrator().AutoMigrate(&migrationLockRow{})
			})
			if err == nil {
				return nil
			}
			time.Sleep(100 * time.Millisecond)
		}
		return fmt.Errorf("create migration lock table: %w", err)
	}
	for i := 0; i < 5; i++ {
		if err = DB.Migrator().AutoMigrate(&migrationLockRow{}); err == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("create migration lock table: %w", err)
}

// ensureMigrationLockRow 确保锁行存在（id=1）；并发插入撞唯一键时
// 视为成功（对方已把行建好）。
func ensureMigrationLockRow() error {
	// 先查后插：常规重启路径锁行已存在，直接返回；避免盲目 INSERT 撞唯一键
	// 时被 GORM 日志记成 ERROR（部分驱动不翻译 ErrDuplicatedKey，且日志先于
	// 兜底判断输出）。并发首次启动仍由唯一键兜底。
	var n int64
	if err := DB.Model(&migrationLockRow{}).
		Where("id = ?", migrationLockRowID).Count(&n).Error; err == nil && n > 0 {
		return nil
	}
	row := &migrationLockRow{ID: migrationLockRowID, Holder: "", ExpiresUnix: 0}
	err := DB.Create(row).Error
	if err == nil {
		return nil
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return nil
	}
	// 部分驱动不翻译重复键错误：回查行是否存在兜底。
	if cerr := DB.Model(&migrationLockRow{}).
		Where("id = ?", migrationLockRowID).Count(&n).Error; cerr == nil && n > 0 {
		return nil
	}
	return fmt.Errorf("create migration lock row: %w", err)
}

// newMigrationHolder 生成持有者标识：hostname+pid 区分实例，纳秒戳保证
// 同实例连续两次 acquire 不复用（释放条件匹配依赖其唯一性）。
func newMigrationHolder() string {
	host, _ := os.Hostname()
	return fmt.Sprintf("%s-%d-%d", host, os.Getpid(), time.Now().UnixNano())
}
