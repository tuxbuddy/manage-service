// toptelemetry_test.go 进程级 Top-K 指标序列的用例背书（issue #54）：
// K 截断、维度基数上限、序列基数上限（拒绝 + 淘汰）、查询排序与鉴权、
// 保留期清理——§7 高基数上限的实现证据。
package toptelemetry

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newTopKTestEnv 内存 SQLite + 管理员/项目/agent 种子。
func newTopKTestEnv(t *testing.T) (uint64, *model.User) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	admin := &model.User{Username: "root-topk", PasswordHash: "x", DisplayName: "root",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	project := &model.Project{Name: "topk-demo", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "uuid-topk", ProjectID: project.ID, Hostname: "node-topk",
		IP: "10.0.0.11", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	return agent.ID, admin
}

func entries(n int) []Entry {
	out := make([]Entry, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, Entry{PID: uint32(100 + i), Comm: "proc", Value: float64(n - i)})
	}
	return out
}

func countRows(t *testing.T, agentID uint64, metric string) int64 {
	t.Helper()
	var n int64
	if err := db.GetDB().Model(&model.MetricSample{}).
		Where("agent_id = ? AND metric = ?", agentID, metric).Count(&n).Error; err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return n
}

// TestIngestTruncatesToK 15 条目快照只落 Top-10（按值降序），超出部分
// 计入 over_k——§7 Top-N 条数上限的用例背书。
func TestIngestTruncatesToK(t *testing.T) {
	agentID, _ := newTopKTestEnv(t)
	svc := NewService()
	before := testutil.ToFloat64(topkEntries.WithLabelValues(ResultOverK))

	result, err := svc.Ingest(context.Background(), agentID, Snapshot{
		Metric: "topk.sched.wakeup_wait_ns", Entries: entries(15),
	})
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if result.Accepted != DefaultTopK || result.OverK != 5 || result.Dropped != 0 {
		t.Fatalf("result = %+v, want accepted=10 over_k=5 dropped=0", result)
	}
	if got := countRows(t, agentID, "topk.sched.wakeup_wait_ns"); got != DefaultTopK {
		t.Fatalf("rows = %d, want %d", got, DefaultTopK)
	}
	if delta := testutil.ToFloat64(topkEntries.WithLabelValues(ResultOverK)) - before; delta != 5 {
		t.Fatalf("over_k counter delta = %v, want 5", delta)
	}
	// 保留的是值最大的 10 条（entries() 值 = n-i 降序 ⇒ 前 10 条 pid 100..109）。
	var first model.MetricSample
	if err := db.GetDB().Where("agent_id = ? AND metric = ?", agentID,
		"topk.sched.wakeup_wait_ns").Order("value DESC").First(&first).Error; err != nil {
		t.Fatalf("load first row: %v", err)
	}
	if !strings.Contains(first.Tags, "pid=100") {
		t.Fatalf("top row tags = %q, want pid=100", first.Tags)
	}
}

// TestIngestDimensionBounds 维度基数上限：comm 截断到 32 字节、标签键
// 白名单（其余键丢弃）、pid=0 条目按 bad_dimension 丢弃。
func TestIngestDimensionBounds(t *testing.T) {
	agentID, _ := newTopKTestEnv(t)
	svc := NewService()
	beforeBad := testutil.ToFloat64(topkEntries.WithLabelValues(ResultBadDimension))

	longComm := strings.Repeat("c", 64)
	result, err := svc.Ingest(context.Background(), agentID, Snapshot{
		Metric: "topk.blockio.slow",
		Entries: []Entry{
			{PID: 7, Comm: longComm, Container: strings.Repeat("k", 200), Value: 1},
			{PID: 0, Comm: "bad", Value: 2}, // pid 缺失 → 丢弃
			{PID: 8, Comm: "", Value: 3},    // comm 缺失 → 丢弃
		},
	})
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if result.Accepted != 1 || result.Dropped != 2 {
		t.Fatalf("result = %+v, want accepted=1 dropped=2", result)
	}
	if delta := testutil.ToFloat64(topkEntries.WithLabelValues(ResultBadDimension)) - beforeBad; delta != 2 {
		t.Fatalf("bad_dimension delta = %v, want 2", delta)
	}
	var row model.MetricSample
	if err := db.GetDB().Where("agent_id = ? AND metric = ?", agentID,
		"topk.blockio.slow").First(&row).Error; err != nil {
		t.Fatalf("load row: %v", err)
	}
	if parts := strings.Split(row.Tags, ","); len(parts) != 3 {
		t.Fatalf("tags = %q, want exactly pid/comm/container 三键", row.Tags)
	}
	if strings.Contains(row.Tags, "pid=0") {
		t.Fatalf("pid=0 落库: %q", row.Tags)
	}
	// 维度长度上限断言：comm ≤ 32 字节、container ≤ 128 字节（截断生效）。
	for _, pair := range strings.Split(row.Tags, ",") {
		key, value, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		if key == "comm" && len(value) > MaxCommLen {
			t.Fatalf("comm length = %d, want ≤ %d", len(value), MaxCommLen)
		}
		if key == "container" && len(value) > MaxContainerLen {
			t.Fatalf("container length = %d, want ≤ %d", len(value), MaxContainerLen)
		}
	}
}

// TestIngestRejectsBadContract 非 topk. 前缀 / 空条目 / 空指标名 → 400。
func TestIngestRejectsBadContract(t *testing.T) {
	agentID, _ := newTopKTestEnv(t)
	svc := NewService()
	ctx := context.Background()

	cases := []Snapshot{
		{Metric: "cpu_usage", Entries: entries(1)},
		{Metric: MetricPrefix, Entries: entries(1)},
		{Metric: "topk.ok", Entries: nil},
	}
	for _, snap := range cases {
		if _, err := svc.Ingest(ctx, agentID, snap); err == nil {
			t.Fatalf("ingest(%q) succeeded, want bad request", snap.Metric)
		} else if code := apperrors.GetErrorCode(err); code != apperrors.CodeBadRequest {
			t.Fatalf("ingest(%q) code = %v, want bad request", snap.Metric, code)
		}
	}
	if got := countRows(t, agentID, "cpu_usage"); got != 0 {
		t.Fatalf("non-topk metric rows = %d, want 0", got)
	}
}

// TestSeriesCapRejectsNewSeries 单 agent 序列上限：超限的新序列被拒绝
// 落库并计数（§7 序列基数上限·拒绝侧）。
func TestSeriesCapRejectsNewSeries(t *testing.T) {
	agentID, _ := newTopKTestEnv(t)
	svc := NewServiceWithCaps(2, 1000)
	before := testutil.ToFloat64(topkEntries.WithLabelValues(ResultSeriesDropped))

	result, err := svc.Ingest(context.Background(), agentID, Snapshot{
		Metric: "topk.reclaim.pages",
		Entries: []Entry{
			{PID: 1, Comm: "a", Value: 4},
			{PID: 2, Comm: "b", Value: 3},
			{PID: 3, Comm: "c", Value: 2},
			{PID: 4, Comm: "d", Value: 1},
		},
	})
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if result.Accepted != 2 || result.Dropped != 2 {
		t.Fatalf("result = %+v, want accepted=2 dropped=2", result)
	}
	if got := countRows(t, agentID, "topk.reclaim.pages"); got != 2 {
		t.Fatalf("rows = %d, want 2", got)
	}
	if delta := testutil.ToFloat64(topkEntries.WithLabelValues(ResultSeriesDropped)) - before; delta != 2 {
		t.Fatalf("series_dropped delta = %v, want 2", delta)
	}
	// 已放行的序列（pid=1/2）再次上报仍然放行（幂等刷新，不计入拒绝）；
	// 从未放行的 pid=3 仍被上限拒绝。
	again, err := svc.Ingest(context.Background(), agentID, Snapshot{
		Metric: "topk.reclaim.pages",
		Entries: []Entry{
			{PID: 1, Comm: "a", Value: 9},
			{PID: 2, Comm: "b", Value: 9},
			{PID: 3, Comm: "c", Value: 9},
		},
	})
	if err != nil {
		t.Fatalf("re-ingest: %v", err)
	}
	if again.Accepted != 2 || again.Dropped != 1 {
		t.Fatalf("re-ingest result = %+v, want accepted=2 dropped=1", again)
	}
}

// TestGlobalSeriesCapEvicts 全局序列上限：超限时淘汰最旧序列（淘汰
// 计数），被淘汰的序列可再次准入（§7 序列基数上限·淘汰侧）。
func TestGlobalSeriesCapEvicts(t *testing.T) {
	agentID, _ := newTopKTestEnv(t)
	svc := NewServiceWithCaps(100, 3)
	before := testutil.ToFloat64(topkSeriesEvicted)

	for i := 0; i < 4; i++ {
		if _, err := svc.Ingest(context.Background(), agentID, Snapshot{
			Metric: "topk.sched.migrations",
			Entries: []Entry{
				{PID: uint32(10 + i), Comm: "proc", Value: float64(i + 1)},
			},
		}); err != nil {
			t.Fatalf("ingest %d: %v", i, err)
		}
	}
	if delta := testutil.ToFloat64(topkSeriesEvicted) - before; delta != 1 {
		t.Fatalf("evicted delta = %v, want 1", delta)
	}
	if got := countRows(t, agentID, "topk.sched.migrations"); got != 4 {
		// 淘汰只作用于内存注册表（准入闸门），已落库行不回删：
		// 行数由保留期回收（§3），准入由注册表闸门控制。
		t.Fatalf("rows = %d, want 4（淘汰不回删已落库行）", got)
	}
	// 被淘汰的序列（pid=10，最早准入）再次上报仍可准入（注册表已无该键）。
	if _, err := svc.Ingest(context.Background(), agentID, Snapshot{
		Metric:  "topk.sched.migrations",
		Entries: []Entry{{PID: 10, Comm: "proc", Value: 1}},
	}); err != nil {
		t.Fatalf("re-admit evicted series: %v", err)
	}
}

// TestTopKQueryRanking 查询面：按窗口合计降序排名、k 截断、时间桶点、
// 非 topk. 指标拒绝、跨项目 agent 拒绝、非成员用户 403。
func TestTopKQueryRanking(t *testing.T) {
	agentID, admin := newTopKTestEnv(t)
	svc := NewService()
	ctx := context.Background()

	// 两个进程、两个快照：proc-a 合计 30，proc-b 合计 12。
	mk := func(pid uint32, comm string, value float64) Entry {
		return Entry{PID: pid, Comm: comm, Value: value}
	}
	if _, err := svc.Ingest(ctx, agentID, Snapshot{
		Metric:  "topk.offcpu.blocked_ns",
		Entries: []Entry{mk(1, "proc-a", 20), mk(2, "proc-b", 12)},
	}); err != nil {
		t.Fatalf("ingest 1: %v", err)
	}
	if _, err := svc.Ingest(ctx, agentID, Snapshot{
		Metric:  "topk.offcpu.blocked_ns",
		Entries: []Entry{mk(1, "proc-a", 10), mk(2, "proc-b", 0)},
	}); err != nil {
		t.Fatalf("ingest 2: %v", err)
	}

	projectID := adminProjectID(t, admin)
	list, err := svc.TopK(ctx, admin, Query{
		ProjectID: projectID, Metric: "topk.offcpu.blocked_ns",
		From: time.Now().Add(-time.Hour), To: time.Now().Add(time.Hour),
	}, 10)
	if err != nil {
		t.Fatalf("topk query: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("list len = %d, want 2", len(list))
	}
	if list[0].Comm != "proc-a" || list[0].Sum != 30 || list[0].Rank != 1 {
		t.Fatalf("list[0] = %+v, want proc-a sum=30 rank=1", list[0])
	}
	if list[1].Comm != "proc-b" || list[1].Sum != 12 || list[1].Rank != 2 {
		t.Fatalf("list[1] = %+v, want proc-b sum=12 rank=2", list[1])
	}
	if len(list[0].Points) == 0 {
		t.Fatalf("list[0].Points empty, want bucketed points")
	}
	// k=1 截断。
	one, err := svc.TopK(ctx, admin, Query{
		ProjectID: projectID, Metric: "topk.offcpu.blocked_ns",
	}, 1)
	if err != nil {
		t.Fatalf("topk k=1: %v", err)
	}
	if len(one) != 1 || one[0].Rank != 1 {
		t.Fatalf("k=1 result = %+v, want single rank-1 series", one)
	}
	// 非 topk. 前缀拒绝。
	if _, err := svc.TopK(ctx, admin, Query{
		ProjectID: projectID, Metric: "cpu_usage",
	}, 10); err == nil {
		t.Fatalf("query non-topk metric succeeded, want bad request")
	}
	// 跨项目 agent 拒绝（agent 不属于查询项目）。
	otherProject := &model.Project{Name: "topk-other", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, otherProject,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create other project: %v", err)
	}
	if _, err := svc.TopK(ctx, admin, Query{
		ProjectID: otherProject.ID, AgentID: agentID, Metric: "topk.offcpu.blocked_ns",
	}, 10); err == nil {
		t.Fatalf("cross-project agent query succeeded, want bad request")
	}
	// 非成员普通用户 403。
	outsider := &model.User{Username: "outsider-topk", PasswordHash: "x",
		Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, outsider); err != nil {
		t.Fatalf("create outsider: %v", err)
	}
	if _, err := svc.TopK(ctx, outsider, Query{
		ProjectID: projectID, Metric: "topk.offcpu.blocked_ns",
	}, 10); err == nil {
		t.Fatalf("outsider query succeeded, want forbidden")
	}
}

// TestIngestBlockedAgent 被禁用/未安装的 agent 拒绝上报（与指标面同口径）。
func TestIngestBlockedAgent(t *testing.T) {
	agentID, _ := newTopKTestEnv(t)
	ctx := context.Background()
	if err := dao.NewAgentRepository().UpdateStatus(ctx, agentID, model.AgentStatusBlocked); err != nil {
		t.Fatalf("block agent: %v", err)
	}
	svc := NewService()
	if _, err := svc.Ingest(ctx, agentID, Snapshot{
		Metric: "topk.sched.wakeup_wait_ns", Entries: entries(1),
	}); err == nil {
		t.Fatalf("blocked agent ingest succeeded, want forbidden")
	}
}

// TestPurgeBeforeRetention 保留期清理：过期 Top-K 行按 cutoff 删除
// （与指标面同表同列，生产周期清理走指标面 RunRetention）。
func TestPurgeBeforeRetention(t *testing.T) {
	agentID, _ := newTopKTestEnv(t)
	svc := NewService()
	ctx := context.Background()

	oldTS := time.Now().UTC().Add(-40 * 24 * time.Hour).Unix()
	if _, err := svc.Ingest(ctx, agentID, Snapshot{
		Metric: "topk.sched.migrations", TS: oldTS, Entries: entries(2),
	}); err != nil {
		t.Fatalf("ingest old: %v", err)
	}
	if _, err := svc.Ingest(ctx, agentID, Snapshot{
		Metric: "topk.sched.migrations", Entries: entries(2),
	}); err != nil {
		t.Fatalf("ingest fresh: %v", err)
	}
	n, err := svc.PurgeBefore(ctx, time.Now().UTC().Add(-30*24*time.Hour))
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if n != 2 {
		t.Fatalf("purged = %d, want 2（仅过期行）", n)
	}
	if got := countRows(t, agentID, "topk.sched.migrations"); got != 2 {
		t.Fatalf("remaining rows = %d, want 2", got)
	}
}

// adminProjectID 返回管理员所属的首个项目 ID（种子项目）。
func adminProjectID(t *testing.T, admin *model.User) uint64 {
	t.Helper()
	ids, err := dao.NewProjectRepository().ListProjectIDsForUser(context.Background(), admin.ID)
	if err != nil || len(ids) == 0 {
		t.Fatalf("list admin projects: %v", err)
	}
	return ids[0]
}
