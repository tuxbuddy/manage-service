package agent

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/oekit/gormx/postgresdrv"
	"gorm.io/gorm"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// A database trigger makes the committed payload observable independently
// from both the original row and the caller's proposed patch.
func TestPostgresHeartbeatStoredReply(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires TEST_POSTGRES_DSN")
	}
	g, err := postgresdrv.Open(dsn)
	if err != nil {
		t.Fatal("open test PostgreSQL connection")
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
		testHeartbeatPG(t, pinned.Session(&gorm.Session{NewDB: true}))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func testHeartbeatPG(t *testing.T, g *gorm.DB) {
	t.Helper()
	exec := func(q string) {
		t.Helper()
		if err := g.Exec(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	exec("SET search_path TO pg_temp")
	stmt := &gorm.Statement{DB: g}
	if err := stmt.Parse(&model.Agent{}); err != nil {
		t.Fatal(err)
	}
	var cols []string
	for _, name := range stmt.Schema.DBNames {
		cols = append(cols, stmt.Quote(name)+" "+g.DataTypeOf(stmt.Schema.FieldsByDBName[name]))
	}
	exec("CREATE TEMP TABLE agents (" + strings.Join(cols, ",") + ", PRIMARY KEY(id))")
	exec(`INSERT INTO agents (id, project_id, status, hostname, last_seen_at, agent_installed,
		agent_version, auth_token_hash, terminal_enabled) VALUES
		(51,77,'allowed','node-a',now()-interval '1 minute',true,'initial','stub',true),
		(52,77,'blocked','node-b',now(),true,'blocked','stub',true),
		(53,77,'allowed','node-c',now()+interval '3 minutes',true,'ahead','stub',true)`)
	exec(`CREATE FUNCTION pg_temp.store_hb() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
		IF NEW.agent_version='ignore' THEN RETURN NULL; END IF;
		IF NEW.agent_version='fail' THEN RAISE EXCEPTION 'forced rollback'; END IF;
		IF NEW.agent_version='written' AND OLD.agent_version IS DISTINCT FROM NEW.agent_version THEN NEW.edge_status_json='{"stored":1}'; END IF;
		RETURN NEW;
	END; $$`)
	exec("CREATE TRIGGER check_write BEFORE UPDATE OF last_seen_at ON agents FOR EACH ROW EXECUTE FUNCTION pg_temp.store_hb()")
	reads, writes := 0, 0
	if err := g.Callback().Query().Before("gorm:query").Register("count_select", func(_ *gorm.DB) { reads++ }); err != nil {
		t.Fatal(err)
	}
	if err := g.Callback().Update().Before("gorm:update").Register("count_update", func(_ *gorm.DB) { writes++ }); err != nil {
		t.Fatal(err)
	}
	old := db.DB
	db.DB = g
	defer func() { db.DB = old }()
	ResetLocalCachesForTest()
	defer ResetLocalCachesForTest()
	ctx := t.Context()
	svc := NewService()
	svc.offlineThreshold = 3 * time.Minute
	for _, c := range []struct {
		id   uint64
		name string
		code int
	}{
		{51, "fail", apperrors.CodeDBError},
		{51, "ignore", apperrors.CodeDBError},
		{52, "blocked", apperrors.CodeForbidden},
		{54, "missing", apperrors.CodeNotFound},
	} {
		got, err := svc.Heartbeat(ctx, c.id, c.name, nil, nil, nil)
		var api *apperrors.AppError
		if got != nil || !errors.As(err, &api) || int(api.BizCode) != c.code || heartbeatAlreadyPersisted(ctx, c.id) {
			t.Fatalf("%s returned a false observation or marker, err=%v", c.name, err)
		}
	}
	future, err := svc.Heartbeat(ctx, 53, "late", nil, nil, nil)
	if err != nil || future.AgentVersion != "ahead" || heartbeatAlreadyPersisted(ctx, 53) {
		t.Fatal("earlier heartbeat changed a later observation", err)
	}
	report := mustParseBlocks(t, `{"persistence_stats":[{"x":2}],"edge":{"pending":1}}`)
	reads, writes = 0, 0
	got, err := svc.Heartbeat(ctx, 51, " written ", report, nil, nil)
	if err != nil || got == nil {
		t.Fatal("first confirmed heartbeat", err)
	}
	if reads != 0 || writes != 1 {
		t.Errorf("cold receipt must require one write with no prior asset read, got reads=%d writes=%d", reads, writes)
	}
	if got.ID != 51 || got.ProjectID != 77 || got.Hostname != "node-a" || got.AgentVersion != "written" ||
		got.Online != model.AgentOnline || got.TokenRevoked || got.UpdatedAt.IsZero() ||
		string(got.Edge) != `{"stored":1}` || string(got.PersistenceStats) != `[{"x":2}]` || !heartbeatAlreadyPersisted(ctx, 51) {
		t.Errorf("reply did not reflect the stored row, edge=%s, updated=%t", string(got.Edge), !got.UpdatedAt.IsZero())
	}
	actual, err := svc.repo.GetByID(ctx, 51)
	if err != nil || actual.TerminalEnabled == nil || !*actual.TerminalEnabled ||
		!actual.LastSeenAt.Equal(got.LastSeenAt) || !actual.UpdatedAt.Equal(got.UpdatedAt) {
		t.Error("reply timestamps differ from storage or legacy terminal capability was cleared", err)
	}
	reads, writes = 0, 0
	_, err = svc.Heartbeat(ctx, 51, "written", mustParseBlocks(t, `{"persistence_stats":[{"x":2}],"edge":{"stored":1}}`), nil, nil)
	if err != nil || reads != 1 || writes != 0 {
		t.Errorf("repeat snapshot reads=%d writes=%d err=%v", reads, writes, err)
	}
	no := false
	replaced, err := svc.Heartbeat(ctx, 51, "", nil, &no, nil)
	if err != nil || replaced.AgentVersion != "written" || len(replaced.Edge) > 0 || len(replaced.PersistenceStats) > 0 {
		t.Error("replacement must retain missing version only", err)
	}
	actual, err = svc.repo.GetByID(ctx, 51)
	if err != nil || actual.TerminalEnabled == nil || *actual.TerminalEnabled ||
		actual.PersistenceStatsJSON != "" || actual.EdgeStatusJSON != "" || actual.AgentVersion != "written" {
		t.Error("replacement did not clear blocks or persist explicit false", err)
	}
}
