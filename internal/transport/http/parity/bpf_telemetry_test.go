// bpf_telemetry_test.go bpf 遥测查询 REST 端点的 handler 层回归（issue #8
// 验收第 2 条「提供 API 与测试」）：真实 Hertz 栈 + 内存库，覆盖路由参数、
// 响应信封与鉴权边界。
package parity

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	bpfsvc "github.com/tuxbuddy/manage-service/internal/app/bpftelemetry"
	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	"github.com/tuxbuddy/manage-service/internal/app/services"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newBPFHandlerEnv 内存库 + 管理员 JWT + 挂好 BPF 查询路由的 Hertz 实例。
func newBPFHandlerEnv(t *testing.T) (h *server.Hertz, token string, agentID uint64) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Auth: conf.AuthConfig{JWTSecret: "bpf-test", TokenTTLHours: 1, AdminInitialPassword: "bpf-pass"},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	// 管理员由 EnsureAdmin 用 AdminInitialPassword 创建（预建行会绕过
	// 密码初始化，导致登录失败），先建管理员再建项目成员。
	auth := authsvc.NewService()
	if _, err := auth.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	project := &model.Project{Name: "bpf-api", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "uuid-bpf-api", ProjectID: project.ID, Hostname: "node-bpf",
		IP: "10.0.0.10", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}

	_, token, err = auth.Login(ctx, "admin", "bpf-pass")
	if err != nil {
		t.Fatalf("login: %v", err)
	}

	// 服务装载（绑定本用例内存库）；测试结束解绑类型化委托，避免其他
	// 用例拿到本用例的 DB 句柄。
	services.Init()
	t.Cleanup(func() { plugindata.SetTypedHandler(nil) })

	h = server.New()
	// 复刻生产的 RequireAuth：REST 查询路径校验 JWT 并注入用户。
	h.Use(func(ctx context.Context, c *app.RequestContext) {
		token := strings.TrimPrefix(string(c.GetHeader("Authorization")), "Bearer ")
		user, err := auth.Authenticate(ctx, token)
		if err != nil {
			resp.Fail(ctx, c, err)
			c.Abort()
			return
		}
		c.Next(authsvc.WithUser(ctx, user))
	})
	RegisterBPFTelemetry(h)
	return h, token, agent.ID
}

func rfc3339BPF(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

// histogramPayload 直方图批次（data_type=41，桶分布与黄金向量同构）。
func histogramPayload(t *testing.T, observedAt string) *plugindata.TypedPayload {
	t.Helper()
	raw := `{"schema":"bpf-event/v1","kind":"blockio.latency","observed_at":"` + observedAt + `",` +
		`"unit":"microseconds","resource_id":"res-node-1",` +
		`"buckets":[{"le":10,"count":2},{"le":50,"count":6},{"le":100,"count":10}],` +
		`"labels":{"pid":42,"comm":"ffmpeg"}}`
	payload, err := plugindata.DecodeTyped(pluginDataShell("ebpf_sensor", plugindata.DataTypeBPFHistogram, raw))
	if err != nil {
		t.Fatalf("decode histogram: %v", err)
	}
	return payload
}

// kernelEventPayload 内核事件（data_type=42，memory.oom）。
func kernelEventPayload(t *testing.T, observedAt string) *plugindata.TypedPayload {
	t.Helper()
	raw := `{"schema":"bpf-event/v1","kind":"memory.oom","observed_at":"` + observedAt + `",` +
		`"value":1,"unit":"count","labels":{"pid":4211,"comm":"python3"}}`
	payload, err := plugindata.DecodeTyped(pluginDataShell("ebpf_sensor", plugindata.DataTypeBPFKernelEvent, raw))
	if err != nil {
		t.Fatalf("decode event: %v", err)
	}
	return payload
}

// pluginDataShell 构造 PluginData protobuf 外壳（plugin=1/version=2/
// data_type=10/data=11，字段号同旧 plugin.proto）。
func pluginDataShell(plugin string, dataType int, dataJSON string) []byte {
	out := protowireAppendString(nil, 1, plugin)
	out = protowireAppendString(out, 2, "v1.0.0-ebpf")
	out = protowireAppendVarint(out, 10, uint64(dataType))
	out = protowireAppendBytes(out, 11, []byte(dataJSON))
	return out
}

func protowireAppendBytes(out []byte, num int, value []byte) []byte {
	out = append(out, protowire.AppendTag(nil, protowire.Number(num), protowire.BytesType)...)
	return protowire.AppendBytes(out, value)
}

func protowireAppendString(out []byte, num int, value string) []byte {
	return protowireAppendBytes(out, num, []byte(value))
}

func protowireAppendVarint(out []byte, num int, value uint64) []byte {
	out = append(out, protowire.AppendTag(nil, protowire.Number(num), protowire.VarintType)...)
	return protowire.AppendVarint(out, value)
}

func bpfGet(h *server.Hertz, token, path string) (int, map[string]any) {
	rec := ut.PerformRequest(h.Engine, http.MethodGet, path, nil,
		[]ut.Header{{Key: "Authorization", Value: "Bearer " + token}}...)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// TestBPFHistogramQueryAPI：经服务层入库直方图批次后，走 REST 端点查询
// 分位数 / 桶分布，并核对未认证请求被拒。
func TestBPFHistogramQueryAPI(t *testing.T) {
	h, token, agentID := newBPFHandlerEnv(t)
	ctx := context.Background()
	svc := bpfsvc.NewService()

	now := time.Now().UTC()
	if _, err := svc.IngestTyped(ctx, agentID, histogramPayload(t, rfc3339BPF(now.Add(-time.Minute)))); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	path := "/api/v1/projects/1/bpf/histograms?kind=blockio.latency&from=" +
		strconv.FormatInt(now.Add(-time.Hour).Unix(), 10) +
		"&to=" + strconv.FormatInt(now.Add(time.Minute).Unix(), 10)
	code, out := bpfGet(h, token, path)
	if code != 200 {
		t.Fatalf("histograms status = %d body=%v", code, out)
	}
	list, _ := out["data"].(map[string]any)["list"].([]any)
	if len(list) != 1 {
		t.Fatalf("histogram list = %v", out)
	}
	row, _ := list[0].(map[string]any)
	if row["kind"] != "blockio.latency" || row["p99"] != float64(100) {
		t.Fatalf("distribution = %v", row)
	}
	buckets, _ := row["buckets"].([]any)
	if len(buckets) != 3 {
		t.Fatalf("buckets = %v", row["buckets"])
	}

	// A typo must not broaden a labelled query to every sample in the
	// project, including on a window that would otherwise select rollups.
	for _, tc := range []struct {
		filter string
		status int
		size   int
	}{
		{"comm=ffmpeg", 200, 1}, {"comm=missing", 200, 0}, {"comm=ffmpeg,pid=42", 200, 1},
		{"comm=ffmpeg&label=pid=43", 200, 0}, {"comm=ffmpeg&label=pid=42", 200, 1},
		{"comm", 400, 0}, {"=ffmpeg", 400, 0}, {"comm=ffmpeg,pid", 400, 0},
		{"comm=ffmpeg,", 400, 0}, {"comm=ffmpeg&label=pid", 400, 0}, {"comm=", 200, 0},
	} {
		status, reply := bpfGet(h, token, path+"&label="+tc.filter)
		if status != tc.status {
			t.Errorf("label %q: got %d, want %d", tc.filter, status, tc.status)
			continue
		}
		if status != 200 {
			continue
		}
		data := reply["data"].(map[string]any)
		list, _ := data["list"].([]any)
		if len(list) != tc.size {
			t.Errorf("label %q returned %d rows", tc.filter, len(list))
		}
	}

	// 未认证请求 401（全局鉴权边界，与其它 REST 端点一致）。
	code, _ = bpfGet(h, "", path)
	if code != 401 {
		t.Fatalf("unauth status = %d, want 401", code)
	}
}

// TestBPFKernelEventsQueryAPI：内核事件列表端点（kind/severity 过滤与
// 响应字段完整性；event_id 幂等去重后呈现）。
func TestBPFKernelEventsQueryAPI(t *testing.T) {
	h, token, agentID := newBPFHandlerEnv(t)
	ctx := context.Background()
	svc := bpfsvc.NewService()

	observed := rfc3339BPF(time.Now().UTC().Add(-2 * time.Minute))
	payload := kernelEventPayload(t, observed)
	// 上报两次（模拟 agent 重试）→ 事件流仍只有一条。
	for i := 0; i < 2; i++ {
		if _, err := svc.IngestTyped(ctx, agentID, payload); err != nil {
			t.Fatalf("ingest #%d: %v", i, err)
		}
	}

	code, out := bpfGet(h, token, "/api/v1/projects/1/bpf/kernel-events?kind=memory.oom&severity=critical")
	if code != 200 {
		t.Fatalf("events status = %d", code)
	}
	list, _ := out["data"].(map[string]any)["list"].([]any)
	if len(list) != 1 {
		t.Fatalf("event list (dedup) = %v", out)
	}
	row, _ := list[0].(map[string]any)
	if row["kind"] != "memory.oom" || row["severity"] != "critical" || row["quality"] != "valid" {
		t.Fatalf("event row = %v", row)
	}
	if id, _ := row["event_id"].(string); len(id) != 64 {
		t.Fatalf("event_id = %v, want sha256 hex", row["event_id"])
	}
	if _, ok := row["observed_at"]; !ok {
		t.Fatalf("observed_at missing: %v", row)
	}

	// 无匹配过滤 → 空列表。
	code, empty := bpfGet(h, token, "/api/v1/projects/1/bpf/kernel-events?kind=net.skb_drop")
	if code != 200 {
		t.Fatalf("filtered status = %d", code)
	}
	if list, _ := empty["data"].(map[string]any)["list"].([]any); len(list) != 0 {
		t.Fatalf("filtered list should be empty: %v", empty)
	}
}

// TestBPFKernelEventsQueryByResourceID（manage-service#47 判据2 的 HTTP
// 查询面）：cpu.throttling 节流证据按 resource_id + kind 查回，错误资源为空。
func TestBPFKernelEventsQueryByResourceID(t *testing.T) {
	h, token, agentID := newBPFHandlerEnv(t)
	ctx := context.Background()
	svc := bpfsvc.NewService()

	raw := `{"schema":"bpf-event/v1","kind":"cpu.throttling","observed_at":"` +
		rfc3339BPF(time.Now().UTC().Add(-time.Minute)) + `",` +
		`"value":35.2,"unit":"percent","resource_id":"res-throttle-1",` +
		`"labels":{"cgroup":"/kubepods/pod1/deadbeef","container_id":"deadbeef",` +
		`"cgroup_version":"v2","nr_throttled_delta":"35"},` +
		`"source":"manage-agent/os_monitor"}`
	payload, err := plugindata.DecodeTyped(pluginDataShell("os_monitor",
		plugindata.DataTypeBPFKernelEvent, raw))
	if err != nil {
		t.Fatalf("decode cpu.throttling: %v", err)
	}
	if _, err := svc.IngestTyped(ctx, agentID, payload); err != nil {
		t.Fatalf("ingest: %v", err)
	}

	code, out := bpfGet(h, token,
		"/api/v1/projects/1/bpf/kernel-events?kind=cpu.throttling&resource_id=res-throttle-1")
	if code != 200 {
		t.Fatalf("events status = %d: %v", code, out)
	}
	list, _ := out["data"].(map[string]any)["list"].([]any)
	if len(list) != 1 {
		t.Fatalf("event list = %v, want 1", out)
	}
	row, _ := list[0].(map[string]any)
	if row["kind"] != "cpu.throttling" || row["severity"] != "warning" ||
		row["unit"] != "percent" || row["quality"] != "valid" {
		t.Fatalf("event row = %v", row)
	}
	if v, _ := row["value"].(float64); v != 35.2 {
		t.Fatalf("value = %v, want 35.2（rate）", row["value"])
	}
	if row["resource_id"] != "res-throttle-1" {
		t.Fatalf("resource_id = %v", row["resource_id"])
	}

	// 其他 resource_id → 空列表。
	code, empty := bpfGet(h, token,
		"/api/v1/projects/1/bpf/kernel-events?kind=cpu.throttling&resource_id=res-other")
	if code != 200 {
		t.Fatalf("filtered status = %d", code)
	}
	if l, _ := empty["data"].(map[string]any)["list"].([]any); len(l) != 0 {
		t.Fatalf("filtered list should be empty: %v", empty)
	}
}
