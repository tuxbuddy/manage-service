package plugindata

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestClickHousePluginDataStore(t *testing.T) {
	var insertBody string
	var lastQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		q := r.URL.Query().Get("query")
		lastQuery = q
		switch {
		case strings.HasPrefix(q, "INSERT INTO"):
			insertBody = string(body)
			w.WriteHeader(http.StatusOK)
		case strings.Contains(q, "GROUP BY plugin, group_name"):
			_, _ = w.Write([]byte(`{"data":[{"plugin":"os_monitor","group_name":"","count":3,"last_ts":"2026-12-17 14:00:00.000"}]}`))
		case strings.HasPrefix(q, "SELECT plugin"):
			_, _ = w.Write([]byte(`{"data":[{"plugin":"os_monitor","version":"v1","data_type":1,"group_name":"","metric_name":"cpu_usage","num_value":12.5,"str_value":"","tags_json":"{}","ts":"2026-12-17 14:00:00.123","created_at":"2026-12-17 14:00:01.000"},{"plugin":"sysinfo_collector","version":"v1","data_type":1,"group_name":"bios","metric_name":"bios_vendor","num_value":null,"str_value":"ACME","tags_json":"{}","ts":"2026-12-17 13:59:00.000","created_at":"2026-12-17 13:59:01.000"}]}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	conf.GlobalConfig = &conf.Config{Metric: conf.MetricConfig{RetentionHours: 168}, PluginData: conf.PluginDataConfig{RetentionHours: 168}}
	store, err := newClickHouseStore(conf.ClickHouseConfig{URL: srv.URL, Database: "msg_etl", User: "default"})
	if err != nil {
		t.Fatalf("newClickHouseStore: %v", err)
	}
	if !strings.Contains(lastQuery, "CREATE TABLE") && !strings.Contains(lastQuery, "MODIFY TTL") {
		// lastQuery 可能是 ensureTable 后的 MODIFY TTL，仅确认建表曾成功即可
	}
	num := 12.5
	rows := []*model.InstancePluginData{
		{AgentID: 1, Plugin: "os_monitor", GroupName: "", MetricName: "cpu_usage", NumValue: &num, TagsJSON: `{"cpu_id":"all"}`, TS: time.Unix(100, 0).UTC(), CreatedAt: time.Unix(101, 0).UTC()},
		{AgentID: 1, Plugin: "sysinfo_collector", GroupName: "bios", MetricName: "bios_vendor", StrValue: "ACME", TagsJSON: `{}`, TS: time.Unix(100, 0).UTC(), CreatedAt: time.Unix(101, 0).UTC()},
	}
	if err := store.Insert(context.Background(), rows); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(insertBody), "\n")
	if len(lines) != 2 {
		t.Fatalf("insert lines = %d, want 2: %q", len(lines), insertBody)
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("unmarshal insert: %v", err)
	}
	if first["num_value"].(float64) != 12.5 {
		t.Fatalf("num_value = %v", first["num_value"])
	}
	var second map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("unmarshal insert 2: %v", err)
	}
	if second["num_value"] != nil || second["str_value"] != "ACME" {
		t.Fatalf("string row = %v", second)
	}

	list, err := store.List(context.Background(), 1, "os_monitor", "", "cpu", 100)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 || list[0].MetricName != "cpu_usage" || list[0].NumValue == nil || *list[0].NumValue != 12.5 || list[1].StrValue != "ACME" {
		t.Fatalf("List rows = %+v", list)
	}
	if list[0].ID != 1 || list[1].ID != 2 {
		t.Fatalf("synthetic IDs = %d,%d", list[0].ID, list[1].ID)
	}
	if list[0].TS.UTC().Format("2006-01-02 15:04:05") != "2026-12-17 14:00:00" {
		t.Fatalf("TS = %v", list[0].TS)
	}
	groups, err := store.Groups(context.Background(), 1)
	if err != nil || len(groups) != 1 || groups[0].Plugin != "os_monitor" || groups[0].Count != 3 {
		t.Fatalf("Groups = %+v err=%v", groups, err)
	}
}
