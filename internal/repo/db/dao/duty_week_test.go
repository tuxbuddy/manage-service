package dao

import (
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type dutyPostgresDialect struct{ gorm.Dialector }

func (dutyPostgresDialect) Name() string { return "postgres" }

// Keep the PostgreSQL query independent of row-count estimates. A nested
// loop can re-run the grouped subquery for each row on a newly loaded table.
func TestDutyWeekPostgresLatestReviewQuery(t *testing.T) {
	db, err := openTestSQLite(t, "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	db.Dialector = dutyPostgresDialect{db.Dialector}
	var calls int
	var sql string
	var args []any
	err = db.Callback().Query().After("gorm:query").Register("test:review_query", func(tx *gorm.DB) {
		calls++
		sql = strings.ToLower(strings.Join(strings.Fields(tx.Statement.SQL.String()), " "))
		args = append(args, tx.Statement.Vars...)
	})
	if err != nil {
		t.Fatal(err)
	}
	items := make([]DutyWeekItem, dutyBatch)
	for i := range items {
		items[i] = DutyWeekItem{ID: uint64(1025 - i), Kind: "signal"}
	}
	if err = attachDutyReviews(db.Session(&gorm.Session{DryRun: true}), 37, "signal", items); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || strings.Contains(sql, " join ") ||
		!strings.Contains(sql, "distinct on (item_id)") || !strings.Contains(sql, "order by item_id, version desc") ||
		!strings.Contains(sql, "project_id = ? and kind = ? and item_id in (") {
		t.Fatalf("wanted one scoped newest-revision read, got %d queries and %q", calls, sql)
	}
	if len(args) != dutyBatch+2 || args[0] != uint64(37) || args[1] != "signal" {
		t.Fatalf("incorrect project, record type or page size: %#v", args)
	}
	for i, it := range items {
		if args[i+2] != it.ID {
			t.Fatalf("incorrect ID at index %d: %v", i, args[i+2])
		}
	}
}

func TestDutyWeekLatestReviewsPerScope(t *testing.T) {
	db, err := openTestSQLite(t, "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	if err = db.AutoMigrate(&model.DutyReview{}); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2024, time.February, 29, 1, 2, 3, 456000000, time.UTC)
	review := func(project uint64, kind string, id, version uint64, outcome string) model.DutyReview {
		return model.DutyReview{ProjectID: project, Kind: kind, ItemID: id, Version: version, Outcome: outcome,
			OccurredAt: at.Format(time.RFC3339Nano), ReviewerID: 1}
	}
	history := []model.DutyReview{
		review(37, "signal", 7, 2, "incorrect"), review(37, "signal", 7, 1, "supported"),
		review(38, "signal", 7, 3, "unclear"), review(37, "handoff", 7, 4, "needs_help"),
		review(37, "signal", 8, 1, "supported"), review(37, "signal", 10, 1, "supported"),
	}
	if err = db.Create(&history).Error; err != nil {
		t.Fatal(err)
	}
	items := []DutyWeekItem{{ID: 8, OccurredAt: at}, {ID: 7, OccurredAt: at}, {ID: 9, OccurredAt: at}}
	if err = attachDutyReviews(db, 37, "signal", items); err != nil {
		t.Fatal(err)
	}
	if items[0].Review.Version != 1 || items[0].Review.Outcome != "supported" ||
		items[1].Review.Version != 2 || items[1].Review.Outcome != "incorrect" || items[2].Review.Version != 0 {
		t.Fatalf("expected one latest review per matching item: %+v", items)
	}
	handoff := []DutyWeekItem{{ID: 7, OccurredAt: at}}
	if err = attachDutyReviews(db, 37, "handoff", handoff); err != nil {
		t.Fatal(err)
	}
	if handoff[0].Review.Version != 4 || handoff[0].Review.Outcome != "needs_help" {
		t.Fatalf("wrong handoff revision: %+v", handoff[0].Review)
	}
}
