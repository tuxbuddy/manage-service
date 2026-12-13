package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestRegisterTokenLifecycle(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	admin := &model.User{Username: "root", PasswordHash: "x", DisplayName: "root",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := db.GetDB().Create(admin).Error; err != nil {
		t.Fatalf("create admin: %v", err)
	}
	member := &model.User{Username: "member", PasswordHash: "x", DisplayName: "member",
		Status: model.UserStatusActive}
	if err := db.GetDB().Create(member).Error; err != nil {
		t.Fatalf("create member: %v", err)
	}

	if _, _, err := svc.CreateRegisterToken(ctx, member, "", 0); err == nil {
		t.Fatal("non-super-admin issued a register token")
	} else {
		assertBizError(t, err, apperrors.CodeForbidden)
	}

	view, plain, err := svc.CreateRegisterToken(ctx, admin, "node-1", 0)
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	if !strings.HasPrefix(plain, registerTokenPrefix) || !strings.HasPrefix(view.TokenPrefix, registerTokenPrefix) {
		t.Fatalf("unexpected token: %q / %q", plain, view.TokenPrefix)
	}
	if time.Until(view.ExpiresAt) < 23*time.Hour {
		t.Fatalf("default ttl too short: %v", view.ExpiresAt)
	}

	result, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{RegisterToken: plain})
	if err != nil {
		t.Fatalf("register with token: %v", err)
	}
	if !strings.HasPrefix(result.AgentToken, agentTokenPrefix) {
		t.Fatalf("unexpected agent token: %q", result.AgentToken)
	}
	agent, err := svc.Authenticate(ctx, result.Agent.ID, result.AgentToken)
	if err != nil || agent.ID != result.Agent.ID {
		t.Fatalf("authenticate agent token: %+v err %v", agent, err)
	}
	if _, err := svc.Authenticate(ctx, result.Agent.ID, "mat_wrong"); err == nil {
		t.Fatal("wrong agent token accepted")
	} else {
		assertBizError(t, err, apperrors.CodeUnauthorized)
	}

	// 一次性：同一令牌不能再次注册
	second := sampleInput()
	second.AgentUUID = "uuid-0002"
	second.MAC = "aa:bb:cc:dd:ee:02"
	if _, err := svc.RegisterWithOptions(ctx, second, RegisterOptions{RegisterToken: plain}); err == nil {
		t.Fatal("reused register token accepted")
	} else {
		assertBizError(t, err, apperrors.CodeConflict)
	}

	// 令牌已绑定到首个 agent
	var stored model.AgentRegisterToken
	if err := db.GetDB().First(&stored, view.ID).Error; err != nil {
		t.Fatalf("load token: %v", err)
	}
	if stored.UsedByAgentID != result.Agent.ID || stored.UsedAt == nil {
		t.Fatalf("token not bound: %+v", stored)
	}

	// 过期令牌
	_, expiredPlain, err := svc.CreateRegisterToken(ctx, admin, "expired", time.Hour)
	if err != nil {
		t.Fatalf("create expired token: %v", err)
	}
	if err := db.GetDB().Model(&model.AgentRegisterToken{}).
		Where("token_prefix = ?", expiredPlain[:12]).
		Update("expires_at", time.Now().Add(-time.Minute)).Error; err != nil {
		t.Fatalf("expire token: %v", err)
	}
	third := sampleInput()
	third.AgentUUID = "uuid-0003"
	third.MAC = "aa:bb:cc:dd:ee:03"
	if _, err := svc.RegisterWithOptions(ctx, third, RegisterOptions{RegisterToken: expiredPlain}); err == nil {
		t.Fatal("expired register token accepted")
	} else {
		assertBizError(t, err, apperrors.CodeUnauthorized)
	}

	if _, err := svc.RegisterWithOptions(ctx, third, RegisterOptions{RegisterToken: "not-a-token"}); err == nil {
		t.Fatal("malformed register token accepted")
	} else {
		assertBizError(t, err, apperrors.CodeUnauthorized)
	}

	// 列表只对超管开放
	if _, _, _, _, err := svc.ListRegisterTokens(ctx, admin, 0, 0); err != nil {
		t.Fatalf("admin list tokens: %v", err)
	}
	if _, _, _, _, err := svc.ListRegisterTokens(ctx, member, 0, 0); err == nil {
		t.Fatal("member listed register tokens")
	} else {
		assertBizError(t, err, apperrors.CodeForbidden)
	}
}

// registerInputWith 构造不同 UUID/MAC 的注册入参（三种凭据用例各自独立建节点）。
func registerInputWith(uuid, mac string) RegisterInput {
	in := sampleInput()
	in.AgentUUID = uuid
	in.MAC = mac
	return in
}

// 三种注册凭据的应用层边界（issue #2）：
//   - 无令牌：应用层放行（开放模式的边界由中间件按 SERVER_MODE 收紧）；
//   - 一次性令牌：注册成功、令牌原子占用并绑定节点；
//   - 共享令牌值：不带 mrt_ 前缀，业务层按一次性令牌校验直接拒绝——
//     共享令牌注册路径在 onetime_token_only 模式下由中间件先一步拦截。
func TestRegisterCredentialBoundary(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()
	admin := &model.User{Username: "root", PasswordHash: "x", DisplayName: "root",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := db.GetDB().Create(admin).Error; err != nil {
		t.Fatalf("create admin: %v", err)
	}

	// 无令牌：应用层放行，节点可注册。
	if _, err := svc.RegisterWithOptions(ctx, registerInputWith("uuid-none", "aa:bb:cc:00:00:01"),
		RegisterOptions{}); err != nil {
		t.Fatalf("register without token: %v", err)
	}

	// 一次性令牌：注册成功且令牌被占用绑定。
	_, plain, err := svc.CreateRegisterToken(ctx, admin, "boundary", 0)
	if err != nil {
		t.Fatalf("create register token: %v", err)
	}
	result, err := svc.RegisterWithOptions(ctx, registerInputWith("uuid-onetime", "aa:bb:cc:00:00:02"),
		RegisterOptions{RegisterToken: plain})
	if err != nil {
		t.Fatalf("register with one-time token: %v", err)
	}
	var stored model.AgentRegisterToken
	if err := db.GetDB().Where("used_by_agent_id = ?", result.Agent.ID).First(&stored).Error; err != nil {
		t.Fatalf("load bound token: %v", err)
	}
	if stored.UsedAt == nil {
		t.Fatal("one-time token not consumed")
	}
	// 复用同一令牌：Conflict。
	if _, err := svc.RegisterWithOptions(ctx, registerInputWith("uuid-onetime-2", "aa:bb:cc:00:00:03"),
		RegisterOptions{RegisterToken: plain}); err == nil {
		t.Fatal("reused one-time token accepted")
	} else {
		assertBizError(t, err, apperrors.CodeConflict)
	}

	// 共享令牌值：业务层拒绝（invalid register token）。
	_, err = svc.RegisterWithOptions(ctx, registerInputWith("uuid-shared", "aa:bb:cc:00:00:04"),
		RegisterOptions{RegisterToken: "legacy-shared-secret"})
	if err == nil {
		t.Fatal("shared token value accepted as register token")
	} else {
		assertBizError(t, err, apperrors.CodeUnauthorized)
	}
}
