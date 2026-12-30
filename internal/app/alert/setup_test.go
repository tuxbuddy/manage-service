package alert

import (
	"context"
	"sync"
	"testing"
	"time"

	taskpkg "github.com/tuxbuddy/manage-service/internal/app/task"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// fakeLinker 诊断联动端口 fake（createCalls / lastReq / 状态机可编程）。
type fakeLinker struct {
	mu          sync.Mutex
	createCalls int
	lastReq     DiagnosisRequest
	nextTaskID  uint64
	createErr   error
	states      map[uint64]TaskSnapshot
	cancelCalls int
}

func newFakeLinker() *fakeLinker {
	return &fakeLinker{states: map[uint64]TaskSnapshot{}}
}

func (f *fakeLinker) CreateForAutomation(_ context.Context, req DiagnosisRequest,
) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	f.lastReq = req
	if f.createErr != nil {
		return 0, f.createErr
	}
	f.nextTaskID++
	return f.nextTaskID, nil
}

func (f *fakeLinker) TaskSnapshot(_ context.Context, taskID uint64) (TaskSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if snapshot, ok := f.states[taskID]; ok {
		return snapshot, nil
	}
	return TaskSnapshot{Status: taskpkg.StateRunning, Finished: false}, nil
}

func (f *fakeLinker) CancelTask(_ context.Context, taskID uint64, _, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelCalls++
	if !f.states[taskID].Finished {
		f.states[taskID] = TaskSnapshot{Status: taskpkg.StateCanceled, Finished: true}
	}
	return nil
}

func (f *fakeLinker) setFinished(taskID uint64, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states[taskID] = TaskSnapshot{Status: status, Finished: taskpkg.IsTerminal(status),
		Summary: "fake snapshot " + status}
}

func (f *fakeLinker) calls() (create, cancel int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.createCalls, f.cancelCalls
}

// fakeNotify 通知端口 fake（记录 payload；可编程失败）。
type fakeNotify struct {
	mu   sync.Mutex
	sent [][]byte
	err  error
}

func (f *fakeNotify) Notify(_ context.Context, payload []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, payload)
	return nil
}

func (f *fakeNotify) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

// setup 每用例独立内存库 + 固定管理员/项目/在线节点 + fake 时钟与联动端口。
func setup(t *testing.T) (*Service, *fakeLinker, *fakeNotify, *model.User,
	*model.Project, *model.Agent, *func(time.Time),
) {
	t.Helper()
	return setupWithDB(t, ":memory:")
}

func setupWithDB(t *testing.T, name string) (*Service, *fakeLinker, *fakeNotify, *model.User,
	*model.Project, *model.Agent, *func(time.Time),
) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: name}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Alert: conf.AlertConfig{
			EvalIntervalSec: 60, AutoDiagEnabled: false,
			CooldownSec: 1800, NodeConcurrency: 1, GlobalConcurrency: 10,
			RetentionDays: 0,
		},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	admin := &model.User{Username: "root", PasswordHash: "x", DisplayName: "root",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	project := &model.Project{Name: "demo", OwnerID: admin.ID}
	member := &model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project, member); err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "uuid-alert-1", ProjectID: project.ID,
		Hostname: "node-1", IP: "10.0.0.9", MAC: "aa:bb:cc:dd:ee:09",
		Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}

	link := newFakeLinker()
	notify := &fakeNotify{}
	svc := newService(link, notify)
	// 可编程时钟：测试通过返回的指针推进时间。
	base := now
	current := base
	clock := func(ts time.Time) { current = ts }
	svc.now = func() time.Time { return current }
	return svc, link, notify, admin, project, agent, &clock
}

// insertKernelEvent 写一条内核事件（EventID 保证唯一）。
func insertKernelEvent(t *testing.T, ctx context.Context, agentID uint64, kind, severity string,
	observedAt time.Time,
) {
	t.Helper()
	row := &model.BPFKernelEvent{
		EventID: kind + "-" + observedAt.Format("150405.000000000"),
		AgentID: agentID, ResourceID: "uuid-alert-1",
		Kind: kind, Severity: severity, Unit: "count", Quality: model.BPFQualityValid,
		ObservedAt: observedAt, IngestedAt: observedAt,
	}
	inserted, err := dao.NewBPFTelemetryRepository().InsertKernelEvent(ctx, row)
	if err != nil {
		t.Fatalf("insert kernel event: %v", err)
	}
	if !inserted {
		t.Fatalf("kernel event deduplicated (event_id=%s)", row.EventID)
	}
}

// insertHistogramSample 写一批直方图（累计桶：le=1000 计数 half，
// le=leHigh 计数 total；p99 即 leHigh）。
func insertHistogramSample(t *testing.T, ctx context.Context, agentID uint64, kind string,
	leHigh float64, observedAt time.Time,
) {
	t.Helper()
	repo := dao.NewBPFTelemetryRepository()
	row := &model.BPFHistogramSample{
		EventID: kind + "-" + observedAt.Format("150405.000000000"),
		AgentID: agentID, ResourceID: "uuid-alert-1",
		Kind: kind, Unit: "usec", TotalCount: 10, BucketCount: 2,
		Quality: model.BPFQualityValid, ObservedAt: observedAt, IngestedAt: observedAt,
	}
	inserted, err := repo.InsertHistogramSample(ctx, row)
	if err != nil {
		t.Fatalf("insert histogram sample: %v", err)
	}
	if !inserted {
		t.Fatalf("histogram sample deduplicated (event_id=%s)", row.EventID)
	}
	buckets := []*model.BPFHistogramBucket{
		{SampleID: row.ID, AgentID: agentID, ResourceID: "uuid-alert-1", Kind: kind,
			LE: min(1000, leHigh/2), Count: 5, ObservedAt: observedAt, IngestedAt: observedAt},
		{SampleID: row.ID, AgentID: agentID, ResourceID: "uuid-alert-1", Kind: kind,
			LE: leHigh, Count: 10, ObservedAt: observedAt, IngestedAt: observedAt},
	}
	if err := repo.InsertHistogramBatches(ctx, buckets); err != nil {
		t.Fatalf("insert histogram buckets: %v", err)
	}
}

// alertsCount 统计告警实例行数。
func alertsCount(t *testing.T, ctx context.Context) int64 {
	t.Helper()
	var total int64
	if err := db.GetDB().Model(&model.AlertInstance{}).Count(&total).Error; err != nil {
		t.Fatalf("count alerts: %v", err)
	}
	return total
}

// auditCount 统计告警模块审计条目。
func auditCount(t *testing.T, ctx context.Context, resourceType string) int64 {
	t.Helper()
	var total int64
	if err := db.GetDB().Model(&model.AuditLog{}).
		Where("resource_type = ?", resourceType).Count(&total).Error; err != nil {
		t.Fatalf("count audit: %v", err)
	}
	return total
}

// boolPtr 小工具。
func boolPtr(v bool) *bool { return &v }
