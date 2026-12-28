package db

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/oekit/gormx"
	"github.com/oekit/gormx/postgresdrv"
	"github.com/oekit/gormx/sqlitedrv"
	"github.com/oekit/logx"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"gorm.io/gorm"
	gormLogger "gorm.io/gorm/logger"
	gormutils "gorm.io/gorm/utils"
)

var DB *gorm.DB

// memDBSeq 是进程内内存库命名序号（见 sqliteDSN 的 :memory: 分支）。
var memDBSeq atomic.Uint64

// sqliteMaxOpenConns 是 sqlite 连接池上限。WAL 模式下读写可并发（写仍单写者，
// 由 busy_timeout 排队），池给到 8 足够单机控制面使用；此前固定 1 会把
// 所有请求串行化，是默认部署下的最大延迟放大器。
const sqliteMaxOpenConns = 8

// sqliteDSN 为裸路径 DSN 补上 file: 前缀与性能/稳健性 pragma：
//   - journal_mode(WAL)：默认 rollback journal 下读写互斥，WAL 允许读写并发；
//   - busy_timeout(5000)：默认遇到锁立即报 SQLITE_BUSY，外部工具（sqlite3 CLI、
//     migrate-legacy）会随机失败；
//   - synchronous(NORMAL)：WAL 下的推荐档位，兼顾持久性与写入吞吐；
//   - _txlock=immediate：事务开启即取写锁。
//
// _txlock=immediate 是并发写的关键：事务若"先 SELECT 后 INSERT/UPDATE"，deferred
// 事务会先拿读快照再升级写锁，别处一旦已提交，升级即返回 SQLITE_BUSY_SNAPSHOT——
// busy_timeout 对该错误无效（不能靠等待解决），表现为瞬时 "database is locked"。
// 控制面的 DAO 里这类读后写事务很多（用户/资产/任务），改用 immediate 后写锁在
// 事务开头排队获取，并发写互相等待而不是打死。
//
// 已含 query 参数或 file: 前缀的 DSN 视为调用方显式配置，原样透传。
func sqliteDSN(path string) string {
	if path == "" || strings.HasPrefix(path, "file:") || strings.Contains(path, "?") {
		return path
	}
	// 保留命名内存库与已有共享缓存协议。裸 :memory: 使用单连接，
	// 避免异步通知写回和规则评估并发争用 SQLite 共享缓存表锁。
	// 每次调用用唯一名字命名（memdb-<n>）：同进程多次 Init 得到相互隔离的
	// 内存库，避免测试间数据串扰。
	if strings.Contains(path, ":memory:") {
		n := memDBSeq.Add(1)
		return fmt.Sprintf("file:memdb-%d-%d?mode=memory&cache=shared&_pragma=busy_timeout(5000)&_txlock=immediate", os.Getpid(), n)
	}
	// busy_timeout 必须排在 journal_mode(WAL) 之前：driver 按 DSN 顺序执行
	// pragma，先切 WAL 需要写锁，若 busy_timeout 尚未设置，另一副本正在初始化/
	// 迁移持锁时新连接会立刻 SQLITE_BUSY 失败（多副本并发启动实测）。
	return "file:" + path +
		"?_pragma=busy_timeout(5000)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_txlock=immediate"
}

// gormLoggerOption 控制 GORM 日志：生产（info 及以上）只记录慢 SQL/错误，
// 避免 INFO 级逐条完整 SQL（尤其大 batch INSERT）把日志/IO 放大；debug 模式保留全量 SQL。
// maxLoggedSQLLen 是慢 SQL/错误 SQL 日志中单条语句的最大字节数。批量 INSERT
// 失败时原文可达数 KB~数十 KB（issue #89 实测 4.58MB/2000 条），截断可避免
// 日志写放大反过来拖慢服务。
const maxLoggedSQLLen = 1024

// truncateSQLForLog 截断过长 SQL 并标注原始字节数；不超过上限原样返回。
func truncateSQLForLog(sql string, max int) string {
	if max <= 0 || len(sql) <= max {
		return sql
	}
	return fmt.Sprintf("%s... (truncated, total %d bytes)", sql[:max], len(sql))
}

// truncatingGormLogger 直接实现 gorm logger.Interface（语义对齐 gormx.Logger）：
// 在 Trace 中截断过长 SQL，避免错误/慢查询日志输出完整多行批处理语句，同时
// 保持 caller 为真实 DAO 调用点（多包一层 wrapper 会让 caller 指向本文件）。
type truncatingGormLogger struct {
	log    logx.Logger
	config gormLogger.Config
	maxSQL int
}

func newTruncatingGormLogger(cfg gormLogger.Config, maxSQL int) *truncatingGormLogger {
	return &truncatingGormLogger{log: logx.Delegating("gormx"), config: cfg, maxSQL: maxSQL}
}

func (l *truncatingGormLogger) LogMode(level gormLogger.LogLevel) gormLogger.Interface {
	cp := *l
	cp.config.LogLevel = level
	return &cp
}

func (l *truncatingGormLogger) Info(ctx context.Context, msg string, data ...any) {
	l.log.CtxInfof(ctx, msg, data...)
}

func (l *truncatingGormLogger) Warn(ctx context.Context, msg string, data ...any) {
	l.log.CtxWarnf(ctx, msg, data...)
}

func (l *truncatingGormLogger) Error(ctx context.Context, msg string, data ...any) {
	l.log.CtxErrorf(ctx, msg, data...)
}

func (l *truncatingGormLogger) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	if l.config.LogLevel <= gormLogger.Silent {
		return
	}
	elapsed := time.Since(begin)
	caller := gormutils.FileWithLineNum()
	elapsedMs := float64(elapsed.Nanoseconds()) / 1e6
	emit := func(level gormLogger.LogLevel, msg string, extra ...any) {
		sql, rows := fc()
		fields := make([]any, 0, 8+len(extra))
		fields = append(fields,
			"caller", caller,
			"elapsed_ms", elapsedMs,
			"rows", formatGormRows(rows),
			"sql", truncateSQLForLog(sql, l.maxSQL),
		)
		fields = append(fields, extra...)
		switch level {
		case gormLogger.Error:
			l.log.CtxError(ctx, msg, fields...)
		case gormLogger.Warn:
			l.log.CtxWarn(ctx, msg, fields...)
		default:
			l.log.CtxInfo(ctx, msg, fields...)
		}
	}
	switch {
	case err != nil && l.config.LogLevel >= gormLogger.Error &&
		(!errors.Is(err, gormLogger.ErrRecordNotFound) || !l.config.IgnoreRecordNotFoundError):
		emit(gormLogger.Error, "SQL error", logx.ErrKey, err)
	case elapsed > l.config.SlowThreshold && l.config.SlowThreshold != 0 && l.config.LogLevel >= gormLogger.Warn:
		emit(gormLogger.Warn, "slow SQL", "threshold", l.config.SlowThreshold.String())
	case l.config.LogLevel == gormLogger.Info:
		emit(gormLogger.Info, "SQL")
	}
}

func formatGormRows(rows int64) string {
	if rows == -1 {
		return "-"
	}
	return strconv.FormatInt(rows, 10)
}

func gormLoggerOption() gormx.OpenOption {
	level := gormLogger.Warn
	if conf.GlobalConfig != nil && strings.EqualFold(strings.TrimSpace(conf.GlobalConfig.Log.Level), "debug") {
		level = gormLogger.Info
	}
	return gormx.WithLogger(newTruncatingGormLogger(gormLogger.Config{
		SlowThreshold:             200 * time.Millisecond,
		LogLevel:                  level,
		IgnoreRecordNotFoundError: true,
		Colorful:                  false,
	}, maxLoggedSQLLen))
}

// IsSQLiteBusy 判断错误是否属于 SQLite 写锁竞争。重试前须确认事务未提交。
func IsSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") || strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

// sqlPool 将直接构造的零值配置与 Load 的缺省行为对齐。不能把负值
// 交给 database/sql，否则驱动可能将其解释成无限制。
func sqlPool(cfg *conf.DatabaseConfig) (int, int, error) {
	if cfg.Driver == "sqlite" {
		// 共享内存库无法启用 WAL。两个 immediate 写事务会直接返回
		// SQLITE_LOCKED_SHAREDCACHE，busy_timeout 不生效。由连接池排队，
		// 并常驻同一个连接以保留内容。磁盘库继续使用 WAL 与原连接上限。
		if cfg.DBName == ":memory:" {
			return 1, 1, nil
		}
		return sqliteMaxOpenConns, sqliteMaxOpenConns, nil
	}
	limit := cfg.MaxOpenConns
	if limit == 0 {
		limit = conf.DefaultSQLMaxOpenConns
	}
	if limit < 0 {
		return 0, 0, fmt.Errorf("database.max_open_conns must be positive")
	}
	return limit, min(10, limit), nil
}

// Init 按驱动打开数据库。
// sqlite 走 oekit/gormx/sqlitedrv（纯 Go opt-in，避免与 modernc 双注册 panic）。
// mysql 走 gormx.OpenMySQL（Host/Port fail-fast + 构造期 Ping）。
// postgres 走 oekit/gormx/postgresdrv（DSN 构造期护栏 + 构造期 Ping + 池默认值）。
func Init(cfg *conf.DatabaseConfig) error {
	maxOpen, maxIdle, err := sqlPool(cfg)
	if err != nil {
		return err
	}
	var db *gorm.DB
	switch cfg.Driver {
	case "mysql":
		db, err = gormx.OpenMySQL(gormx.MySQLConfig{
			Host:           cfg.Host,
			Port:           cfg.Port,
			User:           cfg.User,
			Password:       cfg.Password,
			DBName:         cfg.DBName,
			MaxIdleConns:   maxIdle,
			MaxOpenConns:   maxOpen,
			ConnMaxLifeMin: 60,
		}, gormLoggerOption())
	case "postgres":
		db, err = postgresdrv.Open(cfg.DSN(),
			gormx.WithConnectionPool(maxOpen, maxIdle, time.Hour), gormLoggerOption())
	case "sqlite":
		// 多副本并发启动：另一副本可能正持写锁初始化/迁移，建连阶段即使
		// busy_timeout 已提前也可能等超时；对 SQLITE_BUSY 做有界重试，直到
		// 迁移锁释放，避免副本直接退出进入 CrashLoopBackOff。
		dsn := sqliteDSN(cfg.DBName)
		opt := gormx.WithConnectionPool(maxOpen, maxIdle, 0)
		deadline := time.Now().Add(30 * time.Second)
		for {
			db, err = sqlitedrv.Open(dsn, opt, gormLoggerOption())
			if err == nil || !IsSQLiteBusy(err) || time.Now().After(deadline) {
				break
			}
			logx.Warn("sqlite busy on open, retrying", logx.ErrKey, err)
			time.Sleep(200 * time.Millisecond)
		}
	default:
		return fmt.Errorf("unsupported database driver: %s", cfg.Driver)
	}
	if err != nil {
		return fmt.Errorf("failed to connect database: %w", err)
	}

	DB = db

	// SQLite 保留已有的固定连接限制。
	if cfg.Driver == "sqlite" {
		if sqlDB, err := DB.DB(); err == nil {
			sqlDB.SetMaxOpenConns(maxOpen)
			sqlDB.SetMaxIdleConns(maxIdle)
		}
	}

	logx.Info("database connected", "driver", cfg.Driver, "max_open_conns", maxOpen, "max_idle_conns", maxIdle)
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
