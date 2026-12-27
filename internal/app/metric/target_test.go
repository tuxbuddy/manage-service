package metric

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestTargetLabelsAreExactAndUnambiguous(t *testing.T) {
	for raw, want := range map[string]string{
		"pod_uid=P,container_id=A,device=sda": "A", "container_id=AA,pod_uid=P": "AA",
		"container_id=a": "a", "container_id=A,container_id=A": "", "container_id=A,container_id=B": "",
		"container_id,container_id=B": "", "container_id=,container_id=A": "", "container_id= A": "",
		"container_id=A=": "", "name=container_id=A": "", "user_container_id=A": "", "CONTAINER_ID=A": "",
	} {
		if got := TargetValue(raw, "container_id"); got != want {
			t.Errorf("%q: got %q want %q", raw, got, want)
		}
	}
	tags := encodeTags(map[string]string{"note": "hello,container_id=bad", "x=a,container_id": "bad", "container_id": "real", "device": "z,container_id=bad"})
	if got := TargetValue(tags, "container_id"); got != "real" || TargetValue(tags, "device") != "" {
		t.Fatalf("misattributed %q", tags)
	}
	if ValidTarget(strings.Repeat("a", 193)) || ValidTarget("x\ny") || !ValidTarget("abc.123-9") {
		t.Fatal("target identity validation")
	}
	if DefaultLabel("CONTAINER_CPU_THROTTLED") != "container_id" || DefaultLabel("container_series_dropped") != "" {
		t.Fatal("unexpected grouping")
	}
}

func TestDenseTargetSeries(t *testing.T) {
	svc, _, _, agent := setup(t)
	runDenseSeries(t, svc, agent.ID, func(rows []*model.MetricSample) error { return db.GetDB().CreateInBatches(rows, 200).Error })
}

func TestClickHouseDenseTargetSeries(t *testing.T) {
	url := os.Getenv("CLICKHOUSE_TEST_URL")
	if url == "" {
		t.Skip("CLICKHOUSE_TEST_URL is not set")
	}
	database := os.Getenv("CLICKHOUSE_TEST_DATABASE")
	if database == "" {
		database = "manage_e2e"
	}
	store, err := newClickHouseStore(conf.ClickHouseConfig{URL: url, Database: database, Table: "dense_targets_it", User: os.Getenv("CLICKHOUSE_TEST_USER"), Password: os.Getenv("CLICKHOUSE_TEST_PASSWORD")})
	if err != nil {
		t.Fatal(err)
	}
	runDenseSeries(t, &Service{ch: store}, uint64(time.Now().UnixNano()%1000000000)+1, func(rows []*model.MetricSample) error { return store.Insert(context.Background(), rows) })
}

// One instant contains more series than a raw API page. Exact duplicates
// count separately and a target with punctuation can span a page boundary.
func runDenseSeries(t *testing.T, svc *Service, agent uint64, insert func([]*model.MetricSample) error) {
	t.Helper()
	const metric = "container_cpu_throttled"
	at := time.Now().UTC().Truncate(time.Second)
	var rows []*model.MetricSample
	for i := 0; i < 10005; i++ {
		row := &model.MetricSample{Metric: metric, AgentID: agent, TS: at, Tags: fmt.Sprintf("container_id=c'%05d", i), Value: float64(i) / 7}
		rows = append(rows, row)
	}
	for i := 0; i < 4; i++ {
		duplicate := *rows[4095]
		rows = append(rows, &duplicate)
	}
	rows = append(rows, &model.MetricSample{Metric: metric, AgentID: agent + 1, TS: at, Tags: "container_id=other", Value: 999})
	if err := insert(rows); err != nil {
		t.Fatal(err)
	}
	counts := make(map[string]int)
	err := svc.WalkSeries(context.Background(), []uint64{agent}, metric, at, at, func(s *model.MetricSample) error {
		counts[TargetValue(s.Tags, "container_id")]++
		return nil
	})
	if err != nil || len(counts) != 10005 || counts["c'04095"] != 5 || counts["c'10004"] != 1 || counts["other"] != 0 {
		t.Fatalf("distinct=%d, duplicate=%d, tail=%d, err=%v", len(counts), counts["c'04095"], counts["c'10004"], err)
	}
	stop := errors.New("stop")
	err = svc.WalkSeries(context.Background(), []uint64{agent}, metric, at, at, func(*model.MetricSample) error { return stop })
	if !errors.Is(err, stop) {
		t.Fatalf("visitor cancellation lost: %v", err)
	}
	t.Logf("%d distinct targets, %d raw rows at the same timestamp", len(counts), len(rows)-1)
}
