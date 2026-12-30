package alert

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"gorm.io/gorm"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestRuleCreationRefusalContract(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		injected               error
		attempts, status, code int
		wait                   string
	}{
		{"confirmed", errors.New("database is locked (5) (SQLITE_BUSY)"), 3, 503, 1012, "1"},
		{"other_error", errors.New("constraint failed"), 1, 500, 1009, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _, admin, project, _, _ := setup(t)
			attempts := 0
			g := db.GetDB()
			if err := g.Callback().Create().After("gorm:create").Before("gorm:commit_or_rollback_transaction").Register("test:rule_refused", func(tx *gorm.DB) {
				if _, ok := tx.Statement.Dest.(*model.AlertRule); ok {
					attempts++
					_ = tx.AddError(tc.injected)
				}
			}); err != nil {
				t.Fatal(err)
			}
			rule, err := s.CreateRule(t.Context(), admin, project.ID, RuleInput{Name: "CPU", Source: "metric", Kind: "cpu_usage", Threshold: 20})
			if rule != nil || err == nil || attempts != tc.attempts || !errors.Is(err, tc.injected) || apperrors.IsRefusedIngest(err) {
				t.Fatalf("rule=%v err=%v attempts=%d", rule, err, attempts)
			}
			c := app.NewContext(8)
			resp.Fail(t.Context(), c, err)
			var body struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			}
			if e := json.Unmarshal(c.Response.Body(), &body); e != nil {
				t.Fatal(e)
			}
			if c.Response.StatusCode() != tc.status || body.Code != tc.code || string(c.Response.Header.Peek("Retry-After")) != tc.wait || len(c.Response.Header.Peek("X-Manage-Ingest")) != 0 || strings.Contains(string(c.Response.Body()), tc.injected.Error()) {
				t.Fatalf("got HTTP %d, body=%+v, wait=%q", c.Response.StatusCode(), body, c.Response.Header.Peek("Retry-After"))
			}
			var rows int64
			if e := g.Model(&model.AlertRule{}).Count(&rows).Error; e != nil || rows != 0 {
				t.Fatalf("rows=%d err=%v", rows, e)
			}
			if e := g.Model(&model.AuditLog{}).Where("path = ?", "/api/v1/alert-rules/create").Count(&rows).Error; e != nil || rows != 0 {
				t.Fatalf("success audits=%d err=%v", rows, e)
			}
		})
	}
}
