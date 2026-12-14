package middleware

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newIdemTestEnv 内存库 + 固定操作者 + 幂等中间件 + 计数 handler。
// handler 每执行一次 counter 自增并返回带执行序号的 JSON——回放若重新
// 执行，序号会变，测试即能断言「未产生新副作用」。
func newIdemTestEnv(t *testing.T) (*server.Hertz, *atomic.Int64) {
	t.Helper()
	// 文件库 + WAL：并发同键测试要真实并发写，共享缓存内存库会撞
	// SQLITE_LOCKED（busy_timeout 治不了，见 internal/repo/db/database.go）。
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite",
		DBName: filepath.Join(t.TempDir(), "idem.db")}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}

	var counter atomic.Int64
	operator := &model.User{ID: 7, Username: "idem-tester"}

	h := server.New()
	// 注入操作者（等价 RequireAuth 成功后的 ctx 形态）。
	h.Use(func(ctx context.Context, c *app.RequestContext) {
		c.Next(authsvc.WithUser(ctx, operator))
	})
	h.Use(Idempotency(dao.NewIdempotencyRepository(), IdempotencyConfig{
		Retention: 24 * time.Hour,
	}))
	// 与生产同模板的受保护端点。
	h.POST("/api/v1/projects/:project_id/commands/:command_id/run",
		func(ctx context.Context, c *app.RequestContext) {
			n := counter.Add(1)
			c.JSON(http.StatusOK, map[string]any{"seq": n, "ok": true})
		})
	return h, &counter
}

func performIdem(h *server.Hertz, key, body string) *ut.ResponseRecorder {
	headers := []ut.Header{{Key: "Content-Type", Value: "application/json"}}
	if key != "" {
		headers = append(headers, ut.Header{Key: "Idempotency-Key", Value: key})
	}
	return ut.PerformRequest(h.Engine, http.MethodPost,
		"/api/v1/projects/3/commands/9/run",
		&ut.Body{Body: strings.NewReader(body), Len: len(body)}, headers...)
}

// 同键同请求体的重复请求必须逐字节回放首次响应，且不产生新副作用
// （判据 1/4：同键返回首次结果、响应形态一致）。
func TestIdempotencyReplaysFirstResponseByteEqual(t *testing.T) {
	h, counter := newIdemTestEnv(t)

	first := performIdem(h, "key-1", `{"agent_ids":[1]}`)
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200", first.Code)
	}
	second := performIdem(h, "key-1", `{"agent_ids":[1]}`)
	if second.Code != http.StatusOK {
		t.Fatalf("second status = %d, want 200", second.Code)
	}
	if first.Body.String() != second.Body.String() {
		t.Fatalf("replay body = %s, want byte-equal %s", second.Body.String(), first.Body.String())
	}
	if got := second.Header().Get("Idempotency-Replayed"); got != "true" {
		t.Errorf("Idempotency-Replayed header = %q, want true", got)
	}
	if n := counter.Load(); n != 1 {
		t.Fatalf("handler executed %d times, want 1 (回放不得产生新副作用)", n)
	}
}

// 同键不同请求体 = 键复用，必须 409 而不是静默执行第二个副作用。
func TestIdempotencyConflictOnDifferentBody(t *testing.T) {
	h, counter := newIdemTestEnv(t)

	if got := performIdem(h, "key-2", `{"agent_ids":[1]}`); got.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200", got.Code)
	}
	conflict := performIdem(h, "key-2", `{"agent_ids":[2]}`)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409; body=%s", conflict.Code, conflict.Body)
	}
	if n := counter.Load(); n != 1 {
		t.Fatalf("handler executed %d times, want 1 (冲突请求不得执行)", n)
	}
}

// 无幂等键 = 旧行为：每次请求都执行（判据：no-key 走 legacy 路径）。
func TestIdempotencyNoKeyIsLegacyBehavior(t *testing.T) {
	h, counter := newIdemTestEnv(t)

	if got := performIdem(h, "", `{"agent_ids":[1]}`); got.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200", got.Code)
	}
	if got := performIdem(h, "", `{"agent_ids":[1]}`); got.Code != http.StatusOK {
		t.Fatalf("second status = %d, want 200", got.Code)
	}
	if n := counter.Load(); n != 2 {
		t.Fatalf("handler executed %d times, want 2 (无键必须保持旧行为)", n)
	}
}

// 请求体 idempotency_key 字段是头缺省时的兜底入口。
func TestIdempotencyKeyFromBodyField(t *testing.T) {
	h, counter := newIdemTestEnv(t)

	body := `{"agent_ids":[1],"idempotency_key":"body-key"}`
	if got := performIdem(h, "", body); got.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200", got.Code)
	}
	second := performIdem(h, "", body)
	if second.Code != http.StatusOK {
		t.Fatalf("second status = %d, want 200", second.Code)
	}
	if performIdem(h, "", body).Body.String() != second.Body.String() {
		t.Fatal("body-field key replay not byte-equal")
	}
	if n := counter.Load(); n != 1 {
		t.Fatalf("handler executed %d times, want 1", n)
	}
}

// 崩溃恢复：in-progress 占位租约过期后，同键请求必须接管重新执行
// （判据：crashed in-progress → expired → reprocess）。
func TestIdempotencyCrashRecoveryAfterLeaseExpiry(t *testing.T) {
	h, counter := newIdemTestEnv(t)
	store := dao.NewIdempotencyRepository()
	ctx := context.Background()

	// 模拟「上次处理到一半进程崩溃」：留下已过期的 in-progress 行。
	scope := dao.IdemScope{
		ProjectID: 3, OperatorID: 7,
		Endpoint: "POST /api/v1/projects/:project_id/commands/:command_id/run",
		Key:      "crash-key",
	}
	stale := &model.IdempotencyRecord{
		ProjectID: scope.ProjectID, OperatorID: scope.OperatorID,
		Endpoint: scope.Endpoint, IdemKey: scope.Key,
		RequestHash: requestHash(http.MethodPost, "/api/v1/projects/3/commands/9/run",
			[]byte(`{"agent_ids":[1]}`)),
		Status:    model.IdemStatusInProgress,
		ExpiresAt: time.Now().UTC().Add(-time.Minute),
		CreatedAt: time.Now().UTC().Add(-time.Hour),
		UpdatedAt: time.Now().UTC().Add(-time.Hour),
	}
	if err := db.GetDB().Create(stale).Error; err != nil {
		t.Fatalf("seed stale record: %v", err)
	}

	got := performIdem(h, "crash-key", `{"agent_ids":[1]}`)
	if got.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (过期占位必须可接管重放执行); body=%s", got.Code, got.Body)
	}
	if n := counter.Load(); n != 1 {
		t.Fatalf("handler executed %d times, want 1", n)
	}
	// 接管后落成 completed 快照。
	rec, err := store.Get(ctx, scope)
	if err != nil || rec == nil {
		t.Fatalf("get record: %v, rec=%v", err, rec)
	}
	if rec.Status != model.IdemStatusCompleted {
		t.Fatalf("status after takeover = %s, want completed", rec.Status)
	}
}

// TTL 清理：过期行按保留期删除（判据：保留期 + TTL 后过期语义）。
func TestIdempotencyTTLcleanup(t *testing.T) {
	_, _ = newIdemTestEnv(t)
	store := dao.NewIdempotencyRepository()
	ctx := context.Background()

	mk := func(key string, expires time.Time) {
		row := &model.IdempotencyRecord{
			ProjectID: 1, OperatorID: 1, Endpoint: "POST /x", IdemKey: key,
			RequestHash: "h", Status: model.IdemStatusCompleted,
			ExpiresAt: expires, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		if err := db.GetDB().Create(row).Error; err != nil {
			t.Fatalf("seed %s: %v", key, err)
		}
	}
	mk("expired", time.Now().UTC().Add(-time.Hour))
	mk("fresh", time.Now().UTC().Add(time.Hour))

	deleted, err := store.DeleteExpired(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("delete expired: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}
	if rec, _ := store.Get(ctx, dao.IdemScope{ProjectID: 1, OperatorID: 1, Endpoint: "POST /x", Key: "fresh"}); rec == nil {
		t.Fatal("fresh record must survive TTL cleanup")
	}
	if rec, _ := store.Get(ctx, dao.IdemScope{ProjectID: 1, OperatorID: 1, Endpoint: "POST /x", Key: "expired"}); rec != nil {
		t.Fatal("expired record must be removed")
	}
}

// 并发同键：只有一个请求真正执行（判据 3：并发去重，不能靠查后写）。
func TestIdempotencyConcurrentSameKeyExecutesOnce(t *testing.T) {
	h, counter := newIdemTestEnv(t)

	const workers = 8
	var wg sync.WaitGroup
	codes := make([]int, workers)
	bodies := make([]string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp := performIdem(h, "concurrent-key", `{"agent_ids":[1]}`)
			codes[i] = resp.Code
			bodies[i] = resp.Body.String()
		}(i)
	}
	wg.Wait()

	if n := counter.Load(); n != 1 {
		t.Fatalf("handler executed %d times, want exactly 1 (并发同键只执行一次)", n)
	}
	for i := 0; i < workers; i++ {
		if codes[i] != http.StatusOK {
			t.Errorf("worker %d status = %d, want 200 (等待后应回放)", i, codes[i])
			continue
		}
		if bodies[i] != bodies[0] {
			t.Errorf("worker %d body = %s, want byte-equal %s", i, bodies[i], bodies[0])
		}
	}
}

// 未登记端点不受幂等中间件影响（只保护点名的三类写端点）。
func TestIdempotencyUnlistedEndpointBypasses(t *testing.T) {
	h, counter := newIdemTestEnv(t)
	h.POST("/api/v1/other", func(ctx context.Context, c *app.RequestContext) {
		c.JSON(http.StatusOK, map[string]any{"n": counter.Add(1)})
	})

	for i := 0; i < 2; i++ {
		body := `{}`
		rec := ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/other",
			&ut.Body{Body: strings.NewReader(body), Len: len(body)},
			ut.Header{Key: "Idempotency-Key", Value: "k"},
			ut.Header{Key: "Content-Type", Value: "application/json"})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
	}
	if n := counter.Load(); n != 2 {
		t.Fatalf("handler executed %d times, want 2 (未登记端点不走幂等)", n)
	}
}

// 请求指纹对方法+路径+体敏感：同键不同路径（不同资源）判冲突。
func TestIdempotencyHashCoversPath(t *testing.T) {
	hashA := requestHash("POST", "/api/v1/projects/3/commands/9/run", []byte(`{}`))
	hashB := requestHash("POST", "/api/v1/projects/3/commands/10/run", []byte(`{}`))
	if hashA == hashB {
		t.Fatal("hash must cover path so同键不同资源判冲突")
	}
	if len(hashA) != 64 {
		t.Fatalf("hash len = %d, want sha256 hex 64", len(hashA))
	}
	_ = fmt.Sprintf("%s", hashA)
}
