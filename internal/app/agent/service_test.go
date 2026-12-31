package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newTestService 用内存 SQLite 构造一个独立的资产域服务。
func newTestService(t *testing.T, threshold time.Duration) *Service {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	ResetLocalCachesForTest()
	svc := NewService()
	svc.offlineThreshold = threshold
	return svc
}

func sampleInput() RegisterInput {
	return RegisterInput{
		AgentUUID:    "uuid-0001",
		Hostname:     "node-a",
		IP:           "10.0.0.11",
		MAC:          "AA:BB:CC:DD:EE:01",
		OSName:       "Ubuntu 24.04.5 LTS",
		OSFamily:     "debian",
		OSVersionID:  "24.04",
		Arch:         "amd64",
		AgentVersion: "0.1.0",
	}
}

// assertBizError 断言错误是带指定业务码的 BizError。
func assertBizError(t *testing.T, err error, code int) {
	t.Helper()
	var biz *apperrors.AppError
	if !errors.As(err, &biz) {
		t.Fatalf("error = %v, want BizError %d", err, code)
	}
	if biz.BizCode != code {
		t.Fatalf("biz code = %d, want %d (message %q)", biz.BizCode, code, biz.Message)
	}
}

func TestRegisterIsIdempotent(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	first, err := svc.Register(ctx, sampleInput())
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if first.ID == 0 || first.Status != model.AgentStatusAllowed || first.Online != model.AgentOnline {
		t.Fatalf("unexpected view: %+v", first)
	}
	if first.MAC != "aa:bb:cc:dd:ee:01" {
		t.Fatalf("mac should be normalized to lower case, got %q", first.MAC)
	}

	// 同一 uuid 重复注册：更新字段而不是新增
	again := sampleInput()
	again.Hostname = "node-a-renamed"
	second, err := svc.Register(ctx, again)
	if err != nil {
		t.Fatalf("re-register: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("re-register created a new row: %d != %d", second.ID, first.ID)
	}
	if second.Hostname != "node-a-renamed" {
		t.Fatalf("hostname not updated: %q", second.Hostname)
	}

	_, total, _, _, err := svc.List(ctx, 1, 20, "", "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 1 {
		t.Fatalf("total = %d, want 1", total)
	}
}

func TestRegisterSeparatesClonedUUIDByMAC(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	// 原始节点
	r1, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("register original: %v", err)
	}
	// 克隆机：共享 machine-id（agent_uuid）与 hostname 前缀，但网卡 MAC 不同
	cloneIn := sampleInput()
	cloneIn.Hostname = "node-b"
	cloneIn.MAC = "AA:BB:CC:DD:EE:02"
	r2, err := svc.RegisterWithOptions(ctx, cloneIn, RegisterOptions{})
	if err != nil {
		t.Fatalf("register clone: %v", err)
	}
	if r2.Agent.ID == r1.Agent.ID {
		t.Fatalf("clone shared agent id %d; want separate identity", r1.Agent.ID)
	}
	if !strings.HasPrefix(r2.Agent.AgentUUID, "uuid-0001#") || r2.Agent.AgentUUID == r1.Agent.AgentUUID {
		t.Fatalf("clone uuid = %q, want derived uuid with uuid-0001# prefix", r2.Agent.AgentUUID)
	}

	// 克隆再次注册必须命中自己的派生行，且行为稳定（不新增第三行）
	r2again, err := svc.RegisterWithOptions(ctx, cloneIn, RegisterOptions{})
	if err != nil {
		t.Fatalf("re-register clone: %v", err)
	}
	if r2again.Agent.ID != r2.Agent.ID || r2again.Agent.AgentUUID != r2.Agent.AgentUUID {
		t.Fatalf("clone re-register changed identity: %d/%s -> %d/%s",
			r2.Agent.ID, r2.Agent.AgentUUID, r2again.Agent.ID, r2again.Agent.AgentUUID)
	}
	if r2again.AgentToken == r2.AgentToken {
		t.Fatalf("clone re-register should rotate its own token")
	}

	// 克隆注册不得轮换原始节点的 token：原 token 仍可鉴权
	if _, err := svc.Authenticate(ctx, r1.Agent.ID, r1.AgentToken); err != nil {
		t.Fatalf("original token invalidated by clone registration: %v", err)
	}
	if _, err := svc.Authenticate(ctx, r2again.Agent.ID, r2again.AgentToken); err != nil {
		t.Fatalf("clone token invalid: %v", err)
	}

	// 原节点自身再次注册仍按原 uuid 更新原行（不改用派生身份）
	r1again, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("re-register original: %v", err)
	}
	if r1again.Agent.ID != r1.Agent.ID || r1again.Agent.AgentUUID != "uuid-0001" {
		t.Fatalf("original identity drifted: %d/%s", r1again.Agent.ID, r1again.Agent.AgentUUID)
	}

	_, total, _, _, err := svc.List(ctx, 1, 20, "", "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 2 {
		t.Fatalf("total = %d, want 2 (original + one clone)", total)
	}
}

func TestRegisterValidation(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	cases := []struct {
		name   string
		mutate func(*RegisterInput)
	}{
		{"missing uuid", func(in *RegisterInput) { in.AgentUUID = " " }},
		{"missing mac", func(in *RegisterInput) { in.MAC = "" }},
		{"invalid ip", func(in *RegisterInput) { in.IP = "10.0.0.999" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := sampleInput()
			c.mutate(&in)
			_, err := svc.Register(ctx, in)
			assertBizError(t, err, apperrors.CodeBadRequest)
		})
	}

	// 同一 MAC 属于另一个 uuid：冲突（先注册一台基线节点）
	if _, err := svc.Register(ctx, sampleInput()); err != nil {
		t.Fatalf("register baseline: %v", err)
	}
	other := sampleInput()
	other.AgentUUID = "uuid-0002"
	other.Hostname = "node-b"
	_, err := svc.Register(ctx, other)
	assertBizError(t, err, apperrors.CodeConflict)
}

func TestHeartbeatUpdatesLastSeenAndOnlineState(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	view, err := svc.Register(ctx, sampleInput())
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	// 直接改库把最后心跳推到阈值之外
	old := time.Now().UTC().Add(-2 * time.Minute)
	if err := db.GetDB().Model(&model.Agent{}).Where("id = ?", view.ID).Update("last_seen_at", old).Error; err != nil {
		t.Fatalf("update last_seen: %v", err)
	}
	got, err := svc.Get(ctx, view.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Online != model.AgentOffline {
		t.Fatalf("online = %q, want offline after threshold", got.Online)
	}

	beat, err := svc.Heartbeat(ctx, view.ID, "0.1.1", nil, nil, nil)
	if err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if beat.Online != model.AgentOnline {
		t.Fatalf("online = %q, want online after heartbeat", beat.Online)
	}
	if beat.AgentVersion != "0.1.1" {
		t.Fatalf("agent version = %q, want 0.1.1", beat.AgentVersion)
	}

	// 不存在的节点
	_, err = svc.Heartbeat(ctx, 99999, "", nil, nil, nil)
	assertBizError(t, err, apperrors.CodeNotFound)
}

func TestBlockedAgentRejectsRegistrationAndHeartbeat(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	view, err := svc.Register(ctx, sampleInput())
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	blocked, err := svc.UpdateStatus(ctx, view.ID, model.AgentStatusBlocked)
	if err != nil {
		t.Fatalf("block: %v", err)
	}
	if blocked.Status != model.AgentStatusBlocked || blocked.Online != model.AgentOffline {
		t.Fatalf("blocked view = %+v, want status blocked and online offline", blocked)
	}

	_, err = svc.Heartbeat(ctx, view.ID, "", nil, nil, nil)
	assertBizError(t, err, apperrors.CodeForbidden)

	_, err = svc.Register(ctx, sampleInput())
	assertBizError(t, err, apperrors.CodeForbidden)

	// 解除封禁后恢复
	if _, err := svc.UpdateStatus(ctx, view.ID, model.AgentStatusAllowed); err != nil {
		t.Fatalf("unblock: %v", err)
	}
	if _, err := svc.Heartbeat(ctx, view.ID, "", nil, nil, nil); err != nil {
		t.Fatalf("heartbeat after unblock: %v", err)
	}

	_, err = svc.UpdateStatus(ctx, view.ID, "unknown")
	assertBizError(t, err, apperrors.CodeBadRequest)
}

func TestListFilterPagingAndKeyword(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	inputs := []RegisterInput{
		{AgentUUID: "u1", Hostname: "db-01", IP: "10.1.0.1", MAC: "aa:00:00:00:00:01", OSFamily: "debian"},
		{AgentUUID: "u2", Hostname: "db-02", IP: "10.1.0.2", MAC: "aa:00:00:00:00:02", OSFamily: "debian"},
		{AgentUUID: "u3", Hostname: "web-01", IP: "10.1.0.3", MAC: "aa:00:00:00:00:03", OSFamily: "rhel"},
	}
	for _, in := range inputs {
		if _, err := svc.Register(ctx, in); err != nil {
			t.Fatalf("register %s: %v", in.Hostname, err)
		}
	}
	// 封禁第二台，验证状态过滤
	if _, err := svc.UpdateStatus(ctx, 2, model.AgentStatusBlocked); err != nil {
		t.Fatalf("block: %v", err)
	}

	views, total, page, pageSize, err := svc.List(ctx, 0, 0, "", "")
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if total != 3 || len(views) != 3 || page != 1 || pageSize != defaultPageSize {
		t.Fatalf("list all = %d views, total %d, page %d, pageSize %d", len(views), total, page, pageSize)
	}

	views, total, _, _, err = svc.List(ctx, 1, 20, model.AgentStatusBlocked, "")
	if err != nil || total != 1 || len(views) != 1 || views[0].Hostname != "db-02" {
		t.Fatalf("blocked filter = %+v total %d err %v", views, total, err)
	}

	views, total, _, _, err = svc.List(ctx, 1, 20, "", "web")
	if err != nil || total != 1 || views[0].Hostname != "web-01" {
		t.Fatalf("keyword filter = %+v total %d err %v", views, total, err)
	}

	// 分页边界
	views, _, page, pageSize, err = svc.List(ctx, 2, 1, "", "")
	if err != nil || len(views) != 1 || page != 2 || pageSize != 1 {
		t.Fatalf("paging = %d views, page %d, pageSize %d, err %v", len(views), page, pageSize, err)
	}
	_, _, _, pageSize, err = svc.List(ctx, 1, 1000, "", "")
	if err != nil || pageSize != maxPageSize {
		t.Fatalf("pageSize cap = %d, err %v", pageSize, err)
	}

	_, _, _, _, err = svc.List(ctx, 1, 20, "unknown", "")
	assertBizError(t, err, apperrors.CodeBadRequest)
}

func TestNewServiceUsesGlobalConfigThreshold(t *testing.T) {
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Agent: conf.AgentConfig{OfflineThresholdSec: 1}}
	t.Cleanup(func() { conf.GlobalConfig = old })

	svc := NewService()
	if svc.offlineThreshold != time.Second {
		t.Fatalf("offline threshold = %s, want 1s", svc.offlineThreshold)
	}
	view, err := svc.Register(context.Background(), sampleInput())
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := db.GetDB().Model(&model.Agent{}).Where("id = ?", view.ID).
		Update("last_seen_at", time.Now().UTC().Add(-2*time.Second)).Error; err != nil {
		t.Fatalf("update last_seen: %v", err)
	}
	got, err := svc.Get(context.Background(), view.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Online != model.AgentOffline {
		t.Fatalf("online = %q, want offline with 1s threshold", got.Online)
	}
}

func TestParseID(t *testing.T) {
	if id, err := ParseID(" 42 "); err != nil || id != 42 {
		t.Fatalf("ParseID(42) = %d, %v", id, err)
	}
	for _, raw := range []string{"", "0", "-1", "abc", "1.5"} {
		if _, err := ParseID(raw); err == nil || !strings.Contains(err.Error(), "positive integer") {
			t.Fatalf("ParseID(%q) error = %v, want bad request", raw, err)
		}
	}
}

func TestIsConfiguredSharedToken(t *testing.T) {
	old := conf.GlobalConfig
	t.Cleanup(func() { conf.GlobalConfig = old })
	conf.GlobalConfig = &conf.Config{Agent: conf.AgentConfig{RegisterToken: "shared-abc"}}
	if !IsConfiguredSharedToken(" shared-abc ") {
		t.Fatal("configured shared token not recognized")
	}
	if IsConfiguredSharedToken("one-time-token") || IsConfiguredSharedToken("") {
		t.Fatal("non-shared token recognized")
	}
	conf.GlobalConfig = &conf.Config{}
	if IsConfiguredSharedToken("anything") {
		t.Fatal("token recognized when shared token is unset")
	}
}

func seedUser(t *testing.T, username string, super bool) *model.User {
	t.Helper()
	user := &model.User{Username: username, PasswordHash: "x", DisplayName: username,
		IsSuperAdmin: super, Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(context.Background(), user); err != nil {
		t.Fatalf("create user %s: %v", username, err)
	}
	return user
}

func seedProject(t *testing.T, owner *model.User, role string) *model.Project {
	t.Helper()
	project := &model.Project{Name: "p-" + owner.Username, OwnerID: owner.ID}
	member := &model.ProjectMember{UserID: owner.ID, Role: role}
	if err := dao.NewProjectRepository().CreateWithMember(context.Background(), project, member); err != nil {
		t.Fatalf("create project: %v", err)
	}
	return project
}

func TestAgentScopeAndAdminAuthorization(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()
	admin := seedUser(t, "super", true)
	alice := seedUser(t, "alice", false)
	bob := seedUser(t, "bob", false)
	p1 := seedProject(t, alice, model.ProjectRoleAdmin)
	p2 := seedProject(t, bob, model.ProjectRoleAdmin)

	registered, err := svc.Register(ctx, sampleInput())
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := svc.Assign(ctx, admin, registered.ID, p1.ID, 0); err != nil {
		t.Fatalf("assign: %v", err)
	}

	// alice 是 p1 管理员：可见；bob 属于 p2：不可见。
	views, total, _, _, err := svc.ListFor(ctx, alice, 1, 20, "", "")
	if err != nil || total != 1 || len(views) != 1 {
		t.Fatalf("alice list = %d/%d err %v", total, len(views), err)
	}
	if _, _, _, _, err := svc.ListFor(ctx, bob, 1, 20, "", ""); err != nil {
		t.Fatalf("bob list: %v", err)
	}
	if _, err := svc.GetFor(ctx, bob, registered.ID); err == nil {
		t.Fatal("bob read other project's agent")
	}
	if _, err := svc.UpdateStatusFor(ctx, bob, registered.ID, model.AgentStatusBlocked); err == nil {
		t.Fatal("bob blocked other project's agent")
	}

	// 跨项目迁移：普通项目管理员不允许，超管允许。
	if _, err := svc.Assign(ctx, bob, registered.ID, p2.ID, 0); err == nil {
		t.Fatal("bob moved agent across projects")
	}
	if _, err := svc.Assign(ctx, admin, registered.ID, p2.ID, 0); err != nil {
		t.Fatalf("super admin move: %v", err)
	}

	// 未分配节点只有超管能看/改。
	orphan, err := svc.Register(ctx, RegisterInput{AgentUUID: "uuid-orphan", Hostname: "orphan",
		IP: "10.0.0.99", MAC: "aa:00:00:00:00:99"})
	if err != nil {
		t.Fatalf("register orphan: %v", err)
	}
	if _, err := svc.GetFor(ctx, alice, orphan.ID); err == nil {
		t.Fatal("alice read unassigned agent")
	}
	if _, err := svc.UpdateStatusFor(ctx, alice, orphan.ID, model.AgentStatusBlocked); err == nil {
		t.Fatal("alice blocked unassigned agent")
	}
}

func TestManualImportThenAgentRegistrationAdoptsByMAC(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()
	alice := seedUser(t, "manual-alice", false)
	project := seedProject(t, alice, model.ProjectRoleAdmin)

	manual, err := svc.CreateManual(ctx, alice, ManualInput{
		ProjectID: project.ID, Hostname: "db-01", IP: "10.9.0.1",
		MAC: "AA:BB:CC:00:11:22", AssetID: "ZC-001", ServerSubType: "physical",
	})
	if err != nil {
		t.Fatalf("manual import: %v", err)
	}
	if manual.AgentInstalled || manual.Online != model.AgentOffline {
		t.Fatalf("manual view = %+v", manual)
	}

	// 安装 agent 后按 MAC 认领同一条资产，uuid 更新、project 保留。
	claimed, err := svc.Register(ctx, RegisterInput{
		AgentUUID: "real-uuid", Hostname: "db-01", IP: "10.9.0.1",
		MAC: "aa:bb:cc:00:11:22", OSFamily: "rhel", Arch: "x86_64",
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if claimed.ID != manual.ID || !claimed.AgentInstalled || claimed.ProjectID != project.ID {
		t.Fatalf("claimed view = %+v", claimed)
	}
	if claimed.AgentUUID != "real-uuid" {
		t.Fatalf("uuid = %q", claimed.AgentUUID)
	}
}
