package plugindata

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func writeClickHouseReply(t *testing.T, w http.ResponseWriter, format string, args ...any) {
	t.Helper()
	if _, err := fmt.Fprintf(w, format, args...); err != nil {
		t.Errorf("write ClickHouse test response: %v", err)
	}
}

func TestExternalPluginConfirmationRechecksOnlyThePendingReference(t *testing.T) {
	s, g, agent, body := pluginTrial(t)
	var sent, probes atomic.Int32
	var stored atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		sql := req.URL.Query().Get("query")
		switch {
		case strings.HasPrefix(sql, "INSERT INTO lab.plugin_data "):
			sent.Add(1)
			var row struct {
				Ref string `json:"manage_upload_ref"`
			}
			if err := json.NewDecoder(req.Body).Decode(&row); err != nil || !dao.ValidPluginUploadID(row.Ref) || row.Ref == testUpload ||
				!strings.Contains(sql, "manage_upload_ref") {
				t.Error("missing independent reference")
			}
			stored.Store(row.Ref)
			// A 2xx response with an exception is not a positive confirmation.
			writeClickHouseReply(t, w, "DB::Exception")
		case strings.HasPrefix(sql, "SELECT count(), min(created_at), max(created_at) FROM lab.plugin_data "):
			expected := fmt.Sprintf("WHERE agent_id=%d AND manage_upload_ref='%s'", agent, stored.Load())
			if !strings.Contains(sql, expected) {
				t.Error("unbound probe")
			}
			switch probes.Add(1) {
			case 1:
				writeClickHouseReply(t, w, "0\n")
			case 2:
				writeClickHouseReply(t, w, "2\n")
			case 3:
				writeClickHouseReply(t, w, "1 trailing\n")
			default:
				timestamp := time.Now().UTC().Format("2006-01-02 15:04:05")
				writeClickHouseReply(t, w, "1\t%s\t%s\n", timestamp, timestamp)
			}
		default:
			t.Error("unexpected query")
		}
	}))
	defer upstream.Close()
	s.ch = &clickhouseStore{database: "lab", table: "plugin_data", client: upstream.Client(), baseURL: upstream.URL, uploadReady: true}
	start := UploadSnapshot()
	assertCount := func(model any, want int64) {
		t.Helper()
		var n int64
		if err := g.Model(model).Count(&n).Error; err != nil || n != want {
			t.Fatal(n, want, err)
		}
	}
	for i := 0; i < 6; i++ {
		got, err := s.IngestUpload(t.Context(), agent, body, testUpload)
		if (err != nil) != (i < 4) || got != 0 {
			t.Fatalf("step %d, got %d, err %v", i, got, err)
		}
		assertCount(&model.InstancePluginData{}, 0)
		assertCount(&model.PluginUploadReceipt{}, 1)
		if i < 4 {
			assertCount(&model.MetricSample{}, 0)
		} else {
			assertCount(&model.MetricSample{}, 1)
		}
	}
	end := UploadSnapshot()
	if sent.Load() != 1 || probes.Load() != 4 || end.ExternalUnknown-start.ExternalUnknown != 4 ||
		end.Reconciled-start.Reconciled != 1 || end.Duplicates-start.Duplicates != 2 || end.Suppressed-start.Suppressed != 2 {
		t.Fatalf("inserts %v readbacks %v counters %+v %+v", sent.Load(), probes.Load(), start, end)
	}
}

func TestPluginUploadSchemaGuardAndUpgrade(t *testing.T) {
	s, g, aid, body := pluginTrial(t)
	var schema, alters atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("query")
		if strings.HasPrefix(query, "SELECT count() FROM system.columns") {
			if !strings.Contains(query, "name='manage_upload_ref'") || !strings.Contains(query, "type='String'") {
				t.Error("name and type")
			}
			writeClickHouseReply(t, w, "%d\n", schema.Load())
			return
		}
		if !strings.Contains(query, "ALTER TABLE lab.plugin_data ADD COLUMN IF NOT EXISTS manage_upload_ref String DEFAULT ''") {
			t.Error("unexpected DDL")
		}
		alters.Add(1)
		schema.Store(1)
	}))
	defer server.Close()
	c := &clickhouseStore{database: "lab", table: "plugin_data", client: server.Client(), baseURL: server.URL}
	s.ch = c
	before := UploadSnapshot()
	got, err := s.IngestUpload(t.Context(), aid, body, testUpload)
	if got != 0 || err == nil || UploadSnapshot().Unavailable != before.Unavailable+1 {
		t.Fatalf("missing reference: %v %v", got, err)
	}
	for _, m := range []any{&model.InstancePluginData{}, &model.PluginUploadReceipt{}, &model.MetricSample{}} {
		var n int64
		if err := g.Model(m).Count(&n).Error; err != nil || n != 0 {
			t.Fatal(n, err)
		}
	}
	if !c.ensureUploadReference(t.Context()) || alters.Load() != 1 {
		t.Fatal("expected one reference column migration")
	}
	if !c.ensureUploadReference(t.Context()) || alters.Load() != 1 {
		t.Fatal("reference migration must be idempotent")
	}
	c.uploadReady = true
	if when, err := c.confirmUpload(context.Background(), aid, "bogus", 1); !when.IsZero() || err == nil {
		t.Fatal("invalid readback reference")
	}
}
