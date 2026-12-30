package dao

import (
	"strings"
	"testing"
)

// TestRollupAddExprDialects 校验各方言 ON CONFLICT 累加表达式。
// PostgreSQL 必须限定目标表列名，否则报 column reference "count" is ambiguous
// （SQLSTATE 42702，见 issue #89）。
func TestRollupAddExprDialects(t *testing.T) {
	cases := []struct {
		dialect    string
		count      string
		terminated string
	}{
		{"mysql", "count + VALUES(count)", "terminated_total + VALUES(terminated_total)"},
		{"postgres", `bpf_histogram_rollups."count" + excluded."count"`, `bpf_histogram_rollups."terminated_total" + excluded."terminated_total"`},
		{"sqlite", "count + excluded.count", "terminated_total + excluded.terminated_total"},
	}
	for _, c := range cases {
		if got, want := rollupDeltaAddExpr(c.dialect), strings.ReplaceAll(c.terminated, "terminated_total", "bucket_delta"); got != want {
			t.Fatalf("%s bucket delta expr = %q, want %q", c.dialect, got, want)
		}
		if got := rollupCountAddExpr(c.dialect); got != c.count {
			t.Fatalf("%s count expr = %q, want %q", c.dialect, got, c.count)
		}
		if got := rollupTerminatedAddExpr(c.dialect); got != c.terminated {
			t.Fatalf("%s terminated expr = %q, want %q", c.dialect, got, c.terminated)
		}
	}
}
