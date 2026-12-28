package resp

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

func TestIngestRefusalNeedsExplicitWholeBatchDecision(t *testing.T) {
	cause := errors.New("database is locked (5) (SQLITE_BUSY)")
	refusal := apperrors.RefusedIngest("batch not accepted", cause)
	if !errors.Is(refusal, cause) {
		t.Fatal("missing original cause")
	}
	for _, tc := range []struct {
		name          string
		err           error
		status        int
		retry, marker string
	}{
		{"before_insert", refusal, 503, "1", "refused"},
		{"memory", apperrors.RefusedIngest("memory pressure", nil), 503, "1", "refused"},
		{"possible_commit", apperrors.Wrap(apperrors.CodeDBError, "commit outcome unknown", cause), 500, "", ""},
		{"ordinary_unavailable", apperrors.New(apperrors.CodeServiceUnavailable, "unavailable"), 503, "", ""},
		{"nested", apperrors.Wrap(apperrors.CodeDBError, "other data was accepted", refusal), 500, "", ""},
		{"login", apperrors.TooManyRetryAfter("limit", 3*time.Second), 429, "3", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := server.New()
			h.POST("/submit", func(ctx context.Context, c *app.RequestContext) { Fail(ctx, c, tc.err) })
			r := ut.PerformRequest(h.Engine, "POST", "/submit", nil)
			header := &r.Result().Header
			if r.Code != tc.status || string(header.Peek("Retry-After")) != tc.retry || string(header.Peek("X-Manage-Ingest")) != tc.marker {
				t.Fatalf("%d retry=%q marker=%q", r.Code, header.Peek("Retry-After"), header.Peek("X-Manage-Ingest"))
			}
		})
	}
	if apperrors.IsRefusedIngest(fmt.Errorf("derived metric only: %w", refusal)) {
		t.Fatal("wrapping a sub-operation must not authorize replay of the outer operation")
	}
}
