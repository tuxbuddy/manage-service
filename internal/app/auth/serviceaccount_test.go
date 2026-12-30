package auth

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// adminOperator 取超管操作者（创建服务账号的权限基准）。
func adminOperator(t *testing.T, s *Service) *model.User {
	t.Helper()
	user, err := s.users.GetByUsername(context.Background(), "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	return user
}

// TestServiceAccountCreateOnceDisplayAndHash 覆盖 issue #17 判据 1：
// 创建即一次性返回明文；库里只存哈希与前缀；列表视图不含明文；
// 非超管不可创建；scope 入参必须非空且合法。
func TestServiceAccountCreateOnceDisplayAndHash(t *testing.T) {
	s := newTestAuthService(t)
	ctx := context.Background()
	if _, err := s.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin := adminOperator(t, s)

	view, plaintext, err := s.CreateServiceAccount(ctx, admin, CreateServiceAccountInput{
		Name: "fuxi-backend", Description: "fuxi CI/CD", Scopes: []string{"read", "write"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !strings.HasPrefix(plaintext, APIKeyPrefix) || len(plaintext) != len(APIKeyPrefix)+43 {
		t.Fatalf("plaintext = %q (len=%d), want msk_ + 43 位随机", plaintext, len(plaintext))
	}
	if view.KeyPrefix == "" || strings.Contains(view.KeyPrefix, plaintext[len(APIKeyPrefix)+8:]) {
		t.Fatalf("key_prefix = %q 不应含明文随机段", view.KeyPrefix)
	}
	if view.Status != "active" {
		t.Fatalf("status = %q, want active", view.Status)
	}

	// 库里只存 sha256(明文)，且不落明文。
	row, err := dao.NewServiceAccountRepository().GetByID(ctx, view.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	wantHash := hashServiceAccountKey(plaintext)
	if row.KeyHash != wantHash {
		t.Fatalf("key_hash = %s, want sha256(plaintext)=%s", row.KeyHash, wantHash)
	}
	if strings.Contains(row.KeyHash, plaintext) {
		t.Fatal("key_hash 泄露明文")
	}

	// 列表只回前缀（明文绝不出现在视图序列化里）。
	views, total, _, _, err := s.ListServiceAccounts(ctx, admin, 1, 20, "", 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 1 || len(views) != 1 {
		t.Fatalf("list total=%d len=%d, want 1", total, len(views))
	}
	if views[0].KeyPrefix != view.KeyPrefix {
		t.Fatalf("list prefix = %q, want %q", views[0].KeyPrefix, view.KeyPrefix)
	}

	// 非超管拒绝创建。
	member := &model.User{ID: 999, Username: "member", Status: model.UserStatusActive}
	if _, _, err := s.CreateServiceAccount(ctx, member, CreateServiceAccountInput{
		Name: "x", Scopes: []string{"read"},
	}); err == nil {
		t.Fatal("non-super-admin 创建应被拒绝")
	}

	// scope 校验：空 / 非法。
	if _, _, err := s.CreateServiceAccount(ctx, admin, CreateServiceAccountInput{Name: "a"}); err == nil {
		t.Fatal("空 scope 应被拒绝")
	}
	if _, _, err := s.CreateServiceAccount(ctx, admin, CreateServiceAccountInput{
		Name: "a", Scopes: []string{"root"},
	}); err == nil {
		t.Fatal("非法 scope 应被拒绝")
	}
}

// TestAuthenticateServiceAccountLifecycle 覆盖鉴权链路：正确密钥通过、
// 错误/畸形密钥 401、吊销与过期 401、last_used_at 更新与节流。
func TestAuthenticateServiceAccountLifecycle(t *testing.T) {
	s := newTestAuthService(t)
	ctx := context.Background()
	if _, err := s.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin := adminOperator(t, s)

	view, plaintext, err := s.CreateServiceAccount(ctx, admin, CreateServiceAccountInput{
		Name: "auth-test", Scopes: []string{"read"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// 正确密钥：鉴权成功 + last_used_at 首次落库。
	sa, err := s.AuthenticateServiceAccount(ctx, plaintext)
	if err != nil {
		t.Fatalf("authenticate valid key: %v", err)
	}
	if sa.ID != view.ID || sa.Name != "auth-test" {
		t.Fatalf("sa = %+v, want id=%d", sa, view.ID)
	}
	if sa.LastUsedAt == nil {
		t.Fatal("last_used_at 首次鉴权后应落库")
	}
	firstUsed := *sa.LastUsedAt

	// 节流窗口内再次鉴权：last_used_at 不变（防写放大）。
	if _, err := s.AuthenticateServiceAccount(ctx, plaintext); err != nil {
		t.Fatalf("second authenticate: %v", err)
	}
	reloaded, _ := dao.NewServiceAccountRepository().GetByID(ctx, view.ID)
	if reloaded.LastUsedAt == nil || !reloaded.LastUsedAt.Equal(firstUsed) {
		t.Fatalf("窗口内 last_used_at 被刷新: %v → %v", firstUsed, reloaded.LastUsedAt)
	}
	// 窗口外（回拨 last_used_at）：再次鉴权刷新。
	old := time.Now().UTC().Add(-2 * lastUsedThrottle)
	if err := dao.NewServiceAccountRepository().TouchLastUsed(ctx, view.ID, old); err != nil {
		t.Fatalf("backdate: %v", err)
	}
	if _, err := s.AuthenticateServiceAccount(ctx, plaintext); err != nil {
		t.Fatalf("authenticate after backdate: %v", err)
	}
	reloaded, _ = dao.NewServiceAccountRepository().GetByID(ctx, view.ID)
	if reloaded.LastUsedAt == nil || !reloaded.LastUsedAt.After(old) {
		t.Fatalf("窗口外 last_used_at 未刷新: %v", reloaded.LastUsedAt)
	}

	// 错误密钥（改末位）与畸形值：统一 401 文案，不区分失败原因。
	bad := plaintext[:len(plaintext)-1] + "x"
	if bad == plaintext {
		bad = plaintext[:len(plaintext)-1] + "y"
	}
	for _, key := range []string{bad, "msk_short", "nope", ""} {
		if _, err := s.AuthenticateServiceAccount(ctx, key); err == nil {
			t.Fatalf("key %q 应鉴权失败", key)
		} else if !strings.Contains(err.Error(), "invalid api key") {
			t.Fatalf("key %q 错误文案 = %q, want invalid api key", key, err.Error())
		}
	}

	// 吊销：即时失效（幂等）。
	if err := s.RevokeServiceAccount(ctx, admin, view.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if err := s.RevokeServiceAccount(ctx, admin, view.ID); err != nil {
		t.Fatalf("revoke idempotent: %v", err)
	}
	if _, err := s.AuthenticateServiceAccount(ctx, plaintext); err == nil ||
		!strings.Contains(err.Error(), "revoked") {
		t.Fatalf("吊销后 err = %v, want revoked", err)
	}
}

// TestServiceAccountExpired 过期密钥拒绝（TTL 语义，issue #17 判据 1）。
func TestServiceAccountExpired(t *testing.T) {
	s := newTestAuthService(t)
	ctx := context.Background()
	if _, err := s.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin := adminOperator(t, s)
	view, plaintext, err := s.CreateServiceAccount(ctx, admin, CreateServiceAccountInput{
		Name: "ttl-test", Scopes: []string{"read"}, TTLHours: 1,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if view.ExpiresAt == nil {
		t.Fatal("TTLHours=1 应写入 expires_at")
	}
	// 直接把过期时间拨到过去（不等真实时间流逝）。
	past := time.Now().UTC().Add(-time.Minute)
	if err := dao.NewServiceAccountRepository().Update(ctx, view.ID,
		map[string]any{"expires_at": past}); err != nil {
		t.Fatalf("backdate expires: %v", err)
	}
	if _, err := s.AuthenticateServiceAccount(ctx, plaintext); err == nil ||
		!strings.Contains(err.Error(), "expired") {
		t.Fatalf("过期后 err = %v, want expired", err)
	}
	got, err := s.GetServiceAccount(ctx, admin, view.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != "expired" {
		t.Fatalf("status = %q, want expired", got.Status)
	}
}

// TestServiceAccountRotate 轮换：旧明文立即失效、新明文可用、同账号延续。
func TestServiceAccountRotate(t *testing.T) {
	s := newTestAuthService(t)
	ctx := context.Background()
	if _, err := s.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin := adminOperator(t, s)
	view, oldKey, err := s.CreateServiceAccount(ctx, admin, CreateServiceAccountInput{
		Name: "rotate-test", Scopes: []string{"write"},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	rotated, newKey, err := s.RotateServiceAccount(ctx, admin, view.ID)
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if newKey == oldKey {
		t.Fatal("轮换应生成新明文")
	}
	if rotated.ID != view.ID {
		t.Fatalf("轮换应保留同一账号: %d ≠ %d", rotated.ID, view.ID)
	}
	if rotated.KeyPrefix == view.KeyPrefix {
		t.Fatal("轮换应更换前缀")
	}
	if _, err := s.AuthenticateServiceAccount(ctx, oldKey); err == nil {
		t.Fatal("旧明文轮换后必须立即失效")
	}
	sa, err := s.AuthenticateServiceAccount(ctx, newKey)
	if err != nil {
		t.Fatalf("新明文应可用: %v", err)
	}
	if sa.ID != view.ID {
		t.Fatalf("新明文指向错误账号: %d", sa.ID)
	}
	// 已吊销账号不可轮换。
	if err := s.RevokeServiceAccount(ctx, admin, view.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, _, err := s.RotateServiceAccount(ctx, admin, view.ID); err == nil {
		t.Fatal("已吊销账号轮换应被拒绝")
	}
}

// TestScopeAllowsMatrix scope × 风险级别放行矩阵（issue #17 判据 2）。
func TestScopeAllowsMatrix(t *testing.T) {
	cases := []struct {
		scopes []string
		risk   string
		want   bool
	}{
		{[]string{"read"}, "read", true},
		{[]string{"read"}, "write", false},
		{[]string{"read"}, "admin", false},
		{[]string{"write"}, "read", true},
		{[]string{"write"}, "write", true},
		{[]string{"write"}, "admin", false},
		{[]string{"admin"}, "read", true},
		{[]string{"admin"}, "write", true},
		{[]string{"admin"}, "admin", true},
		{[]string{"read", "write"}, "write", true},
		{[]string{}, "read", false},
		{nil, "read", false},
	}
	for _, tc := range cases {
		if got := ScopeAllows(tc.scopes, tc.risk); got != tc.want {
			t.Errorf("ScopeAllows(%v, %q) = %v, want %v", tc.scopes, tc.risk, got, tc.want)
		}
	}
	// ParseScopes 容错读取 + NormalizeScopes 写入校验。
	if got := ParseScopes("read, read, bogus,write"); len(got) != 2 || got[0] != "read" || got[1] != "write" {
		t.Fatalf("ParseScopes = %v", got)
	}
	if _, err := NormalizeScopes([]string{"Read", "WRITE"}); err != nil {
		t.Fatalf("NormalizeScopes 大小写归一失败: %v", err)
	}
}

// TestServiceAccountPrincipal 合成主体：审计以服务身份记录（判据 3）。
func TestServiceAccountPrincipal(t *testing.T) {
	// KeyPrefix 用「非密钥形态」的占位串：真实前缀是 msk_ + 8 位 base64url，
	// 直接写成看起来像凭据的字面量会被 secret 扫描（gitleaks generic-api-key）
	// 当成泄漏而判红 —— 测试夹具不该长得像真凭据。
	sa := &model.ServiceAccount{ID: 42, Name: "fuxi", Scopes: ScopeRead, KeyPrefix: "msk_TESTPFX1",
		CreatedAt: time.Now()}
	user, meta := ServiceAccountPrincipal(sa)
	if user.Username != "svc:fuxi" {
		t.Fatalf("username = %q, want svc:fuxi", user.Username)
	}
	// #177：read scope 合成主体**不再**是超管（GET 在中间件恒判 read，
	// handler 层 IsSuperAdmin 闸门必须真实生效）。
	if user.IsSuperAdmin {
		t.Fatal("read-scope 合成主体不得为 super admin（#177）")
	}
	if meta.Src != TokenSourceAPIKey || meta.JTI != "msk_TESTPFX1" {
		t.Fatalf("meta = %+v", meta)
	}
	// admin scope 的机器凭据保留超管视图（事件面注释口径：admin scope 已过
	// 中间件 admin 风险闸——非 GET 管理路由由 RequireAuth 强制）。
	admin := &model.ServiceAccount{ID: 43, Name: "fuxi-admin", Scopes: ScopeAdmin, KeyPrefix: "msk_TESTPFX2",
		CreatedAt: time.Now()}
	adminUser, _ := ServiceAccountPrincipal(admin)
	if !adminUser.IsSuperAdmin {
		t.Fatal("admin-scope 合成主体应为 super admin")
	}
	// write scope 同样不得为超管。
	writeSA := &model.ServiceAccount{ID: 44, Name: "fuxi-write", Scopes: ScopeWrite, KeyPrefix: "msk_TESTPFX3",
		CreatedAt: time.Now()}
	writeUser, _ := ServiceAccountPrincipal(writeSA)
	if writeUser.IsSuperAdmin {
		t.Fatal("write-scope 合成主体不得为 super admin（#177）")
	}
	// ctx 装取。
	ctx := WithServiceAccount(context.Background(), sa)
	got, ok := ServiceAccountFrom(ctx)
	if !ok || got.ID != 42 {
		t.Fatalf("ServiceAccountFrom = %v %v", got, ok)
	}
	if _, ok := ServiceAccountFrom(context.Background()); ok {
		t.Fatal("无值时应 ok=false")
	}
}

func TestAgentObserverScope(t *testing.T) {
	s := newTestAuthService(t)
	ctx := t.Context()
	if _, err := s.EnsureAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	admin := adminOperator(t, s)
	project := &model.Project{Name: "delivery", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	for _, in := range []CreateServiceAccountInput{
		{Scopes: []string{ScopeObserveAgents}},
		{Scopes: []string{ScopeObserveAgents}, ProjectID: project.ID + 100},
		{Scopes: []string{ScopeRead, ScopeObserveAgents}, ProjectID: project.ID},
		{Scopes: []string{ScopeObserveAgents, ScopeAdmin}, ProjectID: project.ID},
		{Scopes: []string{ScopeObserveAgents}, ProjectID: project.ID, TTLHours: -1},
		{Scopes: []string{ScopeObserveAgents}, ProjectID: project.ID, TTLHours: 2600000},
	} {
		in.Name = "invalid"
		if _, _, err := s.CreateServiceAccount(ctx, admin, in); err == nil {
			t.Fatalf("unexpectedly accepted %+v", in)
		}
	}
	_, key, err := s.CreateServiceAccount(ctx, admin, CreateServiceAccountInput{
		Name: "delivery", ProjectID: project.ID, Scopes: []string{" AGENTS:OBSERVE "}, TTLHours: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	account, err := s.AuthenticateServiceAccount(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := ServiceAccountPrincipal(account)
	if u.IsSuperAdmin || !AllowsServiceRequest(account, "read", true) ||
		AllowsServiceRequest(account, "read", false) || AllowsServiceRequest(account, "write", true) ||
		AllowsServiceRequest(account, "admin", true) {
		t.Fatal("observer must only have read access to observations")
	}
	account.Scopes += ",read"
	if AllowsServiceRequest(account, "read", true) || AllowsServiceRequest(account, "read", false) {
		t.Fatal("malformed mixed scope must fail closed")
	}
}

func TestExclusiveProjectKeys(t *testing.T) {
	s := newTestAuthService(t)
	ctx := t.Context()
	if _, err := s.EnsureAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	admin := adminOperator(t, s)
	project := &model.Project{Name: "integration", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{ScopeReadAgents, ScopeReadRepositories, ScopeCommandStatus, ScopeObserveAgents} {
		for _, bad := range []CreateServiceAccountInput{
			{Scopes: []string{scope}},
			{Scopes: []string{scope}, ProjectID: project.ID + 100},
			{Scopes: []string{scope, ScopeRead}, ProjectID: project.ID},
			{Scopes: []string{scope, ScopeAdmin}, ProjectID: project.ID},
		} {
			bad.Name = "denied"
			if _, _, err := s.CreateServiceAccount(ctx, admin, bad); err == nil {
				t.Fatalf("accepted %v", bad)
			}
		}
		view, key, err := s.CreateServiceAccount(ctx, admin, CreateServiceAccountInput{Name: scope, Scopes: []string{scope}, ProjectID: project.ID})
		if err != nil {
			t.Fatal(err)
		}
		_, next, err := s.RotateServiceAccount(ctx, admin, view.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.AuthenticateServiceAccount(ctx, key); err == nil {
			t.Fatal("rotated credential still works")
		}
		sa, err := s.AuthenticateServiceAccount(ctx, next)
		if err != nil {
			t.Fatal(err)
		}
		u, _ := ServiceAccountPrincipal(sa)
		if u.IsSuperAdmin || !AllowsServiceOperation(sa, "read", scope) || AllowsServiceOperation(sa, "read", "") || AllowsServiceOperation(sa, "write", scope) || AllowsServiceOperation(sa, "admin", scope) {
			t.Fatal(scope)
		}
		scoped := WithServiceAccount(ctx, sa)
		if bound, err := ReadProject(scoped, scope); err != nil || bound != project.ID {
			t.Fatal("rotation lost project")
		}
		for _, raw := range []string{"", scope + ",read", "admin," + scope, "unknown,read", " " + scope, scope + "," + ScopeReadAgents} {
			malformed := *sa
			malformed.Scopes = raw
			if AllowsServiceOperation(&malformed, "read", scope) || AllowsServiceOperation(&malformed, "read", "") {
				t.Fatal("malformed scope accepted", raw)
			}
			if id, ok := BoundProject(WithServiceAccount(ctx, &malformed)); !ok || id != 0 {
				t.Fatal("invalid project fallback")
			}
		}
		if err := s.RevokeServiceAccount(ctx, admin, view.ID); err != nil {
			t.Fatal(err)
		}
		if _, err = s.AuthenticateServiceAccount(ctx, next); err == nil {
			t.Fatal("revoked credential still works")
		}
	}
}
