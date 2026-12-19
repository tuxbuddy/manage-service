// token_lifecycle_test.go issue #34：per-agent 接入令牌的有效期与吊销——
// TTL 配置下签发即带过期时间、到期 401；超管吊销后接入 401、重新注册轮换恢复。
package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// withAgentTokenTTL 在测试期间配置 AGENT_TOKEN_TTL_HOURS（NewService 构造期
// 固化，须在 newTestService 之前调用），结束时还原。
func withAgentTokenTTL(t *testing.T, hours int) {
	t.Helper()
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Agent: conf.AgentConfig{TokenTTLHours: hours}}
	t.Cleanup(func() { conf.GlobalConfig = old })
}

// TestAgentTokenTTLExpiry 配置 TTL 时：注册签发的令牌带过期时间（≈TTL），
// Authenticate 通过；强制过期后同一令牌 401（判据「有效期」）。
func TestAgentTokenTTLExpiry(t *testing.T) {
	withAgentTokenTTL(t, 1)
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	result, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if result.AgentToken == "" {
		t.Fatal("register must return agent token")
	}
	if _, err := svc.Authenticate(ctx, result.Agent.ID, result.AgentToken); err != nil {
		t.Fatalf("authenticate before expiry: %v", err)
	}

	row, err := svc.repo.GetByID(ctx, result.Agent.ID)
	if err != nil {
		t.Fatalf("load agent: %v", err)
	}
	if row.AuthTokenExpiresAt == nil {
		t.Fatal("token expiry must be set when AGENT_TOKEN_TTL_HOURS > 0")
	}
	if remain := time.Until(*row.AuthTokenExpiresAt); remain < 50*time.Minute || remain > time.Hour {
		t.Fatalf("token expiry remain = %v, want ~1h", remain)
	}

	// 强制过期：同一令牌立即 401（错误文案点名 expired，区别于令牌错误）。
	past := time.Now().UTC().Add(-time.Minute)
	if err := db.GetDB().Model(&model.Agent{}).Where("id = ?", result.Agent.ID).
		Update("auth_token_expires_at", past).Error; err != nil {
		t.Fatalf("force expire: %v", err)
	}
	// 直接改库绕过了注册轮换的缓存失效点：清掉鉴权缓存模拟下一次回源校验
	// （单机本地 map / Redis 模式都有 5min 快照，真实过期场景由注册时写入并经回源命中）。
	invalidateAgentAuthCache(ctx, result.Agent.ID)
	_, err = svc.Authenticate(ctx, result.Agent.ID, result.AgentToken)
	assertBizError(t, err, apperrors.CodeUnauthorized)
	if !strings.Contains(err.Error(), "expired") {
		t.Fatalf("err = %v, want expired message", err)
	}
}

// TestAgentTokenNoExpiryByDefault 缺省（TTL=0）：不过期——存量与新开环境
// 行为零变化（agent 侧自动轮换未上线前不强制，issue #34 注释口径）。
func TestAgentTokenNoExpiryByDefault(t *testing.T) {
	withAgentTokenTTL(t, 0)
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	result, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	row, err := svc.repo.GetByID(ctx, result.Agent.ID)
	if err != nil {
		t.Fatalf("load agent: %v", err)
	}
	if row.AuthTokenExpiresAt != nil {
		t.Fatalf("expiry = %v, want nil (disabled by default)", row.AuthTokenExpiresAt)
	}
	if _, err := svc.Authenticate(ctx, result.Agent.ID, result.AgentToken); err != nil {
		t.Fatalf("authenticate: %v", err)
	}
}

// TestRevokeAgentTokenLifecycle 超管吊销 → 接入 401 → 重新注册轮换恢复；
// 越权 403、未知节点 404、重复吊销幂等、视图暴露 token_revoked。
func TestRevokeAgentTokenLifecycle(t *testing.T) {
	withAgentTokenTTL(t, 0)
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	result, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	agentID := result.Agent.ID
	if _, err := svc.Authenticate(ctx, agentID, result.AgentToken); err != nil {
		t.Fatalf("authenticate before revoke: %v", err)
	}

	superadmin := &model.User{ID: 1, Username: "admin", IsSuperAdmin: true}
	plainUser := &model.User{ID: 2, Username: "alice"}

	// 越权：非超管吊销 → 403。
	err = svc.RevokeAgentToken(ctx, plainUser, agentID)
	assertBizError(t, err, apperrors.CodeForbidden)
	// 未知节点 → 404。
	err = svc.RevokeAgentToken(ctx, superadmin, 999999)
	assertBizError(t, err, apperrors.CodeNotFound)
	// 未登录 → 401。
	err = svc.RevokeAgentToken(ctx, nil, agentID)
	assertBizError(t, err, apperrors.CodeUnauthorized)

	// 吊销：接入立即 401，视图标记 token_revoked。
	if err := svc.RevokeAgentToken(ctx, superadmin, agentID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	_, err = svc.Authenticate(ctx, agentID, result.AgentToken)
	assertBizError(t, err, apperrors.CodeUnauthorized)
	view, err := svc.Get(ctx, agentID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !view.TokenRevoked {
		t.Fatal("view.token_revoked must be true after revoke")
	}

	// 幂等：重复吊销仍成功。
	if err := svc.RevokeAgentToken(ctx, superadmin, agentID); err != nil {
		t.Fatalf("second revoke: %v", err)
	}

	// 重新注册轮换：同一 uuid 幂等更新签发新令牌，接入恢复。
	result2, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("re-register: %v", err)
	}
	if result2.AgentToken == result.AgentToken {
		t.Fatal("re-register must rotate the agent token")
	}
	if _, err := svc.Authenticate(ctx, agentID, result2.AgentToken); err != nil {
		t.Fatalf("authenticate after rotation: %v", err)
	}
	view, err = svc.Get(ctx, agentID)
	if err != nil {
		t.Fatalf("get after rotation: %v", err)
	}
	if view.TokenRevoked {
		t.Fatal("view.token_revoked must be false after rotation")
	}
}
