package metric

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/oekit/gormx/postgresdrv"
	"gorm.io/gorm"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Use only session-local tables. Real transaction IDs distinguish a shared
// commit from two otherwise indistinguishable successful writes.
func TestPostgresMetricCacheTransaction(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires TEST_POSTGRES_DSN")
	}
	g, err := postgresdrv.Open(dsn)
	if err != nil {
		t.Fatal("open temporary PostgreSQL test connection")
	}
	pool, err := g.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close test pool: %v", err)
		}
	}()
	if err := g.WithContext(t.Context()).Connection(func(pinned *gorm.DB) error {
		// A reconnect must fail the test rather than fall back to public.
		testPostgresPacket(t, pinned.Session(&gorm.Session{NewDB: true}))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func testPostgresPacket(t *testing.T, g *gorm.DB) {
	t.Helper()
	exec := func(query string) {
		t.Helper()
		if err := g.Exec(query).Error; err != nil {
			t.Fatal(err)
		}
	}
	exec("SET search_path TO pg_temp")
	for _, sql := range []string{
		"CREATE TEMP TABLE agents(id bigint primary key,project_id bigint not null,status text,agent_installed boolean,deleted_at timestamptz)",
		"INSERT INTO agents (id,project_id,status,agent_installed) VALUES (53,37,'allowed',TRUE)",
		"CREATE TEMP TABLE metric_catalog(id bigserial primary key,project_id bigint,metric text,unique(project_id,metric))",
		"CREATE TEMP TABLE metric_upload_replay_pages(agent_id bigint,bucket int,recent text not null,primary key(agent_id,bucket))",
		"CREATE TEMP TABLE metric_upload_receipts(agent_id bigint primary key,recent text not null)",
		"CREATE TEMP TABLE metric_samples(id bigserial primary key,agent_id bigint,metric text CHECK (metric <> 'bad_raw'),value double precision,tags text,ts timestamptz,ts_unix bigint)",
		"CREATE TEMP TABLE metric_latest(id bigserial primary key,agent_id bigint,metric text CHECK (metric <> 'z_bad_cache'),value double precision,ts bigint,updated_at timestamptz,unique(agent_id,metric))",
		"CREATE TEMP TABLE changes(relation text,xid bigint)",
		`CREATE FUNCTION pg_temp.trace_metric() RETURNS trigger LANGUAGE plpgsql AS $$
   BEGIN
      INSERT INTO changes(relation,xid) VALUES (TG_TABLE_NAME,txid_current());
      RETURN NEW;
   END; $$`,
	} {
		exec(sql)
	}
	for _, table := range []string{"metric_samples", "metric_latest", "metric_upload_receipts", "metric_upload_replay_pages"} {
		exec("CREATE TRIGGER qa_change AFTER INSERT OR UPDATE ON " + table + " FOR EACH ROW EXECUTE FUNCTION pg_temp.trace_metric()")
	}
	ResetMetricCachesForTest()
	defer ResetMetricCachesForTest()
	previous := db.DB
	db.DB = g
	defer func() { db.DB = previous }()
	svc := &Service{metrics: dao.NewMetricRepository(), agents: dao.NewAgentRepository()}
	ctx := t.Context()
	ts := time.Now().Unix() - 600
	want := func(query string, expected int64) {
		t.Helper()
		var count int64
		if err := g.Raw(query).Scan(&count).Error; err != nil || count != expected {
			t.Fatalf("%s: got %d, want %d, error %v", query, count, expected, err)
		}
	}
	send := func(rows []Sample, inserted, relations int) {
		t.Helper()
		exec("DELETE FROM changes")
		result, err := svc.IngestWithResult(ctx, 53, rows)
		if err != nil || result.Inserted != inserted || result.Deduplicated != len(rows)-inserted {
			t.Fatalf("ingest %+v: %v", result, err)
		}
		want("SELECT COUNT(DISTINCT relation) FROM changes", int64(relations))
		if inserted > 0 {
			want("SELECT COUNT(DISTINCT xid) FROM changes", 1)
		}
	}
	send([]Sample{{Metric: "cpu_usage", TS: ts, Value: 15}}, 1, 2)
	protected := hostSnapshot(ts+10, "pg")
	send(protected, 4, 3)
	send(protected, 0, 0)
	// The last raw chunk fails. The receipt and every previous chunk must roll back.
	invalid := hostSnapshot(ts+20, "pg")
	for i := range 500 {
		item := invalid[0]
		item.Metric = fmt.Sprintf("p_%03d", i)
		invalid = append(invalid, item)
	}
	invalid[len(invalid)-1].Metric = "bad_raw"
	if _, err := svc.IngestWithResult(ctx, 53, invalid); err == nil {
		t.Fatal("accepted invalid raw row")
	}
	want("SELECT COUNT(*) FROM changes", 0)
	want("SELECT COUNT(*) FROM metric_samples", 5)
	want("SELECT COUNT(*) FROM metric_latest", 4)

	// Fail the second cache chunk. Its savepoint must also undo the first,
	// without undoing any raw samples or the prefix receipt.
	failing := append([]Sample{}, invalid[:107]...)
	failing[len(failing)-1].Metric = "z_bad_cache"
	send(failing, len(failing), 2)
	send(failing, 0, 0)
	want("SELECT COUNT(*) FROM metric_samples", 112)
	want("SELECT COUNT(*) FROM metric_latest", 4)
	send([]Sample{{Metric: "z_bad_cache", TS: ts + 100, Value: 2}}, 1, 1)
	want("SELECT COUNT(*) FROM metric_samples", 113)
	// The next genuine observation still updates the cache, including a zero.
	current := hostSnapshot(ts+130, "pg")
	current[0].Value = 0
	send(current, 4, 3)
	send(hostSnapshot(ts+80, "pg"), 4, 2)
	want("SELECT COUNT(*) FROM metric_latest WHERE metric='cpu_usage' AND value=0", 1)
	want("SELECT COUNT(*) FROM metric_samples", 121)

	// Force rotation past the prefix window. The extra relation must
	// share a transaction ID with samples, latest cache and hot receipt.
	const rotations = 32
	for i := range rotations {
		relations := 3
		if i >= dao.HostReceiptLimit-4 {
			relations++
		}
		send(hostSnapshot(ts+200+int64(i), "pg"), 4, relations)
	}
	send(protected, 0, 0)
	send(hostSnapshot(ts+202, "pg"), 0, 0)
	const afterRotation = 121 + rotations*4
	want("SELECT COUNT(*) FROM metric_samples", afterRotation)
	exec("DELETE FROM changes")

	// Returning to a caller-owned transaction must leave it usable, including
	// after a failed cache statement. Only that caller decides its outcome.
	tx := g.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()
	db.DB = tx
	repo := dao.NewMetricRepository()
	db.DB = g
	outer := []string{"outer", "z_bad_cache", "outer_tail"}
	for _, metric := range outer {
		err := repo.InsertWithLatest(ctx, []*model.MetricSample{{
			AgentID: 53, Metric: metric, TS: time.Unix(ts, 0).UTC(),
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	var written int
	if err := tx.Raw("SELECT COUNT(*) FROM metric_samples").Scan(&written).Error; err != nil || written != afterRotation+len(outer) {
		t.Fatalf("caller raw rows %d, error %v", written, err)
	}
	if err := tx.Raw("SELECT COUNT(*) FROM metric_latest WHERE metric LIKE 'outer%'").Scan(&written).Error; err != nil || written != 2 {
		t.Fatalf("caller cache rows %d, error %v", written, err)
	}
	if err := tx.Raw("SELECT COUNT(DISTINCT xid) FROM changes").Scan(&written).Error; err != nil || written != 1 {
		t.Fatalf("caller transaction IDs %d, error %v", written, err)
	}
	if err := tx.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	want("SELECT COUNT(*) FROM metric_samples", afterRotation)
	want("SELECT COUNT(*) FROM changes", 0)
	want("SELECT COUNT(*) FROM metric_samples WHERE metric LIKE 'outer%'", 0)
	want("SELECT COUNT(*) FROM metric_latest WHERE metric LIKE 'outer%'", 0)
	// A BEFORE trigger returning NULL is a successful SQL command with
	// fewer rows. Neither the receipt nor the cache may outlive this packet.
	exec(`CREATE FUNCTION pg_temp.skip_metric() RETURNS trigger LANGUAGE plpgsql AS $$
      BEGIN IF NEW.metric='ignored' THEN RETURN NULL; END IF; RETURN NEW; END; $$`)
	exec("CREATE TRIGGER omit BEFORE INSERT ON metric_samples FOR EACH ROW EXECUTE FUNCTION pg_temp.skip_metric()")
	packet := hostSnapshot(ts+408, "replayed")
	for i := 0; i < 500; i++ {
		next := packet[0]
		next.Metric = fmt.Sprintf("late_%d", i)
		packet = append(packet, next)
	}
	packet[len(packet)-1].Metric = "ignored"
	for _, attempt := range [][]Sample{packet, packet[4:]} {
		r, err := svc.IngestWithResult(ctx, 53, attempt)
		if !apperrors.IsRefusedIngest(err) || r != (IngestResult{}) {
			t.Fatalf("incomplete SQL response %+v: %v", r, err)
		}
		want("SELECT COUNT(*) FROM metric_samples", afterRotation)
		want("SELECT COUNT(*) FROM changes", 0)
	}
	exec("DROP TRIGGER omit ON metric_samples")
	// Raw and latest share a commit, together with the hot receipt and,
	// when a full receipt list rotates, the archive page.
	r, err := svc.IngestWithResult(ctx, 53, packet)
	if err != nil || r.Inserted != len(packet) || !r.Protected {
		t.Fatalf("retry %+v %v", r, err)
	}
	want("SELECT COUNT(*) FROM metric_samples", int64(afterRotation+len(packet)))
	want("SELECT COUNT(DISTINCT xid) FROM changes", 1)
	send(packet, 0, 0)
}
