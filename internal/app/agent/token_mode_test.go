package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// setRegisterMode 临时切换全局配置的运行模式与共享注册令牌，测试结束恢复。
func setRegisterMode(t *testing.T, mode, sharedToken string, allowShared bool) {
	t.Helper()
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Server: conf.ServerConfig{Mode: mode},
		Agent:  conf.AgentConfig{RegisterToken: sharedToken, AllowSharedRegister: allowShared},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })
}

// newModeAdmin 在当前库中创建一个超级管理员并返回。
func newModeAdmin(t *testing.T) *model.User {
	t.Helper()
	admin := &model.User{Username: "root-mode", PasswordHash: "x", DisplayName: "root",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := db.GetDB().Create(admin).Error; err != nil {
		t.Fatalf("create admin: %v", err)
	}
	return admin
}

// TestReleaseModeRejectsSharedToken：release 模式默认收紧注册边界——
// 共享令牌与无令牌注册都拒绝，只接受未使用的一次性注册令牌。
func TestReleaseModeRejectsSharedToken(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()
	setRegisterMode(t, "release", "shared-secret-001", false)

	// 共享令牌注册被明确拒绝，错误信息点名共享令牌与替代方案
	if _, err := svc.RegisterWithOptions(ctx, sampleInput(),
		RegisterOptions{RegisterToken: "shared-secret-001"}); err == nil {
		t.Fatal("shared register token accepted in release mode")
	} else {
		assertBizError(t, err, apperrors.CodeUnauthorized)
		if !strings.Contains(err.Error(), "shared register token is rejected") {
			t.Fatalf("unclear rejection message: %v", err)
		}
	}

	// 无令牌注册同样被拒绝
	if _, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{}); err == nil {
		t.Fatal("tokenless register accepted in release mode")
	} else {
		assertBizError(t, err, apperrors.CodeUnauthorized)
		if !strings.Contains(err.Error(), "one-time register token required") {
			t.Fatalf("unclear tokenless message: %v", err)
		}
	}

	// 一次性令牌在 release 模式正常注册
	admin := newModeAdmin(t)
	_, plain, err := svc.CreateRegisterToken(ctx, admin, "release-ok", 0)
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	if view, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{RegisterToken: plain}); err != nil ||
		view.Agent.ID == 0 {
		t.Fatalf("one-time token register in release mode: view=%+v err=%v", view, err)
	}

	// 显式放开（AGENT_ALLOW_SHARED_REGISTER=true）后共享令牌恢复可用
	setRegisterMode(t, "release", "shared-secret-001", true)
	if view, err := svc.RegisterWithOptions(ctx, sampleInput(),
		RegisterOptions{RegisterToken: "shared-secret-001"}); err != nil || view.Agent.ID == 0 {
		t.Fatalf("shared register should pass when explicitly allowed: view=%+v err=%v", view, err)
	}
}

// TestDebugModeAcceptsSharedToken：debug 模式保留共享令牌注册的兼容语义，
// 不要求一次性令牌，也不消费任何令牌。
func TestDebugModeAcceptsSharedToken(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()
	setRegisterMode(t, "debug", "shared-secret-002", false)

	view, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{RegisterToken: "shared-secret-002"})
	if err != nil || view.Agent.ID == 0 {
		t.Fatalf("shared token register in debug mode: view=%+v err=%v", view, err)
	}

	// debug 下无令牌也放行（共享令牌为空即开放注册）
	second := sampleInput()
	second.AgentUUID = "uuid-debug-2"
	second.MAC = "aa:bb:cc:dd:ee:12"
	if _, err := svc.RegisterWithOptions(ctx, second, RegisterOptions{}); err != nil {
		t.Fatalf("tokenless register in debug mode: %v", err)
	}

	// 共享令牌不应被误消费成一次性令牌：注册令牌表应为空
	var count int64
	if err := db.GetDB().Model(&model.AgentRegisterToken{}).Count(&count).Error; err != nil {
		t.Fatalf("count tokens: %v", err)
	}
	if count != 0 {
		t.Fatalf("shared token must not be consumed as one-time token, rows=%d", count)
	}
}

// TestRevokedRegisterTokenRejected：吊销后的令牌即使未过期、未使用也不能注册；
// 吊销接口仅超管可用，重复吊销返回冲突。
func TestRevokedRegisterTokenRejected(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()
	setRegisterMode(t, "debug", "", false)
	admin := newModeAdmin(t)
	member := &model.User{Username: "member-mode", PasswordHash: "x", DisplayName: "m",
		Status: model.UserStatusActive}
	if err := db.GetDB().Create(member).Error; err != nil {
		t.Fatalf("create member: %v", err)
	}

	view, plain, err := svc.CreateRegisterToken(ctx, admin, "revoke-me", 0)
	if err != nil {
		t.Fatalf("create token: %v", err)
	}

	// 非超管不能吊销
	if err := svc.RevokeRegisterToken(ctx, member, view.ID); err == nil {
		t.Fatal("member revoked a register token")
	} else {
		assertBizError(t, err, apperrors.CodeForbidden)
	}

	// 吊销成功后注册被拒
	if err := svc.RevokeRegisterToken(ctx, admin, view.ID); err != nil {
		t.Fatalf("revoke token: %v", err)
	}
	if _, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{RegisterToken: plain}); err == nil {
		t.Fatal("revoked register token accepted")
	} else {
		assertBizError(t, err, apperrors.CodeUnauthorized)
		if !strings.Contains(err.Error(), "revoked") {
			t.Fatalf("unclear revoked message: %v", err)
		}
	}

	// 重复吊销返回冲突；不存在的令牌返回 404
	assertBizError(t, svc.RevokeRegisterToken(ctx, admin, view.ID), apperrors.CodeConflict)
	assertBizError(t, svc.RevokeRegisterToken(ctx, admin, 99999), apperrors.CodeNotFound)

	// 列表视图带出 revoked_at
	rows, _, _, _, err := svc.ListRegisterTokens(ctx, admin, 1, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("list tokens: rows=%d err=%v", len(rows), err)
	}
	if rows[0].RevokedAt == nil {
		t.Fatalf("revoked_at missing in view: %+v", rows[0])
	}
}

// TestConsumeRegisterTokenIsAtomic：并发注册共用同一令牌时，恰好一个成功。
func TestConsumeRegisterTokenIsAtomic(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()
	setRegisterMode(t, "debug", "", false)
	admin := newModeAdmin(t)

	_, plain, err := svc.CreateRegisterToken(ctx, admin, "atomic", 0)
	if err != nil {
		t.Fatalf("create token: %v", err)
	}

	const workers = 8
	var success atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			in := sampleInput()
			in.AgentUUID = fmt.Sprintf("uuid-atomic-%02d", n)
			in.MAC = fmt.Sprintf("aa:bb:cc:%02x:%02x", n, n)
			<-start
			if _, err := svc.RegisterWithOptions(ctx, in, RegisterOptions{RegisterToken: plain}); err == nil {
				success.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if success.Load() != 1 {
		t.Fatalf("exactly one registration should win, got %d", success.Load())
	}
	var row model.AgentRegisterToken
	err = db.GetDB().Where("token_prefix = ?", plain[:12]).First(&row).Error
	if err != nil {
		t.Fatalf("load token: %v", err)
	}
	if row.UsedAt == nil || row.UsedByAgentID == 0 {
		t.Fatalf("token not bound to winner: %+v", row)
	}
}
