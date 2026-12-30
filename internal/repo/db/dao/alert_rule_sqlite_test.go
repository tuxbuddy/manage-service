package dao

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func ruleTestDB(t *testing.T) (*gorm.DB, *sql.DB) {
	t.Helper()
	g, err := openTestSQLite(t, "file:"+filepath.Join(t.TempDir(), "rules.db")+"?_pragma=busy_timeout(3)&_pragma=journal_mode(WAL)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	if err = g.AutoMigrate(&model.AlertRule{}); err != nil {
		t.Fatal(err)
	}
	pool, err := g.DB()
	if err != nil {
		t.Fatal(err)
	}
	return g, pool
}

func assertRuleCount(t *testing.T, g *gorm.DB, want int, row *model.AlertRule) {
	t.Helper()
	var rules []model.AlertRule
	if err := g.Find(&rules).Error; err != nil || len(rules) != want {
		t.Fatalf("rules=%d want=%d err=%v", len(rules), want, err)
	}
	if want == 1 && (rules[0].ID == 0 || rules[0].Name != "CPU" || row != nil && (rules[0].Enabled != row.Enabled || rules[0].ID != row.ID)) {
		t.Fatalf("stored=%+v response=%+v", rules[0], row)
	}
}

// Release the independent writer only after observing the real SQLite lock
// error. No timer or scheduler assumptions about which goroutine runs first.
type lockedRulePool struct {
	*sql.DB
	holder *sql.Tx
	begins int
	first  error
}

func (p *lockedRulePool) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	p.begins++
	tx, err := p.DB.BeginTx(ctx, opts)
	if p.begins == 1 {
		p.first = err
		if release := p.holder.Rollback(); release != nil {
			return nil, release
		}
	}
	return tx, err
}

func TestAlertRuleSQLiteRealBusyBegin(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
	}{{"enabled", true}, {"disabled", false}} {
		t.Run(tc.name, func(t *testing.T) {
			g, pool := ruleTestDB(t)
			lock, err := pool.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := lock.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
					t.Errorf("release test lock: %v", err)
				}
			}()
			wrapped := &lockedRulePool{DB: pool, holder: lock}
			writer := g.Session(&gorm.Session{NewDB: true, Initialized: true})
			writer.Statement.ConnPool = wrapped
			rule := &model.AlertRule{Name: "CPU", Enabled: tc.enabled}
			before := TelemetryWriteStatus()
			err = (&AlertRepository{db: writer}).CreateRule(t.Context(), rule)
			if err != nil || !db.IsSQLiteBusy(wrapped.first) || wrapped.begins != 2 || rule.Enabled != tc.enabled {
				t.Fatalf("first=%v err=%v begins=%d enabled=%t", wrapped.first, err, wrapped.begins, rule.Enabled)
			}
			if after := TelemetryWriteStatus(); after != before {
				t.Fatalf("rule creation polluted telemetry counters: %+v -> %+v", before, after)
			}
			assertRuleCount(t, g, 1, rule)
		})
	}
}

func TestAlertRuleSQLiteRollbackBoundaries(t *testing.T) {
	busy := errors.New("SQLITE_BUSY")
	denied := errors.New("constraint failed")
	for _, tc := range []struct {
		name               string
		enabled            bool
		fail               error
		persistent, cancel bool
		want               error
		attempts           int
	}{
		{"after_insert", true, busy, false, false, nil, 2},
		{"after_disable", false, busy, false, false, nil, 2},
		{"constraint", true, denied, false, false, denied, 1},
		{"exhausted", false, busy, true, false, busy, 3},
		{"cancel", true, busy, true, true, context.Canceled, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _ := ruleTestDB(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			attempts := 0
			if err := g.Callback().Create().Before("gorm:create").Register("test:rule_clean", func(tx *gorm.DB) {
				attempts++
				if row := tx.Statement.Dest.(*model.AlertRule); row.ID != 0 || row.Enabled != tc.enabled {
					t.Errorf("uncommitted state leaked into attempt %d: %+v", attempts, row)
				}
			}); err != nil {
				t.Fatal(err)
			}
			inject := func(tx *gorm.DB) {
				if attempts == 1 || tc.persistent {
					_ = tx.AddError(tc.fail)
					if tc.cancel {
						cancel()
					}
				}
			}
			var err error
			if tc.enabled {
				err = g.Callback().Create().After("gorm:create").Before("gorm:commit_or_rollback_transaction").Register("test:busy", inject)
			} else {
				err = g.Callback().Update().After("gorm:update").Before("gorm:commit_or_rollback_transaction").Register("test:busy", inject)
			}
			if err != nil {
				t.Fatal(err)
			}
			initial := model.AlertRule{Name: "CPU", Enabled: tc.enabled}
			row := initial
			err = (&AlertRepository{db: g}).CreateRule(ctx, &row)
			if errors.Is(err, ErrSQLiteWriteNotCommitted) != (tc.name == "exhausted") || !errors.Is(err, tc.want) || attempts != tc.attempts || row.Enabled != tc.enabled || errors.Is(err, ErrTelemetryNotWritten) {
				t.Fatalf("err=%v attempts=%d enabled=%t", err, attempts, row.Enabled)
			}
			if tc.want == nil {
				assertRuleCount(t, g, 1, &row)
			} else {
				if row != initial {
					t.Fatalf("failed attempt mutated input: %+v", row)
				}
				assertRuleCount(t, g, 0, nil)
			}
		})
	}
}

func TestAlertRuleSQLiteUncertainCommit(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		g, pool := ruleTestDB(t)
		writer := g.Session(&gorm.Session{NewDB: true, Initialized: true})
		writer.Statement.ConnPool = lostCommitReply{pool}
		initial := model.AlertRule{Name: "CPU", Enabled: enabled}
		row := initial
		err := (&AlertRepository{db: writer}).CreateRule(t.Context(), &row)
		if errors.Is(err, ErrSQLiteWriteNotCommitted) || !db.IsSQLiteBusy(err) || row != initial || errors.Is(err, ErrTelemetryNotWritten) {
			t.Fatalf("err=%v row=%+v", err, row)
		}
		assertRuleCount(t, g, 1, nil)
		var stored model.AlertRule
		if err := g.First(&stored).Error; err != nil || stored.Enabled != enabled {
			t.Fatalf("ambiguous commit enabled=%t err=%v", stored.Enabled, err)
		}
	}
}

type nonSQLiteRuleDialect struct{ gorm.Dialector }

func (nonSQLiteRuleDialect) Name() string { return "other" }

func TestAlertRuleNoRetryOutsideOwnedSQLiteTransaction(t *testing.T) {
	for _, scope := range []string{"external_tx", "other_backend"} {
		t.Run(scope, func(t *testing.T) {
			g, _ := ruleTestDB(t)
			attempts := 0
			if err := g.Callback().Create().Before("gorm:create").Register("test:locked", func(tx *gorm.DB) {
				attempts++
				_ = tx.AddError(errors.New("database is locked"))
			}); err != nil {
				t.Fatal(err)
			}
			var writer *gorm.DB
			if scope == "external_tx" {
				writer = g.Begin()
				if writer.Error != nil {
					t.Fatal(writer.Error)
				}
				defer writer.Rollback()
			} else {
				writer = g.Session(&gorm.Session{NewDB: true})
				writer.Dialector = nonSQLiteRuleDialect{writer.Dialector}
			}
			row := &model.AlertRule{Name: "CPU", Enabled: true}
			if err := (&AlertRepository{db: writer}).CreateRule(t.Context(), row); !db.IsSQLiteBusy(err) || attempts != 1 {
				t.Fatalf("err=%v attempts=%d", err, attempts)
			}
			if scope == "external_tx" {
				if err := writer.Rollback().Error; err != nil {
					t.Fatal(err)
				}
			}
			assertRuleCount(t, g, 0, nil)
		})
	}
}
