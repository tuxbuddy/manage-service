package plugindata

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestPluginReplayPreservesOriginalTime(t *testing.T) {
	first := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second).Add(712 * time.Millisecond)
	stamp := first.Format("2006-01-02 15:04:05.000")
	for _, tc := range []struct {
		key        string
		sent, want time.Time
	}{
		{"missing", time.Time{}, first},
		{"beyond_limit", first.Add(maxFutureSkew + time.Millisecond), first},
		{"at_limit", first.Add(maxFutureSkew), first.Add(maxFutureSkew)},
		{"older", first.Add(-time.Minute), first.Add(-time.Minute)},
	} {
		t.Run(tc.key, func(t *testing.T) {
			s, g, id, _ := pluginTrial(t)
			row := appendDoubleField(appendStringField(nil, 1, "retry_clock"), 8, 3)
			data := appendBytesField(nil, 10, appendBytesField(nil, 10, row))
			if !tc.sent.IsZero() {
				data = protowire.AppendFixed64(protowire.AppendTag(data, 1, protowire.Fixed64Type), uint64(tc.sent.UnixNano()))
			}
			raw := zlibRaw(t, buildPluginData("os_monitor", 1, data))
			var inserts, queries atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sql := r.URL.Query().Get("query")
				switch {
				case strings.HasPrefix(sql, "INSERT INTO lab.plugin_data "):
					inserts.Add(1)
					writeClickHouseReply(t, w, "DB::Exception\n")
				case strings.HasPrefix(sql, "SELECT count()"):
					queries.Add(1)
					if !strings.Contains(sql, "created_at") {
						writeClickHouseReply(t, w, "1\n")
						return
					}
					writeClickHouseReply(t, w, "1\t%s\t%s\n", stamp, stamp)
				default:
					t.Error("unknown query")
				}
			}))
			defer upstream.Close()
			s.ch = &clickhouseStore{database: "lab", table: "plugin_data", client: upstream.Client(), baseURL: upstream.URL, uploadReady: true}
			for i := 0; i < 3; i++ {
				if n, err := s.IngestUpload(t.Context(), id, raw, testUpload); n != 0 || (err != nil) != (i == 0) {
					t.Fatal(i, n, err)
				}
			}
			var projected []model.MetricSample
			if err := g.Find(&projected).Error; err != nil || len(projected) != 1 || queries.Load() != 1 || inserts.Load() != 1 {
				t.Fatal("single read-back after original insert", len(projected), queries.Load(), inserts.Load(), err)
			}
			if got := projected[0].TSUnix; got != tc.want.Unix() {
				t.Fatalf("derived second %d, original %d, offset %d", got, tc.want.Unix(), got-tc.want.Unix())
			}
		})
	}
}

func TestPluginReplayRejectsAmbiguousTime(t *testing.T) {
	s, g, id, raw := pluginTrial(t)
	stamp := time.Now().UTC().Format("2006-01-02 15:04:05.000")
	replies := []string{"1", "1\tbad\tbad", "1\t" + stamp + "\t1999-03-03 03:00:00.000", "1\t" + stamp + "\t" + stamp + "\nextra", "1\t" + stamp + "\t" + stamp}
	var probes, inserts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sql := r.URL.Query().Get("query")
		if strings.HasPrefix(sql, "INSERT INTO lab.plugin_data ") {
			inserts.Add(1)
			writeClickHouseReply(t, w, "DB::Exception\n")
			return
		}
		n := int(probes.Add(1))
		if n > len(replies) {
			t.Error("extra confirmation")
			return
		}
		writeClickHouseReply(t, w, "%s\n", replies[n-1])
	}))
	defer upstream.Close()
	s.ch = &clickhouseStore{database: "lab", table: "plugin_data", client: upstream.Client(), baseURL: upstream.URL, uploadReady: true}
	for i := 0; i <= len(replies); i++ {
		n, err := s.IngestUpload(t.Context(), id, raw, testUpload)
		if n != 0 || (err != nil) != (i < len(replies)) {
			t.Fatalf("step %d, rows=%d err=%v", i, n, err)
		}
		var count int64
		if err := g.Model(&model.MetricSample{}).Count(&count).Error; err != nil || count != int64(i/len(replies)) {
			t.Fatal(i, count, err)
		}
	}
	if inserts.Load() != 1 || int(probes.Load()) != len(replies) {
		t.Fatalf("%v inserts, %v probes", inserts.Load(), probes.Load())
	}
}
