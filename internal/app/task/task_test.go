package task

import (
	"context"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestNormalizeState：三域原始状态 → 统一状态（含 Unknown 与未领取型超时）。
func TestNormalizeState(t *testing.T) {
	cases := []struct{ domain, raw, want string }{
		{"ops", "pending", StatePending},
		{"ops", "sent", StateLeased},
		{"ops", "running", StateRunning},
		{"ops", "success", StateSucceeded},
		{"ops", "partial_success", StateSucceeded},
		{"ops", "timeout", StateFailed},  // 未领取型超时：无副作用 → failed
		{"ops", "unknown", StateUnknown}, // 租约超时型：待对账
		{"ops", "canceled", StateCanceled},
		{"command", "timeout", StateFailed},
		{"command", "unknown", StateUnknown},
		{"repository", "pending", StatePending},
		{"repository", "success", StateSucceeded},
		{"repository", "partial", StateSucceeded},
		{"repository", "failed", StateFailed},
		{"repository", "canceled", StateCanceled},
		{"ops", "", StateUnknown},
		{"ops", "weird", "weird"}, // 未识别原值透传（审计不丢信息）
	}
	for _, tc := range cases {
		if got := NormalizeState(tc.domain, tc.raw); got != tc.want {
			t.Errorf("NormalizeState(%s, %q) = %q, want %q", tc.domain, tc.raw, got, tc.want)
		}
	}
}

// TestNeedsReconcile：unknown/failed 重试前必须对账；成功/取消不需要。
func TestNeedsReconcile(t *testing.T) {
	for _, state := range []string{StateUnknown, StateFailed} {
		if !NeedsReconcile(state) {
			t.Errorf("NeedsReconcile(%q) = false, want true", state)
		}
	}
	for _, state := range []string{StateSucceeded, StateCanceled, StatePending, StateRunning} {
		if NeedsReconcile(state) {
			t.Errorf("NeedsReconcile(%q) = true, want false", state)
		}
	}
}

// TestConvergeState：对账结果 → 收敛目标（「已完成」→ Succeeded 是核心语义）。
func TestConvergeState(t *testing.T) {
	cases := []struct {
		node string
		want string
	}{
		{StateSucceeded, StateSucceeded},
		{StateFailed, StateFailed},
		{StateRunning, StateRunning},
		{StateLeased, StateRunning},
		{StateUnknown, StateUnknown},
		{"garbage", StateUnknown},
	}
	for _, tc := range cases {
		if got := ConvergeState(NodeState{State: tc.node}); got != tc.want {
			t.Errorf("ConvergeState(%q) = %q, want %q", tc.node, got, tc.want)
		}
	}
}

// TestReconcileRegistryFallback：未注册对账器的域走兜底（维持 unknown，
// 绝不臆造「已完成」）；显式注册后按实现对账。
func TestReconcileRegistryFallback(t *testing.T) {
	node, err := Reconcile(context.Background(), TaskItem{Domain: "no-such-domain", TaskID: 1})
	if err != nil || node.State != StateUnknown {
		t.Fatalf("fallback = %+v err=%v, want unknown", node, err)
	}
	defer RegisterReconciler("fake-domain", nil)
	RegisterReconciler("fake-domain", ReconcilerFunc(func(ctx context.Context, ref TaskItem) (NodeState, error) {
		return NodeState{State: StateSucceeded, Detail: "fake done"}, nil
	}))
	node, err = Reconcile(context.Background(), TaskItem{Domain: "fake-domain", TaskID: 7})
	if err != nil || node.State != StateSucceeded {
		t.Fatalf("registered = %+v err=%v, want succeeded", node, err)
	}
}

// newUnifiedEnv 内存库 + 三域各造一条任务，供统一查询聚合断言。
func newUnifiedEnv(t *testing.T) (*model.User, uint64) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ctx := context.Background()
	admin := &model.User{Username: "root-tq", PasswordHash: "x", DisplayName: "root",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	project := &model.Project{Name: "tq-demo", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	// command：一条 unknown（租约超时形态）+ 一条 success。
	actions := []*model.CommandAction{
		{BatchID: "b1", ProjectID: project.ID, CommandID: 1, CommandTitle: "collect",
			CommandLine: "echo hi", OperatorName: "root", AgentID: 1,
			Status: model.CommandActionUnknown, AttemptID: 1},
		{BatchID: "b1", ProjectID: project.ID, CommandID: 1, CommandTitle: "collect",
			CommandLine: "echo hi", OperatorName: "root", AgentID: 2,
			Status: model.CommandActionSuccess, AttemptID: 1},
	}
	if err := dao.NewActionRepository().CreateBatch(ctx, actions); err != nil {
		t.Fatalf("create actions: %v", err)
	}
	// ops：一条 unknown 聚合任务。
	opsTask := &model.OpsTask{ProjectID: project.ID, Action: "restart",
		Status: model.OpsTaskUnknown, Summary: "restart to 1 agents",
		CreatorID: admin.ID, CreatorName: "root", AttemptID: 2}
	opsTarget := &model.OpsTaskTarget{AgentID: 1, Status: model.OpsTargetUnknown, AttemptID: 2}
	if err := dao.NewOpsTaskRepository().CreateWithTargets(ctx, opsTask, []*model.OpsTaskTarget{opsTarget}); err != nil {
		t.Fatalf("create ops task: %v", err)
	}
	// repository：一条成功任务（fencing token 已记录）。
	repoTask := &model.RepositoryTask{ProjectID: project.ID, Type: "sync",
		Status: model.TaskStatusSuccess, Summary: "sync done", FencingToken: 42}
	if err := dao.NewTaskRepository().Create(ctx, repoTask); err != nil {
		t.Fatalf("create repo task: %v", err)
	}
	return admin, project.ID
}

// TestUnifiedQueryAggregatesDomains（验收第 1 条）：三类任务同一接口列出，
// 状态归一化（unknown 不丢失）、域过滤与状态过滤正确。
func TestUnifiedQueryAggregatesDomains(t *testing.T) {
	admin, projectID := newUnifiedEnv(t)
	svc := NewService()
	ctx := context.Background()

	all, err := svc.List(ctx, admin, Filter{ProjectID: projectID})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	domains := map[string]int{}
	for _, item := range all {
		domains[item.Domain]++
		if item.State == "" {
			t.Errorf("item %v has empty normalized state", item)
		}
	}
	if domains[DomainCommand] != 2 || domains[DomainOps] != 1 || domains[DomainRepository] != 1 {
		t.Fatalf("domain counts = %v, want command:2 ops:1 repository:1", domains)
	}

	// 状态过滤：unknown 只剩 command 1 条 + ops 1 条。
	unknowns, err := svc.List(ctx, admin, Filter{ProjectID: projectID, State: StateUnknown})
	if err != nil || len(unknowns) != 2 {
		t.Fatalf("unknown list = %d err=%v, want 2", len(unknowns), err)
	}
	// 域过滤。
	repoOnly, err := svc.List(ctx, admin, Filter{ProjectID: projectID, Domain: DomainRepository})
	if err != nil || len(repoOnly) != 1 || repoOnly[0].FencingToken != 42 {
		t.Fatalf("repository list = %+v err=%v", repoOnly, err)
	}
	// 单条检索。
	item, err := svc.Get(ctx, admin, DomainOps, func() uint64 {
		ops, _ := svc.List(ctx, admin, Filter{ProjectID: projectID, Domain: DomainOps})
		return ops[0].TaskID
	}())
	if err != nil || item.RawStatus != model.OpsTaskUnknown || item.AttemptID != 2 {
		t.Fatalf("get ops = %+v err=%v", item, err)
	}
}

// TestListUnifiedRepositoryProjection 仓库域投影带出 repository_id/name、
// 触发方式与进度三值（manage-frontend#21：工作台/任务总览降级交互恢复）。
func TestListUnifiedRepositoryProjection(t *testing.T) {
	_, projectID := newUnifiedEnv(t)
	ctx := context.Background()

	repo := &model.Repository{ProjectID: projectID, Name: "edges-under-test",
		PackageFormat: "rpm", Arch: "x86_64"}
	if err := dao.NewRepositoryRepository().Create(ctx, repo); err != nil {
		t.Fatalf("create repository: %v", err)
	}
	row := &model.RepositoryTask{RepositoryID: repo.ID, ProjectID: 0,
		Type: "sync", Status: model.TaskStatusRunning, TriggerSource: "schedule",
		Total: 6, Succeeded: 4, Failed: 1,
		Summary: "sync edges", CreatedAt: time.Now().UTC().Add(-time.Minute)}
	if err := dao.NewTaskRepository().Create(ctx, row); err != nil {
		t.Fatalf("create task: %v", err)
	}

	svc := NewService()
	items, err := svc.List(ctx, adminUser(ctx, t), Filter{
		ProjectID: projectID, Domain: DomainRepository, Limit: 50})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var item *TaskItem
	for _, it := range items {
		if it.TaskID == row.ID {
			item = it
			break
		}
	}
	if item == nil {
		t.Fatalf("task %d not in projection (%d items)", row.ID, len(items))
	}
	if item.RepositoryID != repo.ID || item.RepositoryName != "edges-under-test" {
		t.Fatalf("repository projection = %d/%q, want %d/edges-under-test",
			item.RepositoryID, item.RepositoryName, repo.ID)
	}
	if item.Trigger != "schedule" {
		t.Fatalf("trigger = %q, want schedule", item.Trigger)
	}
	if item.Total != 6 || item.Succeeded != 4 || item.Failed != 1 {
		t.Fatalf("progress = %d/%d/%d, want 6/4/1", item.Total, item.Succeeded, item.Failed)
	}
}

// adminUser 取测试管理员（投影用例用）。
func adminUser(ctx context.Context, t *testing.T) *model.User {
	t.Helper()
	row, err := dao.NewUserRepository().GetByUsername(ctx, "root-tq")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	return row
}
