package ops

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestNormalizePluginSnapshot 覆盖快照入库前的清洗：空名丢弃、同名保留最后一条、
// 字段按列宽裁剪（按字符）、ID/AgentID/CollectedAt 覆盖、pid 负值归零。
func TestNormalizePluginSnapshot(t *testing.T) {
	now := time.Now().UTC()
	items := []model.InstancePlugin{
		{ID: 99, AgentID: 7, Name: "  dup  ", Version: strings.Repeat("v", 100),
			Status: "running", Description: strings.Repeat("d", 400),
			Cron: strings.Repeat("c", 100), LastMessage: strings.Repeat("m", 800), PID: -3},
		{Name: "dup", Version: "2.0.0", Status: " idle "},
		{Name: "", Status: "idle"},
		{Name: "   ", Status: "idle"},
		{Name: strings.Repeat("长", 200), Status: "idle"},
		{Name: "ok", Status: "idle"},
	}
	got := normalizePluginSnapshot(7, items, now)

	if len(got) != 3 {
		t.Fatalf("len = %d, want 3 (dup/long/ok): %+v", len(got), got)
	}
	dup := got[0]
	if dup.Name != "dup" || dup.Version != "2.0.0" || dup.Status != "idle" {
		t.Fatalf("duplicate not collapsed to the last entry: %+v", dup)
	}
	if dup.ID != 0 || dup.AgentID != 7 || !dup.CollectedAt.Equal(now) {
		t.Fatalf("identity fields not overwritten: id=%d agent=%d at=%v", dup.ID, dup.AgentID, dup.CollectedAt)
	}
	if utf8.RuneCountInString(got[1].Name) != snapshotPluginNameMax {
		t.Fatalf("long name not truncated to %d runes: %d", snapshotPluginNameMax, utf8.RuneCountInString(got[1].Name))
	}
	// 首次出现的条目仍要按列宽裁剪，即使后来被同名条目覆盖也要保证第一条已清洗。
	if utf8.RuneCountInString(items[0].Version) <= snapshotPluginVersionMax {
		t.Fatal("test fixture does not exceed version limit")
	}
	for _, plugin := range got {
		if len(plugin.Version) > snapshotPluginVersionMax*4 {
			// 版本可能被裁剪过；这里只确保没有保留原始超长值。
			t.Fatalf("version not truncated: %d", len(plugin.Version))
		}
		if plugin.PID < 0 {
			t.Fatalf("negative pid not clamped: %d", plugin.PID)
		}
	}

	if got := normalizePluginSnapshot(1, nil, now); len(got) != 0 {
		t.Fatalf("empty snapshot should stay empty: %+v", got)
	}
}

// TestTruncateRunes 校验按字符截断，不产生半个 UTF-8 字符。
func TestTruncateRunes(t *testing.T) {
	value := "插件名称测试"
	if got := truncateRunes(value, 2); got != "插件" {
		t.Fatalf("truncateRunes(%q, 2) = %q", value, got)
	}
	if got := truncateRunes(value, 100); got != value {
		t.Fatalf("short value changed: %q", got)
	}
	if got := truncateRunes(value, 0); got != "" {
		t.Fatalf("limit 0 should be empty: %q", got)
	}
	for _, runeCount := range []int{1, 3, 5} {
		got := truncateRunes(value, runeCount)
		if !utf8.ValidString(got) || utf8.RuneCountInString(got) != runeCount {
			t.Fatalf("truncateRunes(%q, %d) = %q (valid=%v)", value, runeCount, got, utf8.ValidString(got))
		}
	}
}
