// purge_test.go 保留期清理分批删除的回归（manage-service#98）：
// 批次缩到最小验证两种分批形态（子查询 / pluck-then-delete）都能删净且
// 不误删窗口外数据；直方图清理必须连带回收桶行；孤儿桶清扫收敛到零。
package dao

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func purgeTestDB(t *testing.T, models ...any) *gorm.DB {
	t.Helper()
	gormDB, err := openTestSQLite("file:" + t.Name() + "?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := gormDB.AutoMigrate(models...); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// 批次缩到 2 行：任何一次超批的单语句删除都会立刻暴露。
	setPurgeBatchForTest(2, 0)
	t.Cleanup(func() { setPurgeBatchForTest(5000, 20*time.Millisecond) })
	return gormDB
}

// TestPluginDataDeleteBeforeBatched 插件数据保留期：分批删净过期行、不误删
// 窗口内数据（#98）。
func TestPluginDataDeleteBeforeBatched(t *testing.T) {
	gormDB := purgeTestDB(t, &model.InstancePluginData{})
	repo := &PluginDataRepository{db: gormDB}
	ctx := context.Background()
	now := time.Now().UTC()
	rows := make([]*model.InstancePluginData, 0, 7)
	for i := 0; i < 5; i++ {
		rows = append(rows, &model.InstancePluginData{AgentID: 1, Plugin: "sysinfo_collector",
			GroupName: "g", MetricName: "m", TS: now.Add(-200 * time.Hour), CreatedAt: now})
	}
	for i := 0; i < 2; i++ {
		rows = append(rows, &model.InstancePluginData{AgentID: 1, Plugin: "sysinfo_collector",
			GroupName: "g", MetricName: "m", TS: now, CreatedAt: now})
	}
	if err := repo.Insert(ctx, rows); err != nil {
		t.Fatalf("insert: %v", err)
	}
	deleted, err := repo.DeleteBefore(ctx, now.Add(-168*time.Hour))
	if err != nil {
		t.Fatalf("delete before: %v", err)
	}
	if deleted != 5 {
		t.Fatalf("deleted = %d, want 5", deleted)
	}
	var remain int64
	if err := gormDB.Model(&model.InstancePluginData{}).Count(&remain).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if remain != 2 {
		t.Fatalf("remaining rows = %d, want 2 (fresh rows must survive)", remain)
	}
}

// TestBPFHistogramPurgeRemovesBuckets 直方图清理必须连带回收桶行（#98：
// 桶随摘要同批删除，孤儿只减不增）。
func TestBPFHistogramPurgeRemovesBuckets(t *testing.T) {
	gormDB := purgeTestDB(t, &model.BPFHistogramSample{}, &model.BPFHistogramBucket{}, &model.BPFKernelEvent{})
	repo := &BPFTelemetryRepository{db: gormDB}
	ctx := context.Background()
	now := time.Now().UTC()
	insert := func(eventID string, observedAt time.Time) uint64 {
		row := &model.BPFHistogramSample{EventID: eventID, AgentID: 1, ResourceID: "r",
			Kind: "cpu.oncpu", Unit: "ns", TotalCount: 10, Quality: model.BPFQualityValid,
			ObservedAt: observedAt, IngestedAt: observedAt}
		inserted, err := repo.InsertHistogramSample(ctx, row)
		if err != nil || !inserted {
			t.Fatalf("insert sample %s: inserted=%v err=%v", eventID, inserted, err)
		}
		buckets := []*model.BPFHistogramBucket{
			{SampleID: row.ID, AgentID: 1, ResourceID: "r", Kind: "cpu.oncpu", LE: 1000, Count: 5, ObservedAt: observedAt, IngestedAt: observedAt},
			{SampleID: row.ID, AgentID: 1, ResourceID: "r", Kind: "cpu.oncpu", LE: 5000, Count: 10, ObservedAt: observedAt, IngestedAt: observedAt},
		}
		if err := repo.InsertHistogramBatches(ctx, buckets); err != nil {
			t.Fatalf("insert buckets: %v", err)
		}
		return row.ID
	}
	oldID := insert("old-sample", now.Add(-800 * time.Hour))
	freshID := insert("fresh-sample", now)

	removed, err := repo.DeleteHistogramsBefore(ctx, now.Add(-720*time.Hour))
	if err != nil {
		t.Fatalf("delete histograms: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	var buckets int64
	if err := gormDB.Model(&model.BPFHistogramBucket{}).Where("sample_id = ?", oldID).Count(&buckets).Error; err != nil {
		t.Fatalf("count buckets: %v", err)
	}
	if buckets != 0 {
		t.Fatalf("expired sample %d still has %d buckets", oldID, buckets)
	}
	if err := gormDB.Model(&model.BPFHistogramBucket{}).Where("sample_id = ?", freshID).Count(&buckets).Error; err != nil {
		t.Fatalf("count fresh buckets: %v", err)
	}
	if buckets != 2 {
		t.Fatalf("fresh sample buckets = %d, want 2", buckets)
	}
}

// TestBPFEventsBeforeBatched 内核事件保留期：分批删净过期事件。
func TestBPFEventsBeforeBatched(t *testing.T) {
	gormDB := purgeTestDB(t, &model.BPFKernelEvent{})
	repo := &BPFTelemetryRepository{db: gormDB}
	ctx := context.Background()
	now := time.Now().UTC()
	insert := func(eventID string, observedAt time.Time) {
		_, err := repo.InsertKernelEvent(ctx, &model.BPFKernelEvent{EventID: eventID, AgentID: 1,
			ResourceID: "r", Kind: "memory.oom", Unit: "count", Quality: model.BPFQualityValid,
			ObservedAt: observedAt, IngestedAt: observedAt})
		if err != nil {
			t.Fatalf("insert event %s: %v", eventID, err)
		}
	}
	insert("old-event", now.Add(-800 * time.Hour))
	insert("fresh-event", now)
	removed, err := repo.DeleteEventsBefore(ctx, now.Add(-720*time.Hour))
	if err != nil {
		t.Fatalf("delete events: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
}

// TestOrphanBucketSweepConverges 孤儿桶清扫收敛：清干净后返回 0（调用方据
// 此停扫，不再每小时做 NOT IN 扫描）。
func TestOrphanBucketSweepConverges(t *testing.T) {
	gormDB := purgeTestDB(t, &model.BPFHistogramSample{}, &model.BPFHistogramBucket{})
	repo := &BPFTelemetryRepository{db: gormDB}
	ctx := context.Background()
	now := time.Now().UTC()
	orphan := &model.BPFHistogramBucket{SampleID: 999999, AgentID: 1, ResourceID: "r",
		Kind: "cpu.oncpu", LE: 10, Count: 1, ObservedAt: now, IngestedAt: now}
	if err := gormDB.Create(orphan).Error; err != nil {
		t.Fatalf("insert orphan bucket: %v", err)
	}
	removed, err := repo.DeleteOrphanHistogramBuckets(ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if removed != 1 {
		t.Fatalf("sweep removed = %d, want 1", removed)
	}
	if removed, err := repo.DeleteOrphanHistogramBuckets(ctx); err != nil || removed != 0 {
		t.Fatalf("second sweep = (%d, %v), want (0, nil)", removed, err)
	}
}

// TestTerminalPurgeBeforeBatched 终端保留期：过期输出/输入与已关闭会话分批
// 删净，活跃会话永不因保留期丢失（#98）。
func TestTerminalPurgeBeforeBatched(t *testing.T) {
	gormDB := purgeTestDB(t, &model.TerminalSession{}, &model.TerminalInput{}, &model.TerminalOutput{})
	repo := &TerminalRepository{db: gormDB}
	ctx := context.Background()
	now := time.Now().UTC()
	old := now.Add(-8 * 24 * time.Hour)
	sessions := []*model.TerminalSession{
		{AgentID: 1, State: model.TerminalStateClosed, CreatedAt: old, UpdatedAt: old},
		{AgentID: 1, State: model.TerminalStateActive, CreatedAt: old, UpdatedAt: old}, // 活跃：永不清理
		{AgentID: 1, State: model.TerminalStateClosed, CreatedAt: now, UpdatedAt: now},
	}
	for _, row := range sessions {
		if err := repo.CreateSession(ctx, row); err != nil {
			t.Fatalf("create session: %v", err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := repo.AppendOutput(ctx, &model.TerminalOutput{SessionID: sessions[0].ID,
			Data: "old", CreatedAt: old}); err != nil {
			t.Fatalf("append output: %v", err)
		}
		if err := repo.CreateInput(ctx, &model.TerminalInput{SessionID: sessions[0].ID,
			Data: "old", CreatedAt: old}); err != nil {
			t.Fatalf("create input: %v", err)
		}
	}
	if err := repo.AppendOutput(ctx, &model.TerminalOutput{SessionID: sessions[2].ID,
		Data: "fresh", CreatedAt: now}); err != nil {
		t.Fatalf("append fresh output: %v", err)
	}
	removed, err := repo.PurgeBefore(ctx, now.Add(-7*24*time.Hour))
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	// 3 输出 + 3 输入 + 1 已关闭会话 = 7；活跃旧会话保留。
	if removed != 7 {
		t.Fatalf("removed = %d, want 7", removed)
	}
	var activeLeft int64
	if err := gormDB.Model(&model.TerminalSession{}).
		Where("state = ?", model.TerminalStateActive).Count(&activeLeft).Error; err != nil {
		t.Fatalf("count active: %v", err)
	}
	if activeLeft != 1 {
		t.Fatalf("active sessions left = %d, want 1", activeLeft)
	}
	var freshOutputs int64
	if err := gormDB.Model(&model.TerminalOutput{}).Count(&freshOutputs).Error; err != nil {
		t.Fatalf("count outputs: %v", err)
	}
	if freshOutputs != 1 {
		t.Fatalf("fresh outputs = %d, want 1", freshOutputs)
	}
}
