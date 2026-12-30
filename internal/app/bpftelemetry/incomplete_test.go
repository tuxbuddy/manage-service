package bpftelemetry

import (
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/app/plugindata"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
)

func TestBPFSilentOmissionIsNotADuplicate(t *testing.T) {
	for _, name := range []string{"buckets", "rollups", "events"} {
		t.Run(name, func(t *testing.T) {
			aid, _ := newBPFTestEnv(t)
			conf.GlobalConfig.BPFTelemetry.RollupEnabled = true
			g := db.GetDB()
			kind, table, when := plugindata.DataTypeBPFHistogram, "bpf_histogram_"+name, "NEW.le=50"
			observed := rfc3339(time.Now().UTC().Add(-time.Second))
			item := histogramItem(t, observed, nil)
			if name == "events" {
				kind, table, when = plugindata.DataTypeBPFKernelEvent, "bpf_kernel_events", "1=1"
				item = kernelEventItem(t, observed)
			}
			if err := g.Exec("CREATE TRIGGER omit BEFORE INSERT ON " + table + " WHEN " + when + " BEGIN SELECT RAISE(IGNORE); END").Error; err != nil {
				t.Fatal(err)
			}
			p := &plugindata.TypedPayload{DataType: kind, Plugin: "sensor", Items: []plugindata.TypedItem{item}}
			svc := NewService()
			send := func() (int, error) { return svc.IngestTyped(t.Context(), aid, p) }
			if n, err := send(); n != 0 || err == nil || apperrors.IsRefusedIngest(err) {
				t.Errorf("omitted event was acknowledged or all events marked safe: %d %v", n, err)
			}
			for _, key := range []string{"bpf_histogram_samples", "bpf_histogram_buckets", "bpf_histogram_rollups", "bpf_kernel_events"} {
				var count int64
				if err := g.Table(key).Count(&count).Error; err != nil || count != 0 {
					t.Fatalf("table %s committed %d rows, err=%v", key, count, err)
				}
			}
			if err := g.Exec("DROP TRIGGER omit").Error; err != nil {
				t.Fatal(err)
			}
			for _, want := range []int{1, 0} {
				if n, err := send(); n != want || err != nil {
					t.Fatalf("retry got %d, want %d, err=%v", n, want, err)
				}
			}
		})
	}
}

func TestTypedTelemetryFetchesOnlyMissingIdentity(t *testing.T) {
	aid, _ := newBPFTestEnv(t)
	reads := 0
	if err := db.GetDB().Callback().Query().Before("gorm:query").Register("test:uuid", func(q *gorm.DB) {
		if q.Statement.Table == "agents" {
			reads++
		}
	}); err != nil {
		t.Fatal(err)
	}
	svc := NewService()
	for i, expected := range []int{0, 1} {
		a := histogramItem(t, rfc3339(time.Now().UTC().Add(-time.Duration(i+2)*time.Second)), nil)
		b := a
		b.ResourceID = "other"
		c := a
		c.ResourceID = "third"
		if i == 1 {
			a.ResourceID = ""
			c.ResourceID = ""
			c.ObservedAt = rfc3339(time.Now().UTC().Add(-30 * time.Second))
		}
		p := &plugindata.TypedPayload{Plugin: "sensor", DataType: plugindata.DataTypeBPFHistogram, Items: []plugindata.TypedItem{a, b, c}}
		n, err := svc.IngestTyped(t.Context(), aid, p)
		if err != nil || n != 3 {
			t.Fatalf("inserted %d: %v", n, err)
		}
		if reads != expected {
			t.Errorf("identity queries %d, want %d", reads, expected)
		}
		if p.Items[1].ResourceID != "other" || (i == 1 && (p.Items[0].ResourceID != "uuid-bpf" || p.Items[2].ResourceID != "uuid-bpf")) {
			t.Fatal("wrong resource ID after fallback")
		}
		reads = 0
	}
}

func TestPluginMetricsCannotConfirmTruncatedBatch(t *testing.T) {
	id, _ := newBPFTestEnv(t)
	// Legacy packets use the compact protobuf format. Keep the request small
	// and count decoded values, independent of the encoded byte limit.
	metric := appendDoubleField(appendStringField(nil, 1, "cpu_usage"), 8, 8.5)
	var group []byte
	for i := 0; i < 20001; i++ {
		group = appendBytesField(group, 10, metric)
	}
	wire := buildPluginDataBytes("os_monitor", 0, appendBytesField(nil, 10, group))
	payload, err := plugindata.Decode(wire)
	if err != nil || len(payload.Metrics) != 20001 {
		t.Fatal("invalid fixture", err)
	}
	n, err := plugindata.NewService().Ingest(t.Context(), id, wire)
	if n != 0 || apperrors.GetErrorCode(err) != apperrors.CodePayloadTooLarge || apperrors.IsRefusedIngest(err) {
		t.Errorf("received partial confirmation %d, err=%v", n, err)
	}
	var rows int64
	if err := db.GetDB().Table("instance_plugin_data").Count(&rows).Error; err != nil || rows != 0 {
		t.Errorf("committed %d rows, err=%v", rows, err)
	}
}

func TestKernelPartialEnvelopeDoesNotAuthorizeBlindRetry(t *testing.T) {
	id, _ := newBPFTestEnv(t)
	g := db.GetDB()
	svc := NewService()
	now := time.Now().UTC()
	first, second := kernelEventItem(t, rfc3339(now.Add(-time.Second))), kernelEventItem(t, rfc3339(now))
	first.ResourceID = "a"
	second.ResourceID = "b"
	p := &plugindata.TypedPayload{Plugin: "sensor", DataType: plugindata.DataTypeBPFKernelEvent, Items: []plugindata.TypedItem{first, second}}
	if err := g.Exec("CREATE TRIGGER only_first BEFORE INSERT ON bpf_kernel_events WHEN NEW.resource_id='b' BEGIN SELECT RAISE(IGNORE); END").Error; err != nil {
		t.Fatal(err)
	}
	if n, err := svc.IngestTyped(t.Context(), id, p); n != 1 || err == nil || apperrors.IsRefusedIngest(err) {
		t.Fatalf("partial receipt %d %v", n, err)
	}
	if err := g.Exec("DROP TRIGGER only_first").Error; err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{1, 0} {
		if n, err := svc.IngestTyped(t.Context(), id, p); n != want || err != nil {
			t.Fatalf("replay %d %v", n, err)
		}
	}
	var count int64
	if err := g.Table("bpf_kernel_events").Count(&count).Error; err != nil || count != 2 {
		t.Fatalf("events %d %v", count, err)
	}
	if err := g.Exec("UPDATE bpf_kernel_events SET resource_id='wrong' WHERE resource_id='b'").Error; err != nil {
		t.Fatal(err)
	}
	if n, err := svc.IngestTyped(t.Context(), id, p); n != 0 || err == nil || apperrors.IsRefusedIngest(err) {
		t.Fatalf("mismatched duplicate %d %v", n, err)
	}
}

func TestLegacyPluginShortInsertBoundaries(t *testing.T) {
	for _, raw := range []bool{true, false} {
		table := "metric_samples"
		if raw {
			table = "instance_plugin_data"
		}
		t.Run(table, func(t *testing.T) {
			id, _ := newBPFTestEnv(t)
			g := db.GetDB()
			svc := plugindata.NewService()
			makeValue := func(name string, value float64) []byte {
				return appendDoubleField(appendStringField(nil, 1, name), 8, value)
			}
			group := appendBytesField(nil, 10, makeValue("cpu_usage", 8.5))
			group = appendBytesField(group, 10, makeValue("mem_usage", 7.5))
			wire := buildPluginDataBytes("os_monitor", 0, appendBytesField(nil, 10, group))
			if err := g.Exec("CREATE TRIGGER omit BEFORE INSERT ON " + table + " BEGIN SELECT RAISE(IGNORE); END").Error; err != nil {
				t.Fatal(err)
			}
			n, err := svc.Ingest(t.Context(), id, wire)
			if raw {
				if n != 0 || !apperrors.IsRefusedIngest(err) {
					t.Fatalf("raw refusal missing: %d %v", n, err)
				}
			} else if n != 2 || err != nil {
				t.Fatalf("projection invalidated committed plugin data: %d %v", n, err)
			}
			var stored int64
			if err := g.Table("instance_plugin_data").Count(&stored).Error; err != nil || int(stored) != n {
				t.Fatalf("receipt=%d stored=%d err=%v", n, stored, err)
			}
			if err := g.Table("metric_samples").Count(&stored).Error; err != nil || stored != 0 {
				t.Fatal("unexpected metric projection")
			}
		})
	}
}
