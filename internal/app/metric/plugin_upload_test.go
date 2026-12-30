package metric

import (
	"errors"
	"testing"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"gorm.io/gorm"
)

func TestBusyAdmissionPrecedesMetricWrite(t *testing.T) {
	service, _, _, agent := setup(t)
	g := db.GetDB()
	busy := errors.New("database is locked (SQLITE_BUSY)")
	var blocked error = busy
	if err := g.Callback().Query().Before("gorm:query").Register("test:busy_state", func(tx *gorm.DB) {
		if tx.Statement.Table == "agents" && blocked != nil {
			tx.AddError(blocked)
		}
	}); err != nil {
		t.Fatal(err)
	}
	samples := []Sample{{Metric: "admission", Value: 1, TS: 1700000010}}
	call := func() error { return service.Ingest(t.Context(), agent.ID, samples) }
	if err := call(); !apperrors.IsRefusedIngest(err) {
		t.Fatalf("unmarked admission failure: %v", err)
	}
	blocked = errors.New("unrelated error")
	if err := call(); apperrors.GetErrorCode(err) != apperrors.CodeDBError || apperrors.IsRefusedIngest(err) {
		t.Fatal(err)
	}
	blocked = nil
	if err := call(); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := g.Table("metric_samples").Where("metric=?", "admission").Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("rows=%d err=%v", count, err)
	}
}
