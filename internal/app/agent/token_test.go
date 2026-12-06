package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	apperrors "github.com/yi-nology/manage-service/internal/pkg/errors"
	"github.com/yi-nology/manage-service/internal/repo/db"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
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
