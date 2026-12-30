package dao

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func packetFixture(t *testing.T) (*gorm.DB, *MetricRepository) {
	t.Helper()
	g, repo := newMetricTestDB(t)
	if err := g.AutoMigrate(&model.MetricUploadReceipt{}, &model.MetricUploadReplayPage{}, &model.MetricLatest{}, &model.InstancePluginData{}); err != nil {
		t.Fatal(err)
	}
	return g, repo
}

func packetCount(t *testing.T, g *gorm.DB, table string, n int64) {
	t.Helper()
	var got int64
	if err := g.Table(table).Count(&got).Error; err != nil || got != n {
		t.Fatalf("table %s has %d rows, want %d, err=%v", table, got, n, err)
	}
}

func packetSQL(t *testing.T, g *gorm.DB, q string) {
	t.Helper()
	if err := g.Exec(q).Error; err != nil {
		t.Fatal(err)
	}
}

func TestTelemetryShortInsertDoesNotCommit(t *testing.T) {
	// A nil database error is not a receipt. Ignore one row in either
	// chunk and ensure even an earlier, full chunk is rolled back.
	for _, kind := range []string{"host", "plain", "plugin"} {
		for _, at := range []int{0, telemetryBatchSize} {
			t.Run(fmt.Sprintf("%s-%d", kind, at), func(t *testing.T) {
				g, repo := packetFixture(t)
				table, column := "metric_samples", "metric"
				if kind == "plugin" {
					table, column = "instance_plugin_data", "metric_name"
				}
				packetSQL(t, g, "CREATE TRIGGER omit BEFORE INSERT ON "+table+" WHEN NEW."+column+"='missing' BEGIN SELECT RAISE(IGNORE); END")
				rows, marks := receiptRows(8, telemetryBatchSize+2)
				rows[at].Metric = "missing"
				plugins := make([]*model.InstancePluginData, len(rows))
				for i, row := range rows {
					plugins[i] = &model.InstancePluginData{AgentID: 8, Plugin: "test", MetricName: row.Metric, TS: row.TS}
				}
				send := func() error {
					switch kind {
					case "host":
						result, err := repo.InsertHostBatch(t.Context(), rows, marks, nil)
						if result != (HostBatchResult{}) {
							t.Fatalf("unearned prefix %+v", result)
						}
						return err
					case "plugin":
						return (&PluginDataRepository{db: g}).Insert(t.Context(), plugins)
					default:
						return repo.InsertWithLatest(t.Context(), rows)
					}
				}
				if err := send(); err == nil {
					t.Error("acknowledged omitted SQL row")
				}
				packetCount(t, g, table, 0)
				packetCount(t, g, "metric_upload_receipts", 0)
				packetCount(t, g, "metric_latest", 0)
				for i := range rows {
					if rows[i].ID != 0 || plugins[i].ID != 0 {
						t.Fatal("rollback leaked allocated IDs")
					}
				}
				packetSQL(t, g, "DROP TRIGGER omit")
				if err := send(); err != nil {
					t.Fatal(err)
				}
				packetCount(t, g, table, int64(len(rows)))
				if kind == "host" {
					result, err := repo.InsertHostBatch(t.Context(), rows, marks, nil)
					if err != nil || result.Duplicates != len(rows) {
						t.Fatalf("missing replay %+v %v", result, err)
					}
					packetCount(t, g, table, int64(len(rows)))
				}
			})
		}
	}
}

func TestHostShortSuffixKeepsOldReceipt(t *testing.T) {
	g, repo := packetFixture(t)
	rows, marks := receiptRows(17, 6)
	send := func(n int) (HostBatchResult, error) {
		return repo.InsertHostBatch(t.Context(), rows[:n], marks[:n], nil)
	}
	if _, err := send(3); err != nil {
		t.Fatal(err)
	}
	packetSQL(t, g, "CREATE TRIGGER omit BEFORE INSERT ON metric_samples WHEN NEW.value=4 BEGIN SELECT RAISE(IGNORE); END")
	if r, err := send(6); err == nil || r != (HostBatchResult{}) {
		t.Errorf("missing suffix was confirmed %+v %v", r, err)
	}
	packetCount(t, g, "metric_samples", 3)
	if r, err := send(3); err != nil || r.Duplicates != 3 {
		t.Fatalf("earlier receipt lost %+v %v", r, err)
	}
	packetSQL(t, g, "DROP TRIGGER omit")
	for _, n := range []int{3, 6} {
		if r, err := send(6); err != nil || r.Duplicates != n {
			t.Fatalf("wrong replay %+v %v", r, err)
		}
		packetCount(t, g, "metric_samples", 6)
	}
}

func TestHostArchiveWriteMustChangeOnePage(t *testing.T) {
	g, repo := packetFixture(t)
	send := func(n int) (HostBatchResult, error) {
		rows, marks := receiptRows(41, 1)
		rows[0].Value = float64(n)
		marks[0] = sha256.Sum256([]byte(fmt.Sprint(n)))
		return repo.InsertHostBatch(t.Context(), rows, marks, nil)
	}
	for i := 0; i < HostReceiptLimit; i++ {
		if _, err := send(i); err != nil {
			t.Fatal(err)
		}
	}
	packetSQL(t, g, "CREATE TRIGGER skip_archive BEFORE INSERT ON metric_upload_replay_pages BEGIN SELECT RAISE(IGNORE); END")
	if _, err := send(HostReceiptLimit); err == nil {
		t.Error("receipt was discarded without archiving")
	}
	packetCount(t, g, "metric_samples", HostReceiptLimit)
	if result, err := send(0); err != nil || result.Duplicates != 1 || result.ArchiveHit {
		t.Fatal("old receipt was evicted")
	}
	packetSQL(t, g, "DROP TRIGGER skip_archive")
	if _, err := send(HostReceiptLimit); err != nil {
		t.Fatal(err)
	}
	if result, err := send(0); err != nil || result.Duplicates != 1 || !result.ArchiveHit {
		t.Fatalf("archived receipt lost: %+v %v", result, err)
	}
	packetCount(t, g, "metric_samples", HostReceiptLimit+1)
}
