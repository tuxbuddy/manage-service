package metric

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func hostSnapshot(ts int64, node string) []Sample {
	var samples []Sample
	for i, metric := range []string{"cpu_usage", "cpu_count", "agent_goroutines", "agent_uptime_seconds"} {
		samples = append(samples, Sample{TS: ts, Metric: metric, Tags: map[string]string{"boot_id": "stream-a", "node": node}, Value: float64(i) + .5})
	}
	return samples
}

func TestNoMetricReceiptForInvalidSuffix(t *testing.T) {
	svc, _, _, agent := setup(t)
	start := HostReplaySnapshot()
	valid := hostSnapshot(time.Now().Unix()-10, "ledger")
	for _, name := range []string{"", "    ", strings.Repeat("x", 65), strings.Repeat("分", 22)} {
		damaged := append(append([]Sample{}, valid...), Sample{Metric: name, TS: valid[0].TS, Value: 1})
		r, e := svc.IngestWithResult(t.Context(), agent.ID, damaged)
		if e == nil || r != (IngestResult{}) {
			t.Errorf("invalid suffix acknowledged: %+v %v", r, e)
		}
	}
	for _, table := range []any{&model.MetricSample{}, &model.MetricUploadReceipt{}} {
		var n int64
		if e := db.GetDB().Model(table).Count(&n).Error; e != nil || n != 0 {
			t.Errorf("partial %T writes: %d, %v", table, n, e)
		}
	}
	if HostReplaySnapshot().Batches != start.Batches {
		t.Error("invalid payload issued a receipt")
	}
	for _, want := range []int{len(valid), 0} {
		r, e := svc.IngestWithResult(t.Context(), agent.ID, valid)
		if e != nil || r.Accepted != len(valid) || r.Inserted != want || r.Inserted+r.Deduplicated != r.Accepted || !r.Protected {
			t.Fatalf("valid retry: %+v %v", r, e)
		}
	}
}

func TestHostReceiptsAfterLostReplies(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := t.Context()
	start := HostReplaySnapshot()
	ts := time.Now().Unix() - 100
	a, b, c := hostSnapshot(ts, "node-a"), hostSnapshot(ts+10, "node-a"), hostSnapshot(ts+20, "node-a")
	send := func(input []Sample, expectedInsert, expectedReplay int) {
		t.Helper()
		r, err := svc.IngestWithResult(ctx, agent.ID, input)
		if err != nil || r != (IngestResult{Accepted: len(input), Inserted: expectedInsert, Deduplicated: expectedReplay, Protected: true}) {
			t.Fatalf("input=%d result=%+v err=%v", len(input), r, err)
		}
	}
	send(a, 4, 0)
	// The next two responses are lost. The released agent prepends all
	// pending rows to the next tick. Every new suffix is still stored.
	ab := append(append([]Sample{}, a...), b...)
	ab[0].Tags = map[string]string{"node": "node-a", "boot_id": "stream-a"}
	send(ab, 4, 4)
	// A clone with the same agent ID must remain independent.
	send(hostSnapshot(ts, "node-b"), 4, 0)
	abc := append(ab, c...)
	send(abc, 4, 8)
	send(abc, 0, 12)
	send(a, 0, 4)
	after := HostReplaySnapshot()
	if after.Batches-start.Batches != 6 || after.Replays-start.Replays != 4 || after.Samples-start.Samples != 28 || after.Last == nil {
		t.Fatalf("unexpected operational status %+v -> %+v", start, after)
	}
	// Equality of timestamp, name and source is not proof of equal values.
	change := hostSnapshot(ts, "node-a")
	change[0].Value = 0
	send(change, 4, 0)
	// Apply only to the normal host collector, not generic or plugin data.
	extra := []Sample{{Metric: "event", TS: ts, Value: 1}}
	for range 2 {
		v, err := svc.IngestWithResult(ctx, agent.ID, extra)
		if err != nil || v.Protected || v.Inserted != 1 || v.Deduplicated != 0 {
			t.Fatalf("generic data changed %+v err=%v", v, err)
		}
	}
	var n int64
	if err := db.GetDB().Model(&model.MetricSample{}).Count(&n).Error; err != nil || n != 22 {
		t.Fatalf("stored=%d err=%v", n, err)
	}
	var receipt model.MetricUploadReceipt
	if err := db.GetDB().First(&receipt).Error; err != nil || strings.Contains(receipt.Recent, "node-a") || strings.Contains(receipt.Recent, "cpu_usage") {
		t.Fatal("receipt must contain only metadata and digests", err)
	}
	// A cached receipt never shortcuts authentication/agent admission.
	if r, err := svc.IngestWithResult(ctx, agent.ID+1, a); err == nil || r != (IngestResult{}) {
		t.Fatalf("unknown agent %+v err=%v", r, err)
	}
}

// Replaying a backlog in original order must not push the still-recognizable
// tail out of the window. Preserve real corrections and the old prefix path.
func TestHostReceiptsReimportBacklog(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := t.Context()
	ts := time.Now().Unix() - 7200
	const batches = 160
	start := HostReplaySnapshot()
	send := func(input []Sample, insert int) {
		t.Helper()
		got, err := svc.IngestWithResult(ctx, agent.ID, input)
		want := IngestResult{Accepted: len(input), Protected: true, Inserted: insert, Deduplicated: len(input) - insert}
		if err != nil || got != want {
			t.Fatalf("batch %d got %+v, want %+v, err=%v", input[0].TS-ts, got, want, err)
		}
	}
	for i := range batches {
		send(hostSnapshot(ts+int64(i), "recover"), 4)
	}
	for i := range batches {
		send(hostSnapshot(ts+int64(i), "recover"), 0)
	}
	for i := range batches {
		send(hostSnapshot(ts+int64(batches-1-i), "recover"), 0)
	}
	after := HostReplaySnapshot()
	if after.ArchiveBuckets != 256 || after.ArchivePerBucket != 384 || after.ArchiveHits-start.ArchiveHits != 2*(batches-16) || after.ArchiveEvictions != start.ArchiveEvictions || after.Replays-start.Replays != 2*batches {
		t.Fatalf("archive counters %+v -> %+v", start, after)
	}
	last := hostSnapshot(ts+batches-1, "recover")
	send(append(last, hostSnapshot(ts+batches, "recover")...), 4)
	correction := hostSnapshot(ts, "recover")
	correction[0].Value = 99
	send(correction, 4)
	send(correction, 0)
	send(hostSnapshot(ts, "alternate"), 4)
	reordered := hostSnapshot(ts, "recover")
	reordered[0], reordered[1] = reordered[1], reordered[0]
	send(reordered, 4)
	var n int64
	if err := db.GetDB().Model(&model.MetricSample{}).Where("agent_id = ?", agent.ID).Count(&n).Error; err != nil || n != (batches+4)*4 {
		t.Fatalf("rows=%d err=%v", n, err)
	}
}

func TestHostBatchIdentity(t *testing.T) {
	when := time.Now().UTC()
	a := hostSnapshot(when.Unix()-60, "node-a")
	digests := hostBatchPrefixes(a, when, "sql")
	if len(digests) != len(a) {
		t.Fatal("not eligible")
	}
	for key, mutate := range map[string]func([]Sample){
		"implicit clock": func(p []Sample) { p[0].TS = 0 },
		"clamped future": func(p []Sample) { p[1].TS = when.Add(12 * time.Minute).Unix() },
		"two sources":    func(p []Sample) { p[1].Tags["boot_id"] = "node-b" },
		"unlabelled": func(p []Sample) {
			for i := range p {
				p[i].Tags = nil
			}
		},
		"not an agent snapshot": func(p []Sample) { p[1].Metric = "custom" },
		"NaN":                   func(p []Sample) { p[0].Value = math.NaN() },
	} {
		t.Run(key, func(t *testing.T) {
			p := hostSnapshot(a[0].TS, "node-a")
			mutate(p)
			if hostBatchPrefixes(p, when, "sql") != nil {
				t.Error("unqualified input protected")
			}
		})
	}
	altered := hostSnapshot(a[0].TS, "node-a")
	altered[2].Tags["label"] = "a,b=c"
	if d := hostBatchPrefixes(altered, when, "sql"); d[3] == digests[3] {
		t.Fatal("label was ignored")
	}
	if d := hostBatchPrefixes(a, when, "clickhouse/db/t"); d[3] == digests[3] {
		t.Fatal("different store aliased")
	}
	if encodeTags(map[string]string{"z": "last", "a": "first"}) != "a=first,z=last" {
		t.Fatal("unstable tag order")
	}
}

func TestHostReceiptsSeparateClickHouseFromSQL(t *testing.T) {
	svc, _, _, agent := setup(t)
	ts := time.Now().Unix() - 100
	a := hostSnapshot(ts, "a")
	ctx := context.Background()
	if err := svc.Ingest(ctx, agent.ID, a); err != nil {
		t.Fatal(err)
	}
	written := make(chan int, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		d := json.NewDecoder(r.Body)
		count := 0
		for d.More() {
			var data map[string]any
			if err := d.Decode(&data); err != nil {
				http.Error(w, "invalid", 400)
				return
			}
			count++
		}
		written <- count
	}))
	defer server.Close()
	svc.ch = &clickhouseStore{baseURL: server.URL, client: server.Client(), database: "demo", table: "metrics"}
	for _, batch := range [][]Sample{a, a, append(a, hostSnapshot(ts+10, "a")...)} {
		if err := svc.Ingest(ctx, agent.ID, batch); err != nil {
			t.Fatalf("CH request: %v", err)
		}
	}
	if len(written) != 2 || <-written != 4 || <-written != 4 {
		t.Fatal("external store did not receive just the new samples")
	}
}
