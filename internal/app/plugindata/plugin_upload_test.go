package plugindata

import (
	"errors"
	"testing"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func pluginTrial(t *testing.T) (*Service, *gorm.DB, uint64, []byte) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatal(err)
	}
	g := db.GetDB()
	agent := model.Agent{AgentUUID: "plugin-7", Hostname: "collector", Status: model.AgentStatusAllowed, AgentInstalled: true, ProjectID: 3}
	if err := g.Create(&agent).Error; err != nil {
		t.Fatal(err)
	}
	row := appendDoubleField(appendStringField(nil, 1, "retry_count"), 8, 3)
	raw := buildPluginData("os_monitor", 1, appendBytesField(nil, 10, appendBytesField(nil, 10, row)))
	return NewService(), g, agent.ID, zlibRaw(t, raw)
}

const testUpload = "00001111222233334444555566667777"

func TestBusyAdmissionPrecedesPluginWrite(t *testing.T) {
	s, g, id, body := pluginTrial(t)
	var blocked error = errors.New("database is locked (SQLITE_BUSY)")
	if err := g.Callback().Query().Before("gorm:query").Register("test:busy_state", func(tx *gorm.DB) {
		if tx.Statement.Table == "agents" && blocked != nil {
			tx.AddError(blocked)
		}
	}); err != nil {
		t.Fatal(err)
	}
	send := func() (int, error) { return s.IngestUpload(t.Context(), id, body, testUpload) }
	if n, err := send(); n != 0 || !apperrors.IsRefusedIngest(err) {
		t.Fatalf("unmarked admission failure: %d %v", n, err)
	}
	blocked = errors.New("unrelated error")
	if n, err := send(); n != 0 || apperrors.GetErrorCode(err) != apperrors.CodeDBError || apperrors.IsRefusedIngest(err) {
		t.Fatal(n, err)
	}
	blocked = nil
	for _, want := range []int{1, 0} {
		if n, err := send(); err != nil || n != want {
			t.Fatal(n, err)
		}
	}
}

func TestPluginIdentityStillChecksAccessAndPayload(t *testing.T) {
	s, g, id, body := pluginTrial(t)
	ctx := t.Context()
	if _, err := s.IngestUpload(ctx, id, body, "malformed"); apperrors.GetErrorCode(err) != apperrors.CodeBadRequest {
		t.Fatal(err)
	}
	if n, err := s.IngestUpload(ctx, id, body, testUpload); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if err := g.Model(&model.Agent{}).Where("id = ?", id).Update("agent_installed", false).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestUpload(ctx, id, body, testUpload); apperrors.GetErrorCode(err) != apperrors.CodeForbidden {
		t.Fatal(err)
	}
}

func TestPluginProjectionFailureDoesNotDuplicateRaw(t *testing.T) {
	s, g, id, body := pluginTrial(t)
	if err := g.Exec("CREATE TRIGGER skip_projection BEFORE INSERT ON metric_samples BEGIN SELECT RAISE(IGNORE); END").Error; err != nil {
		t.Fatal(err)
	}
	before := UploadSnapshot()
	for _, want := range []int{1, 0} {
		if n, err := s.IngestUpload(t.Context(), id, body, testUpload); err != nil || n != want {
			t.Fatal(n, err)
		}
	}
	for name, want := range map[string]int64{"instance_plugin_data": 1, "metric_samples": 0, "plugin_upload_receipts": 1} {
		var n int64
		if err := g.Table(name).Count(&n).Error; err != nil || n != want {
			t.Fatal(name, n, err)
		}
	}
	after := UploadSnapshot()
	if after.Duplicates != before.Duplicates+1 || after.Suppressed != before.Suppressed+1 ||
		after.FailedProjections != before.FailedProjections+1 || after.Marked != before.Marked+1 {
		t.Fatal(before, after)
	}
}
