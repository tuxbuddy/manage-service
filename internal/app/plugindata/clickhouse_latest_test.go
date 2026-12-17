package plugindata

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

// TestClickHouseListLatestPushdown 验证 latest 查询在 ClickHouse 侧按
// plugin/group/metric/str_value 取最新一行（LIMIT 1 BY）并保持时间倒序。
func TestClickHouseListLatestPushdown(t *testing.T) {
	var lastQuery string
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		lastQuery = q
		queries = append(queries, q)
		if strings.HasPrefix(q, "SELECT plugin") {
			_, _ = w.Write([]byte(`{"data":[{"plugin":"os_monitor","version":"v1","data_type":1,"group_name":"","metric_name":"cpu_usage","num_value":12.5,"str_value":"","tags_json":"{}","ts":"2026-12-17 14:00:00.123","created_at":"2026-12-17 14:00:01.000"}]}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	conf.GlobalConfig = &conf.Config{PluginData: conf.PluginDataConfig{RetentionHours: 168}}
	store, err := newClickHouseStore(conf.ClickHouseConfig{URL: srv.URL, Database: "msg_etl", User: "default"})
	if err != nil {
		t.Fatalf("newClickHouseStore: %v", err)
	}
	rows, err := store.ListLatest(context.Background(), 1, "os_monitor", "", "cpu", 100)
	if err != nil {
		t.Fatalf("ListLatest: %v", err)
	}
	if len(rows) != 1 || rows[0].MetricName != "cpu_usage" || rows[0].NumValue == nil || *rows[0].NumValue != 12.5 {
		t.Fatalf("ListLatest rows = %+v", rows)
	}
	quoted := lastQuery
	for _, want := range []string{
		"FROM msg_etl.manage_plugin_data_latest FINAL",
		"WHERE agent_id = 1 AND plugin = 'os_monitor'",
		"positionCaseInsensitive(metric_name, 'cpu') > 0",
		"ORDER BY ts DESC LIMIT 100 FORMAT JSON",
	} {
		if !strings.Contains(quoted, want) {
			t.Errorf("ListLatest SQL missing %q: %s", want, quoted)
		}
	}
	all := strings.Join(queries, "\n")
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS msg_etl.manage_plugin_data_latest",
		"ReplacingMergeTree(ts) ORDER BY (agent_id, plugin, group_name, metric_name, str_value)",
		"CREATE MATERIALIZED VIEW IF NOT EXISTS msg_etl.manage_plugin_data_latest_mv TO msg_etl.manage_plugin_data_latest",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("ensureTable missing %q", want)
		}
	}
	// 服务层 listLatestRows 必须走 CH 分支。
	svc := &Service{ch: store}
	rows, err = svc.listLatestRows(context.Background(), 1, "os_monitor", "", "cpu", 100)
	if err != nil || len(rows) != 1 {
		t.Fatalf("listLatestRows = %d err=%v", len(rows), err)
	}
}
