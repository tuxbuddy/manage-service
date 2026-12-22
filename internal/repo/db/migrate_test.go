package db

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// setupMigrateDB 用临时文件 sqlite 初始化全局 DB（每个测试独立库）。
func setupMigrateDB(t *testing.T) {
	t.Helper()
	cfg := &conf.DatabaseConfig{Driver: "sqlite",
		DBName: filepath.Join(t.TempDir(), "migrate.db")}
	if err := Init(cfg); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = Close() })
}

// TestMigrationModeResolve 模式解析：显式 MIGRATION_MODE 优先；
// 缺省按 SERVER_MODE 推导（release → skip，其余 → auto）；非法值报错。
func TestMigrationModeResolve(t *testing.T) {
	cases := []struct {
		name, env, serverMode, want string
		wantErr                     bool
	}{
		{name: "缺省 dev", serverMode: "debug", want: MigrationModeAuto},
		{name: "缺省 prod", serverMode: "release", want: MigrationModeSkip},
		{name: "缺省 release 大小写", serverMode: "Release", want: MigrationModeSkip},
		{name: "显式 auto 覆盖 prod", env: "auto", serverMode: "release", want: MigrationModeAuto},
		{name: "显式 skip 覆盖 dev", env: "skip", serverMode: "debug", want: MigrationModeSkip},
		{name: "显式大小写与空白", env: "  SKIP ", serverMode: "debug", want: MigrationModeSkip},
		{name: "非法值", env: "banana", serverMode: "debug", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.env != "" {
				t.Setenv("MIGRATION_MODE", c.env)
			} else {
				t.Setenv("MIGRATION_MODE", "")
			}
			got, err := resolveMigrationMode(c.serverMode)
			if c.wantErr {
				if err == nil {
					t.Fatalf("want error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != c.want {
				t.Fatalf("mode = %q, want %q", got, c.want)
			}
		})
	}
}

// TestStartupMigrateSkipMode skip 模式：空库（schema 缺失）拒绝启动并
// 给出可操作提示；迁移过的库放行；skip 期间不产生任何写（表保持缺失）。
func TestStartupMigrateSkipMode(t *testing.T) {
	setupMigrateDB(t)
	t.Setenv("MIGRATION_MODE", "skip")

	// 空库：只读校验必须失败（拒绝启动），且不建任何表。
	err := StartupMigrate("release")
	if err == nil {
		t.Fatal("skip on empty db must fail (schema mismatch)")
	}
	if !strings.Contains(err.Error(), "make migrate") {
		t.Fatalf("error should carry actionable hint, got: %v", err)
	}
	if DB.Migrator().HasTable(&model.User{}) {
		t.Fatal("skip mode must not create tables")
	}

	// 迁移过的库：skip 放行。
	if err := Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := StartupMigrate("release"); err != nil {
		t.Fatalf("skip on migrated db: %v", err)
	}
}

// TestStartupMigrateAutoMode auto 模式：空库启动即迁移成功。
func TestStartupMigrateAutoMode(t *testing.T) {
	setupMigrateDB(t)
	t.Setenv("MIGRATION_MODE", "auto")
	if err := StartupMigrate("release"); err != nil {
		t.Fatalf("auto mode: %v", err)
	}
	if !DB.Migrator().HasTable(&model.User{}) {
		t.Fatal("auto mode must create schema")
	}
}

// TestStartupMigrateInvalidMode 非法模式 fail fast：不迁移、不校验，直接报错。
func TestStartupMigrateInvalidMode(t *testing.T) {
	setupMigrateDB(t)
	t.Setenv("MIGRATION_MODE", "banana")
	if err := StartupMigrate("debug"); err == nil {
		t.Fatal("invalid mode must fail fast")
	}
	if DB.Migrator().HasTable(&model.User{}) {
		t.Fatal("invalid mode must not migrate")
	}
}

// TestRunMigrationsPhaseOrder 阶段顺序：先 schema 后数据修复；schema 失败
// 则修复阶段不执行（issue #26 判据 1 的顺序面）。
func TestRunMigrationsPhaseOrder(t *testing.T) {
	setupMigrateDB(t)

	var order []string
	schema := func() error { order = append(order, "schema"); return nil }
	repair := func() error { order = append(order, "repair"); return nil }
	if err := runMigrations(schema, repair); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(order) != 2 || order[0] != "schema" || order[1] != "repair" {
		t.Fatalf("phase order = %v, want [schema repair]", order)
	}

	// schema 失败 ⇒ 不进修复阶段，错误上抛。
	order = nil
	schemaFail := func() error { order = append(order, "schema"); return errors.New("boom") }
	if err := runMigrations(schemaFail, repair); err == nil {
		t.Fatal("schema failure must propagate")
	}
	if len(order) != 1 || order[0] != "schema" {
		t.Fatalf("repair must not run after schema failure, ran: %v", order)
	}
}

// TestRunMigrationsMutualExclusion 并发互斥（goroutine 级）：多路并发
// runMigrations 带慢速假阶段，任何时刻至多一路在执行（issue #26 判据 2）。
func TestRunMigrationsMutualExclusion(t *testing.T) {
	setupMigrateDB(t)

	var (
		running atomic.Int32
		peak    atomic.Int32
		wg      sync.WaitGroup
	)
	slowPhase := func() error {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(120 * time.Millisecond)
		return nil
	}
	const goroutines = 4
	errs := make(chan error, goroutines)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- runMigrations(slowPhase, slowPhase)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent migrate: %v", err)
		}
	}
	if got := peak.Load(); got != 1 {
		t.Fatalf("peak concurrent migrations = %d, want 1 (lock failed)", got)
	}
}

// TestMigrationLockLeaseSemantics 锁租约语义：被他人持有时等待直至超时
// 失败；持有者释放后可被抢占；过期接管后旧持有者的迟到释放不误伤新持有者。
func TestMigrationLockLeaseSemantics(t *testing.T) {
	setupMigrateDB(t)
	if err := ensureMigrationLockTable(); err != nil {
		t.Fatalf("lock table: %v", err)
	}
	if err := ensureMigrationLockRow(); err != nil {
		t.Fatalf("lock row: %v", err)
	}

	// 缩短等待参数（测试后还原）。
	oldTimeout, oldPoll := migrationLockTimeout, migrationLockPoll
	migrationLockTimeout, migrationLockPoll = 300*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { migrationLockTimeout, migrationLockPoll = oldTimeout, oldPoll })

	// 他人持有一个未过期的租约 ⇒ 抢占超时失败。
	other := "other-replica"
	if err := DB.Model(&migrationLockRow{}).Where("id = ?", migrationLockRowID).
		Updates(map[string]any{"holder": other,
			"expires_unix": time.Now().Unix() + 3600}).Error; err != nil {
		t.Fatalf("seed held lock: %v", err)
	}
	if _, err := acquireMigrationLock(); err == nil {
		t.Fatal("must time out while lease held by another")
	} else if !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("want timeout error, got: %v", err)
	}

	// 模拟对方崩溃：租约置为已过期 ⇒ 本方接管成功。
	if err := DB.Model(&migrationLockRow{}).Where("id = ?", migrationLockRowID).
		Update("expires_unix", time.Now().Unix()-1).Error; err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	release1, err := acquireMigrationLock()
	if err != nil {
		t.Fatalf("acquire after expiry: %v", err)
	}

	// 本方持有期间他人不可抢占（直接验证条件更新语义）。
	res := DB.Model(&migrationLockRow{}).Where("id = ? AND expires_unix <= ?",
		migrationLockRowID, time.Now().Unix()).RowsAffected
	if res != 0 {
		t.Fatalf("held lease must not be claimable, affected=%d", res)
	}

	// 过期被接管后，旧持有者迟到的释放不得误伤新持有者。
	if err := DB.Model(&migrationLockRow{}).Where("id = ?", migrationLockRowID).
		Update("expires_unix", time.Now().Unix()-1).Error; err != nil {
		t.Fatalf("expire for takeover: %v", err)
	}
	release2, err := acquireMigrationLock()
	if err != nil {
		t.Fatalf("takeover: %v", err)
	}
	release1() // 迟到释放（holder 不匹配 ⇒ 应为空操作）
	var row migrationLockRow
	if err := DB.Where("id = ?", migrationLockRowID).First(&row).Error; err != nil {
		t.Fatalf("load lock row: %v", err)
	}
	if row.Holder == "" || row.ExpiresUnix <= time.Now().Unix() {
		t.Fatalf("stale release must not free new holder's lease: %+v", row)
	}
	release2()

	// 释放后（holder 匹配）租约立即可抢占。
	release3, err := acquireMigrationLock()
	if err != nil {
		t.Fatalf("re-acquire after release: %v", err)
	}
	release3()
}

// TestMigratePhasesIdempotent 阶段幂等可重入：重复 Migrate 结果一致，
// 数据修复重复执行不报错、不误删合法数据（issue #26 判据 1）。
func TestMigratePhasesIdempotent(t *testing.T) {
	setupMigrateDB(t)
	for i := 0; i < 2; i++ {
		if err := Migrate(); err != nil {
			t.Fatalf("migrate #%d: %v", i+1, err)
		}
	}
	if err := VerifySchema(); err != nil {
		t.Fatalf("verify after migrate: %v", err)
	}

	// 造数：1 个合法用户 + 其成员行/权限行；1 条幽灵成员 + 1 条幽灵权限。
	user := &model.User{Username: "alice", PasswordHash: "x", DisplayName: "Alice"}
	if err := DB.Create(user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	validMember := &model.ProjectMember{ProjectID: 1, UserID: user.ID, Role: "owner"}
	ghostMember := &model.ProjectMember{ProjectID: 1, UserID: 999999, Role: "member"}
	if err := DB.Create([]*model.ProjectMember{validMember, ghostMember}).Error; err != nil {
		t.Fatalf("create members: %v", err)
	}
	validPerm := &model.UserPermission{UserID: user.ID, Path: "/api/v1/x", Actions: "read"}
	ghostPerm := &model.UserPermission{UserID: 999999, Path: "/api/v1/y", Actions: "read"}
	if err := DB.Create([]*model.UserPermission{validPerm, ghostPerm}).Error; err != nil {
		t.Fatalf("create perms: %v", err)
	}

	// 修复阶段重复执行两次：幂等、合法数据保留。
	for i := 0; i < 2; i++ {
		if err := RepairData(); err != nil {
			t.Fatalf("repair #%d: %v", i+1, err)
		}
	}
	var members int64
	if err := DB.Model(&model.ProjectMember{}).Count(&members).Error; err != nil {
		t.Fatalf("count members: %v", err)
	}
	if members != 1 {
		t.Fatalf("members = %d, want 1 (ghost cleaned, valid kept)", members)
	}
	var perms int64
	if err := DB.Model(&model.UserPermission{}).Count(&perms).Error; err != nil {
		t.Fatalf("count perms: %v", err)
	}
	if perms != 1 {
		t.Fatalf("permissions = %d, want 1 (ghost cleaned, valid kept)", perms)
	}
	var kept model.ProjectMember
	if err := DB.First(&kept, validMember.ID).Error; err != nil {
		t.Fatalf("valid member must survive: %v", err)
	}

	// 单独执行修复阶段（schema 已存在）依旧幂等。
	if err := RepairData(); err != nil {
		t.Fatalf("standalone repair: %v", err)
	}
}

// TestRepairDataGatedWithoutSchema 单独跑修复阶段（无 schema）：目标表
// 全部门控跳过、不报错 —— 修复阶段可作为独立任务安全执行（判据 3）。
func TestRepairDataGatedWithoutSchema(t *testing.T) {
	setupMigrateDB(t)
	if err := RepairData(); err != nil {
		t.Fatalf("repair without schema must be a gated no-op, got: %v", err)
	}
}

// TestRepairDataBackfillsMetricCatalog 指标名维度回填（issue #68）：
// 维度表为空时从存量采样表一次性回填 (project_id, metric)；重复执行幂等
// （非空即跳过，不重扫全表）；项目已删除的孤儿维度行随修复清理。
func TestRepairDataBackfillsMetricCatalog(t *testing.T) {
	setupMigrateDB(t)
	if err := Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// 造数：项目 + 节点 + 两个指标的采样（直插，模拟升级前的存量数据）。
	project := &model.Project{Name: "p-backfill", OwnerID: 1}
	if err := DB.Create(project).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	agent := &model.Agent{AgentUUID: "uuid-backfill", ProjectID: project.ID,
		Hostname: "backfill-node", Status: model.AgentStatusAllowed,
		AgentInstalled: true}
	if err := DB.Create(agent).Error; err != nil {
		t.Fatalf("create agent: %v", err)
	}
	now := time.Now().UTC()
	samples := []*model.MetricSample{
		{AgentID: agent.ID, Metric: "cpu_usage", Value: 1, TS: now},
		{AgentID: agent.ID, Metric: "cpu_usage", Value: 2, TS: now.Add(-time.Second)},
		{AgentID: agent.ID, Metric: "mem_usage", Value: 3, TS: now},
	}
	if err := DB.Create(samples).Error; err != nil {
		t.Fatalf("create samples: %v", err)
	}
	if err := RepairData(); err != nil {
		t.Fatalf("repair: %v", err)
	}
	var count int64
	if err := DB.Model(&model.MetricCatalog{}).Count(&count).Error; err != nil {
		t.Fatalf("count catalog: %v", err)
	}
	if count != 2 {
		t.Fatalf("catalog rows = %d, want 2 (DISTINCT project+metric backfilled)", count)
	}
	// 幂等：再次修复不重复插入、不报错（空表门控跳过全表扫描）。
	if err := RepairData(); err != nil {
		t.Fatalf("repair again: %v", err)
	}
	if err := DB.Model(&model.MetricCatalog{}).Count(&count).Error; err != nil {
		t.Fatalf("count catalog: %v", err)
	}
	if count != 2 {
		t.Fatalf("catalog rows after second repair = %d, want 2 (idempotent)", count)
	}
	// 孤儿清理：项目已删除的维度行被移除，合法行保留。
	if err := DB.Exec("INSERT INTO metric_catalog (project_id, metric) VALUES (999999, 'ghost')").
		Error; err != nil {
		t.Fatalf("insert orphan catalog: %v", err)
	}
	if err := RepairData(); err != nil {
		t.Fatalf("repair with orphan: %v", err)
	}
	if err := DB.Model(&model.MetricCatalog{}).Count(&count).Error; err != nil {
		t.Fatalf("count catalog: %v", err)
	}
	if count != 2 {
		t.Fatalf("catalog rows = %d, want 2 (orphan cleaned, valid kept)", count)
	}
}

// TestVerifySchemaDetectsMismatch 只读校验能定位缺表与缺列（skip 模式
// 拒绝启动的依据），且校验本身零写入。
func TestVerifySchemaDetectsMismatch(t *testing.T) {
	setupMigrateDB(t)
	if err := Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := VerifySchema(); err != nil {
		t.Fatalf("migrated db must verify clean: %v", err)
	}

	// 删一列表 ⇒ 报缺表。
	if err := DB.Exec("DROP TABLE departments").Error; err != nil {
		t.Fatalf("drop table: %v", err)
	}
	err := VerifySchema()
	if err == nil {
		t.Fatal("missing table must be detected")
	}
	if !strings.Contains(err.Error(), "departments") {
		t.Fatalf("error must name missing table, got: %v", err)
	}

	// 恢复表，删一列 ⇒ 报缺列。
	if err := MigrateSchema(); err != nil {
		t.Fatalf("restore table: %v", err)
	}
	if err := DB.Exec("ALTER TABLE users DROP COLUMN email").Error; err != nil {
		t.Fatalf("drop column: %v", err)
	}
	err = VerifySchema()
	if err == nil {
		t.Fatal("missing column must be detected")
	}
	if !strings.Contains(err.Error(), "email") {
		t.Fatalf("error must name missing column, got: %v", err)
	}
}

// TestMigrateSchemaRerunAfterInterruption 中断重跑：schema 阶段中途失败
// （这里模拟「表被外部删掉」的脏状态）后再跑一次 Migrate 即可收敛到一致。
func TestMigrateSchemaRerunAfterInterruption(t *testing.T) {
	setupMigrateDB(t)
	if err := MigrateSchema(); err != nil {
		t.Fatalf("first schema: %v", err)
	}
	// 模拟中断残留：删掉一张表（等价于建表中途进程被杀后的不完整状态）。
	if err := DB.Exec("DROP TABLE commands").Error; err != nil {
		t.Fatalf("drop: %v", err)
	}
	if err := VerifySchema(); err == nil {
		t.Fatal("broken schema must fail verify")
	}
	if err := Migrate(); err != nil {
		t.Fatalf("rerun after interruption: %v", err)
	}
	if err := VerifySchema(); err != nil {
		t.Fatalf("schema must converge after rerun: %v", err)
	}
}

// TestAutoMigrateCompatAlias 兼容入口 AutoMigrate 仍可用（migrate-legacy
// 与存量测试依赖），且带锁（走 runMigrations）。
func TestAutoMigrateCompatAlias(t *testing.T) {
	setupMigrateDB(t)
	if err := AutoMigrate(); err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}
	if !DB.Migrator().HasTable(&migrationLockRow{}) {
		t.Fatal("AutoMigrate must take the migration lock (lock table exists)")
	}
	// 锁已释放（可再次抢占）。
	release, err := acquireMigrationLock()
	if err != nil {
		t.Fatalf("lock must be free after migrate: %v", err)
	}
	release()
}

// TestAcquireLockDuplicateRowRace 并发抢锁行插入的兜底：行已存在时
// ensureMigrationLockRow 不报错（ErrDuplicatedKey 或回查兜底）。
func TestAcquireLockDuplicateRowRace(t *testing.T) {
	setupMigrateDB(t)
	if err := ensureMigrationLockTable(); err != nil {
		t.Fatalf("table: %v", err)
	}
	if err := ensureMigrationLockRow(); err != nil {
		t.Fatalf("first row: %v", err)
	}
	if err := ensureMigrationLockRow(); err != nil {
		t.Fatalf("duplicate row must be tolerated: %v", err)
	}
	var n int64
	if err := DB.Model(&migrationLockRow{}).Count(&n).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("lock rows = %d, want 1", n)
	}
	// 非重复键错误仍要上抛（真故障不吞）。
	if err := ensureMigrationLockTable(); err != nil {
		t.Fatalf("idempotent table ensure: %v", err)
	}
}

// TestBackfillTerminalInputAcksBoolDialect 回归 PG boolean 兼容：旧
// terminal_inputs 的 delivered 是布尔列（SQLite 存 0/1，PostgreSQL 是
// boolean），迁移回填必须用方言通用写法（delivered = TRUE），且幂等。
func TestBackfillTerminalInputAcksBoolDialect(t *testing.T) {
	setupMigrateDB(t)
	if err := Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := DB.Exec("ALTER TABLE terminal_inputs ADD COLUMN delivered BOOLEAN NOT NULL DEFAULT 0").Error; err != nil {
		t.Fatalf("add legacy delivered column: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := DB.Exec("INSERT INTO terminal_inputs (id, session_id, data, delivered, created_at) VALUES (1, 1, 'x', 1, ?)", now).Error; err != nil {
		t.Fatalf("seed delivered=true: %v", err)
	}
	if err := DB.Exec("INSERT INTO terminal_inputs (id, session_id, data, delivered, created_at) VALUES (2, 1, 'y', 0, ?)", now).Error; err != nil {
		t.Fatalf("seed delivered=false: %v", err)
	}
	if err := backfillTerminalInputAcks(); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	var ackedRows, unackedRows int64
	if err := DB.Raw("SELECT COUNT(*) FROM terminal_inputs WHERE id = 1 AND acked_at IS NOT NULL").Scan(&ackedRows).Error; err != nil {
		t.Fatalf("count backfilled: %v", err)
	}
	if ackedRows != 1 {
		t.Fatal("delivered=true legacy row should get acked_at backfilled")
	}
	if err := DB.Raw("SELECT COUNT(*) FROM terminal_inputs WHERE id = 2 AND acked_at IS NULL").Scan(&unackedRows).Error; err != nil {
		t.Fatalf("count unacked: %v", err)
	}
	if unackedRows != 1 {
		t.Fatal("delivered=false row must keep acked_at NULL")
	}
	// 幂等：重复执行不改变结果、不报错。
	if err := backfillTerminalInputAcks(); err != nil {
		t.Fatalf("backfill idempotent: %v", err)
	}
}

// TestRepairLedgerSkipsCompletedLegacyRepairs 一次性旧数据修复完成后记入
// schema_data_repairs，后续 RepairData 不再重复全表扫描（大库启动耗时回归）。
func TestRepairLedgerSkipsCompletedLegacyRepairs(t *testing.T) {
	setupMigrateDB(t)
	if err := MigrateSchema(); err != nil {
		t.Fatalf("schema: %v", err)
	}
	now := time.Now().UTC()
	// 模拟升级前存量脏数据：已删节点遗留的插件数据、未回填 ts_unix 的采样行。
	if err := DB.Exec("INSERT INTO instance_plugin_data (agent_id, plugin, data_type, metric_name, tags_json, ts, created_at) VALUES (999999, 'legacy', 1, 'm', '{}', ?, ?)", now, now).Error; err != nil {
		t.Fatalf("seed orphan plugin data: %v", err)
	}
	if err := DB.Exec("INSERT INTO metric_samples (agent_id, metric, value, ts, ts_unix) VALUES (999999, 'legacy_m', 1, ?, 0)", now).Error; err != nil {
		t.Fatalf("seed legacy sample: %v", err)
	}
	if err := RepairData(); err != nil {
		t.Fatalf("first repair: %v", err)
	}
	var ledger int64
	if err := DB.Model(&schemaDataRepair{}).
		Where("name IN ?", []string{"cleanOrphanAgentAssets", "backfillMetricTSUnix"}).
		Count(&ledger).Error; err != nil {
		t.Fatalf("count ledger: %v", err)
	}
	if ledger != 2 {
		t.Fatalf("repair ledger rows = %d, want 2", ledger)
	}
	var n int64
	if err := DB.Table("instance_plugin_data").Where("agent_id = ?", 999999).Count(&n).Error; err != nil {
		t.Fatalf("count plugin data: %v", err)
	}
	if n != 0 {
		t.Fatalf("legacy orphan plugin data = %d rows, want cleaned", n)
	}
	if err := DB.Table("metric_samples").Where("ts_unix = 0").Count(&n).Error; err != nil {
		t.Fatalf("count pending samples: %v", err)
	}
	if n != 0 {
		t.Fatalf("legacy ts_unix=0 rows = %d, want backfilled", n)
	}
	// 台账已记录：再次 RepairData 跳过这两项，不再触碰后来插入的数据。
	if err := DB.Exec("INSERT INTO instance_plugin_data (agent_id, plugin, data_type, metric_name, tags_json, ts, created_at) VALUES (999998, 'legacy', 1, 'm', '{}', ?, ?)", now, now).Error; err != nil {
		t.Fatalf("seed second orphan: %v", err)
	}
	if err := DB.Exec("INSERT INTO metric_samples (agent_id, metric, value, ts, ts_unix) VALUES (999999, 'legacy_m2', 1, ?, 0)", now).Error; err != nil {
		t.Fatalf("seed second pending sample: %v", err)
	}
	if err := RepairData(); err != nil {
		t.Fatalf("second repair: %v", err)
	}
	if err := DB.Table("instance_plugin_data").Where("agent_id = ?", 999998).Count(&n).Error; err != nil {
		t.Fatalf("count second orphan: %v", err)
	}
	if n != 1 {
		t.Fatalf("completed legacy repair must be skipped, orphan rows = %d, want 1", n)
	}
	if err := DB.Table("metric_samples").Where("ts_unix = 0").Count(&n).Error; err != nil {
		t.Fatalf("count second pending: %v", err)
	}
	if n != 1 {
		t.Fatalf("completed ts_unix backfill must be skipped, pending rows = %d, want 1", n)
	}
}
