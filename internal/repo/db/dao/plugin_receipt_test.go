package dao

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"gorm.io/gorm"
)

func pluginID(i int) string { return fmt.Sprintf("%032x", i) }

func pluginRows(agent uint64, n int) []*model.InstancePluginData {
	rows := make([]*model.InstancePluginData, n)
	for i := range rows {
		rows[i] = &model.InstancePluginData{
			AgentID: agent, Plugin: "os_monitor", MetricName: fmt.Sprintf("counter%d", i), TagsJSON: "{}", TS: time.Unix(1700000000, 0).UTC(),
		}
	}
	return rows
}

func pluginDB(t *testing.T) []*PluginDataRepository {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "plugin.db") + "?_pragma=busy_timeout(3000)&_pragma=journal_mode(WAL)"
	var out []*PluginDataRepository
	for range 3 {
		g, err := openTestSQLite(t, dsn)
		if err != nil {
			t.Fatal(err)
		}
		if err = g.AutoMigrate(&model.InstancePluginData{}, &model.PluginUploadReceipt{}); err != nil {
			t.Fatal(err)
		}
		out = append(out, &PluginDataRepository{db: g})
	}
	return out
}

func assertPluginDBCount(t *testing.T, g *gorm.DB, raw, receipts int64) {
	t.Helper()
	for _, spec := range []struct {
		table any
		n     int64
	}{{&model.InstancePluginData{}, raw}, {&model.PluginUploadReceipt{}, receipts}} {
		var count int64
		if err := g.Model(spec.table).Count(&count).Error; err != nil || count != spec.n {
			t.Fatalf("table %T count=%d want %d err=%v", spec.table, count, spec.n, err)
		}
	}
}

func TestPluginUploadWindow(t *testing.T) {
	const base = 1700000000
	item := func(i int) pluginReceipt {
		return pluginReceipt{ID: pluginID(i), Project: 1, SHA: strings.Repeat("e", 64), At: base}
	}
	raw := "[]"
	for i := 0; i <= PluginReceiptLimit; i++ {
		next, o, err := nextPluginReceipt(raw, item(i))
		if err != nil || o.Duplicate || o.Evicted != (i == PluginReceiptLimit) {
			t.Fatalf("%d %+v %v", i, o, err)
		}
		raw = next
	}
	if _, o, err := nextPluginReceipt(raw, item(0)); err != nil || o.Duplicate || !o.Evicted {
		t.Fatal("evicted identifier reused", err)
	}
	prior := item(1)
	prior.At += int64(PluginReceiptLifetime/time.Second) - 1
	same, o, err := nextPluginReceipt(raw, prior)
	if err != nil || !o.Duplicate || o.Evicted || same != raw {
		t.Fatal("a duplicate changed the window", err)
	}
	prior.At++
	if _, o, err := nextPluginReceipt(raw, prior); err != nil || o.Duplicate || o.Evicted {
		t.Fatal("expiry boundary", err)
	}
	for _, bad := range []string{"", "null", "[{}]", "[" + raw[1:len(raw)-1] + "," + raw[1:], strings.Replace(raw, "eeee", "gggg", 1), strings.Repeat(" ", 17000) + "[]"} {
		if _, _, err := nextPluginReceipt(bad, item(3)); err == nil {
			t.Error("corrupt history accepted")
		}
	}
	for _, v := range []string{"", pluginID(0) + "a", pluginID(0)[1:], strings.Repeat("X", 32), strings.Repeat("A", 32), strings.Repeat("字", 32)} {
		if ValidPluginUploadID(v) {
			t.Error("invalid upload ID accepted")
		}
	}
}

func TestPluginUploadRejectsAmbiguousStoredHistory(t *testing.T) {
	item := pluginReceipt{ID: pluginID(1), Project: 0, SHA: strings.Repeat("e", 64), At: 1700000000}
	raw, _, err := nextPluginReceipt("[]", item)
	if err != nil {
		t.Fatal(err)
	}
	if _, got, err := nextPluginReceipt(raw, item); err != nil || !got.Duplicate {
		t.Fatalf("explicit zero project must round trip: %+v %v", got, err)
	}
	for _, pair := range []struct{ name, replacement string }{
		{"missing", ""}, {"null", "\"project\":null,"}, {"duplicate", "\"project\":9,\"project\":0,"},
		{"alternate", "\"Project\":0,"}, {"unsupported", "\"project\":0,\"version\":1,"},
	} {
		t.Run(pair.name, func(t *testing.T) {
			bad := strings.Replace(raw, "\"project\":0,", pair.replacement, 1)
			if _, got, err := nextPluginReceipt(bad, item); !errors.Is(err, gorm.ErrInvalidData) || got.Duplicate {
				t.Errorf("cannot trust corrupt receipt: %+v %v", got, err)
			}
		})
	}
}

func TestPluginUploadDifferentAgentProjectAndPayload(t *testing.T) {
	repos := pluginDB(t)
	write := func(agent, project uint64, id int, content string) (PluginUploadResult, error) {
		return repos[0].InsertUpload(t.Context(), project, pluginID(id), sha256.Sum256([]byte(content)), pluginRows(agent, 3), nil)
	}
	if got, err := write(7, 9, 1, "first"); err != nil || got.Duplicate {
		t.Fatal(err)
	}
	if _, err := write(7, 9, 1, "different"); !errors.Is(err, ErrPluginUploadConflict) {
		t.Fatal("content", err)
	}
	if _, err := write(7, 11, 1, "first"); !errors.Is(err, ErrPluginUploadConflict) {
		t.Fatal("moved project", err)
	}
	if got, err := write(7, 9, 1, "first"); err != nil || !got.Duplicate {
		t.Fatal("original", err)
	}
	if got, err := write(8, 9, 1, "first"); err != nil || got.Duplicate {
		t.Fatal("agent", err)
	}
	if got, err := write(7, 9, 2, "first"); err != nil || got.Duplicate {
		t.Fatal("new delivery", err)
	}
	assertPluginDBCount(t, repos[1].db, 9, 2)
}

func TestPluginUploadConcurrentReplicas(t *testing.T) {
	repos := pluginDB(t)
	const n = 501
	rows := pluginRows(2, n)
	sum := sha256.Sum256([]byte("wire1"))
	var hits atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			<-start
			result, err := repos[i%3].InsertUpload(t.Context(), 11, pluginID(7), sum, rows, nil)
			if err != nil {
				t.Errorf("concurrent upload %v", err)
			}
			if result.Duplicate {
				hits.Add(1)
			}
		})
	}
	close(start)
	wg.Wait()
	if rows[0].ID != 0 || hits.Load() != 11 {
		t.Errorf("input mutated or %d replay hits", hits.Load())
	}
	assertPluginDBCount(t, repos[1].db, n, 1)
}

func TestPluginUploadAndReceiptRollbackTogether(t *testing.T) {
	for _, tc := range []struct{ name, condition string }{
		{"second_batch", "BEFORE INSERT ON instance_plugin_data WHEN NEW.metric_name='counter500'"},
		{"silent_receipt", "BEFORE UPDATE ON plugin_upload_receipts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repos := pluginDB(t)
			g := repos[0].db
			if err := g.Exec("CREATE TRIGGER skip_raw " + tc.condition + " BEGIN SELECT RAISE(IGNORE); END").Error; err != nil {
				t.Fatal(err)
			}
			send := func() (PluginUploadResult, error) {
				return repos[1].InsertUpload(t.Context(), 9, pluginID(2), sha256.Sum256(nil), pluginRows(7, 501), nil)
			}
			if _, err := send(); !errors.Is(err, ErrIncompleteBatchRolledBack) {
				t.Fatalf("missing confirmed rollback %v", err)
			}
			assertPluginDBCount(t, g, 0, 0)
			if err := g.Exec("DROP TRIGGER skip_raw").Error; err != nil {
				t.Fatal(err)
			}
			for _, dup := range []bool{false, true} {
				if o, err := send(); err != nil || o.Duplicate != dup {
					t.Fatal(o, err)
				}
			}
			assertPluginDBCount(t, g, 501, 1)
		})
	}
}

func TestPluginExternalAmbiguityNeverAcknowledged(t *testing.T) {
	repos := pluginDB(t)
	calls, reads := 0, 0
	var ref string
	ext := &PluginExternal{
		Insert: func(ctx context.Context, group []*model.InstancePluginData, id string) error {
			if !ValidPluginUploadID(id) || len(group) != 1 {
				t.Fatal("external reference or rows")
			}
			ref = id
			calls++
			// Reservation must be visible to another connection before sending.
			assertPluginDBCount(t, repos[0].db, 0, 1)
			return errors.New("external acknowledgement lost: database is locked")
		},
		Confirm: func(ctx context.Context, agent uint64, id string, n int) (bool, error) {
			if agent != 7 || id != ref || n != 1 {
				t.Fatal("incorrect identity")
			}
			reads++
			if reads == 1 {
				return true, errors.New("uncertain read")
			}
			return reads == 3, nil
		},
	}
	send := func(storage *PluginExternal) (PluginUploadResult, error) {
		return repos[2].InsertUpload(t.Context(), 4, pluginID(2), sha256.Sum256([]byte("packet")), pluginRows(7, 1), storage)
	}
	for _, storage := range []*PluginExternal{ext, nil, ext, ext} {
		o, err := send(storage)
		if !errors.Is(err, ErrPluginExternalUnknown) || errors.Is(err, ErrTelemetryNotWritten) || errors.Is(err, ErrIncompleteBatchRolledBack) ||
			o.Duplicate || calls != 1 {
			t.Fatalf("unsafe external retry %d %+v %v", calls, o, err)
		}
	}
	for _, reconcile := range []bool{true, false} {
		if o, err := send(ext); err != nil || !o.Duplicate || o.Reconciled != reconcile {
			t.Fatal(o, err)
		}
	}
	if calls != 1 || reads != 3 {
		t.Fatal("repeated insertion or confirmation", calls, reads)
	}
	assertPluginDBCount(t, repos[0].db, 0, 1)
}

func TestPluginExternalCommitFailureAndConcurrentReadback(t *testing.T) {
	repos := pluginDB(t)
	var sends, recovered atomic.Int32
	barrier := make(chan struct{})
	ext := &PluginExternal{
		Insert: func(context.Context, []*model.InstancePluginData, string) error {
			sends.Add(1)
			return repos[1].db.Exec("CREATE TRIGGER skip_finalize BEFORE UPDATE ON plugin_upload_receipts BEGIN SELECT RAISE(IGNORE); END").Error
		},
		Confirm: func(context.Context, uint64, string, int) (bool, error) { return true, nil },
	}
	send := func(i int) (PluginUploadResult, error) {
		return repos[i%len(repos)].InsertUpload(t.Context(), 4, pluginID(7), sha256.Sum256(nil), pluginRows(2, 3), ext)
	}
	if result, err := send(0); !errors.Is(err, ErrPluginExternalUnknown) || errors.Is(err, ErrIncompleteBatchRolledBack) || result.Duplicate {
		t.Fatalf("finalization must not advertise non-delivery: %+v %v", result, err)
	}
	if err := repos[1].db.Exec("DROP TRIGGER skip_finalize").Error; err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			<-barrier
			got, err := send(i)
			if err != nil || !got.Duplicate {
				t.Errorf("readback %v %+v", err, got)
			}
			if got.Reconciled {
				recovered.Add(1)
			}
		})
	}
	close(barrier)
	wg.Wait()
	if recovered.Load() != 1 || sends.Load() != 1 {
		t.Fatal("readback winner and writes", recovered.Load(), sends.Load())
	}
	assertPluginDBCount(t, repos[0].db, 0, 1)
}

func TestPluginExternalPendingProtectedUntilExpiry(t *testing.T) {
	var first pluginReceipt
	raw := "[]"
	makeEntry := func(n int) pluginReceipt {
		return pluginReceipt{ID: pluginID(n), SHA: strings.Repeat("a", 64), Project: ^uint64(0), At: 1700000000, Pending: pluginID(n + 11)}
	}
	for i := range PluginReceiptLimit {
		r := makeEntry(i)
		if i == 0 {
			first = r
		}
		text, _, err := nextPluginReceipt(raw, r)
		if err != nil {
			t.Fatal(err)
		}
		raw = text
	}
	newDelivery := makeEntry(128)
	if _, _, err := nextPluginReceipt(raw, newDelivery); !errors.Is(err, ErrPluginWindowFull) {
		t.Fatal("pending overflow", err)
	}
	stale := first
	stale.Pending = pluginID(999)
	if _, _, err := settlePluginReceipt(raw, stale); !errors.Is(err, ErrPluginExternalUnknown) {
		t.Fatal("stale writer", err)
	}
	stale.SHA = strings.Repeat("b", 64)
	if _, _, err := settlePluginReceipt(raw, stale); !errors.Is(err, ErrPluginExternalUnknown) {
		t.Fatal("conflict", err)
	}
	changed, _, err := settlePluginReceipt(raw, makeEntry(1))
	if err != nil {
		t.Fatal(err)
	}
	next, result, err := nextPluginReceipt(changed, newDelivery)
	if err != nil || !result.Evicted {
		t.Fatal("confirmed eviction", err)
	}
	if _, got, err := nextPluginReceipt(next, first); err != nil || !got.Duplicate || got.pending != first.Pending {
		t.Fatal("pending victim", err)
	}
	newDelivery.At += int64(PluginReceiptLifetime / time.Second)
	if _, got, err := nextPluginReceipt(raw, newDelivery); err != nil || got.Evicted {
		t.Fatal("expiry", err)
	}
	if _, err := decodeReceipts(strings.Replace(raw, first.Pending, "x"+first.Pending, 1)); err == nil {
		t.Fatal("invalid reference")
	}
}

func TestPluginUploadRejectsInvalidRowsAndOuterTransaction(t *testing.T) {
	r := pluginDB(t)[0]
	bad := pluginRows(7, 1)
	bad[0].ID = 1
	for _, rows := range [][]*model.InstancePluginData{nil, {nil}, bad, pluginRows(0, 1), append(pluginRows(7, 1), nil), append(pluginRows(5, 1), pluginRows(6, 1)...)} {
		if _, err := r.InsertUpload(t.Context(), 8, pluginID(2), sha256.Sum256(nil), rows, nil); !errors.Is(err, gorm.ErrInvalidData) {
			t.Fatal(err)
		}
	}
	err := r.db.Transaction(func(tx *gorm.DB) error {
		_, err := (&PluginDataRepository{db: tx}).InsertUpload(t.Context(), 8, pluginID(2), sha256.Sum256(nil), pluginRows(7, 1), nil)
		if !errors.Is(err, gorm.ErrInvalidTransaction) {
			return errors.New("accepted a nested write")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	assertPluginDBCount(t, r.db, 0, 0)
}
