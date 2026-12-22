package repository

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestFailureSummaryTruncatesOnUTF8Boundary(t *testing.T) {
	summary := failureSummary(&model.RepositoryTask{
		Failed: 1,
		Detail: strings.Repeat("仓库任务失败", 100),
	})
	if !utf8.ValidString(summary) {
		t.Fatalf("summary is not valid UTF-8: %q", summary)
	}
	if !strings.HasSuffix(summary, "…") {
		t.Fatalf("truncated summary missing ellipsis: %q", summary)
	}
	if len(summary) > 200+len("…") {
		t.Fatalf("summary too long: %d bytes", len(summary))
	}
	if got := failureSummary(&model.RepositoryTask{Failed: 0, Detail: "x"}); got != "" {
		t.Fatalf("successful task summary = %q, want empty", got)
	}
}
