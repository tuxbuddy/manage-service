package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 心跳观测块的线上样例：字段名逐一取自 manage-agent 源码——
// persistence_stats 元素 = internal/heartbeat/persistence.go MechanismStats，
// edge = internal/edge/edge.go Status。字段改名必须在这里同步暴露。
const (
	samplePersistenceStats = `[{"mechanism":"report_spool","limit_entries":1000,"limit_bytes":1048576,` +
		`"used_entries":12,"used_bytes":4096,"dropped_total":3,"evicted_total":1,` +
		`"dropped_by_type":{"report":3},"evicted_by_type":{"events":1},` +
		`"degraded":true,"watermark":false,"retain_sec":3600},` +
		`{"mechanism":"telemetry_spool","used_entries":0,"used_bytes":0,` +
		`"dropped_total":0,"evicted_total":0,"degraded":false,"watermark":false}]`
	sampleEdge = `{"offline":false,"offline_windows_total":4,` +
		`"last_window_start":1765000000,"last_window_end":1765000060,` +
		`"local_plan_runs_total":7,"replayed_total":42}`
)

func mustParseBlocks(t *testing.T, body string) *HeartbeatBlocks {
	t.Helper()
	return ParseHeartbeatBlocks([]byte(body))
}

func TestParseHeartbeatBlocks(t *testing.T) {
	cases := []struct {
		name string
		body string
		// wantNil 为 true 时 Parse 返回 nil（无块可落库）。
		wantNil bool
		// wantStats / wantEdge 断言块内出现的标志性字段。
		wantStats bool
		wantEdge  bool
	}{
		{
			name:      "两块齐全（HTTP 心跳体形态）",
			body:      `{"agent_version":"1.2.3","persistence_stats":` + samplePersistenceStats + `,"edge":` + sampleEdge + `}`,
			wantStats: true,
			wantEdge:  true,
		},
		{
			name:      "仅 persistence_stats（TCP SystemInfo blob 形态）",
			body:      `{"persistence_stats":` + samplePersistenceStats + `}`,
			wantStats: true,
		},
		{
			name:     "仅 edge",
			body:     `{"edge":` + sampleEdge + `}`,
			wantEdge: true,
		},
		{
			// 两块都缺时 Parse 返回 nil——与「有块但为空」对落库等价（都清空），
			// 调用方无需区分。
			name:    "老 agent：只有 agent_version，两块都缺",
			body:    `{"agent_version":"0.9.0"}`,
			wantNil: true,
		},
		{name: "空 body", body: "", wantNil: true},
		{name: "非 JSON 对象（数组）", body: `[1,2,3]`, wantNil: true},
		{name: "坏 JSON", body: `{"edge":`, wantNil: true},
		{
			name:    "块类型不符：stats 是对象、edge 是字符串——丢块不丢心跳",
			body:    `{"persistence_stats":{"mechanism":"x"},"edge":"not-an-object"}`,
			wantNil: true,
		},
		{
			name:     "块内未知字段向前兼容（agent 后续新增字段原样保留）",
			body:     `{"edge":` + sampleEdge[:len(sampleEdge)-1] + `,"future_field":123}}`,
			wantEdge: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			blocks := ParseHeartbeatBlocks([]byte(c.body))
			if c.wantNil {
				if blocks != nil {
					t.Fatalf("blocks = %+v, want nil", blocks)
				}
				return
			}
			if blocks == nil {
				t.Fatal("blocks = nil, want non-nil")
			}
			if got := len(blocks.PersistenceStats) > 0; got != c.wantStats {
				t.Errorf("persistence_stats present = %v, want %v (raw %s)", got, c.wantStats, blocks.PersistenceStats)
			}
			if got := len(blocks.Edge) > 0; got != c.wantEdge {
				t.Errorf("edge present = %v, want %v (raw %s)", got, c.wantEdge, blocks.Edge)
			}
			// 块内容必须原样保留（含未知字段），不能被控制面裁剪。
			if c.wantStats && !strings.Contains(string(blocks.PersistenceStats), `"mechanism":"report_spool"`) {
				t.Errorf("persistence_stats 丢字段: %s", blocks.PersistenceStats)
			}
			if c.wantEdge && !strings.Contains(string(blocks.Edge), `"replayed_total":42`) {
				t.Errorf("edge 丢字段: %s", blocks.Edge)
			}
			if c.name == "块内未知字段向前兼容（agent 后续新增字段原样保留）" &&
				!strings.Contains(string(blocks.Edge), `"future_field":123`) {
				t.Errorf("未知字段被裁剪: %s", blocks.Edge)
			}
		})
	}
}

// TestHeartbeatPersistsRuntimeBlocks 心跳 ingest → 落库 → 详情暴露的闭环。
func TestHeartbeatPersistsRuntimeBlocks(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	view, err := svc.Register(ctx, sampleInput())
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	blocks := mustParseBlocks(t, `{"agent_version":"1.0.0","persistence_stats":`+
		samplePersistenceStats+`,"edge":`+sampleEdge+`}`)
	beat, err := svc.Heartbeat(ctx, view.ID, "1.0.0", blocks, nil, nil)
	if err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if len(beat.PersistenceStats) == 0 || len(beat.Edge) == 0 {
		t.Fatalf("heartbeat view 缺块: stats=%s edge=%s", beat.PersistenceStats, beat.Edge)
	}

	// 详情（Get）能看到两块，且字段与 agent 线上形态一致。
	got, err := svc.Get(ctx, view.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	assertBlockFields(t, got.PersistenceStats, got.Edge)

	// 落库行里的原始 JSON 同样完整。
	var row model.Agent
	if err := db.GetDB().First(&row, view.ID).Error; err != nil {
		t.Fatalf("load row: %v", err)
	}
	if !strings.Contains(row.PersistenceStatsJSON, `"dropped_total":3`) ||
		!strings.Contains(row.EdgeStatusJSON, `"local_plan_runs_total":7`) {
		t.Fatalf("落库块不完整: stats=%q edge=%q", row.PersistenceStatsJSON, row.EdgeStatusJSON)
	}
}

// TestHeartbeatWithoutBlocksClearsSnapshot 缺块的老 agent 心跳：不报错，
// 且按「最新快照里没有它」语义清空旧值（不残留上一次的块）。
func TestHeartbeatWithoutBlocksClearsSnapshot(t *testing.T) {
	svc := newTestService(t, time.Minute)
	now := useFakeLocalCacheClock(t)
	ctx := context.Background()

	view, err := svc.Register(ctx, sampleInput())
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	full := mustParseBlocks(t, `{"persistence_stats":`+samplePersistenceStats+`,"edge":`+sampleEdge+`}`)
	if _, err := svc.Heartbeat(ctx, view.ID, "1.0.0", full, nil, nil); err != nil {
		t.Fatalf("heartbeat with blocks: %v", err)
	}

	// 心跳落库按 offlineThreshold/2 节流（默认 30s 窗口）：窗口到期后再发
	// 缺块心跳，验证落库清空旧快照。
	*now = now.Add(31 * time.Second)

	// 老 agent 心跳：Parse 返回 nil。
	if blocks := ParseHeartbeatBlocks([]byte(`{"agent_version":"0.9.0"}`)); blocks != nil {
		t.Fatalf("老 agent 心跳应无块，got %+v", blocks)
	}
	beat, err := svc.Heartbeat(ctx, view.ID, "0.9.0", nil, nil, nil)
	if err != nil {
		t.Fatalf("heartbeat without blocks: %v", err)
	}
	if len(beat.PersistenceStats) != 0 || len(beat.Edge) != 0 {
		t.Fatalf("缺块心跳应清空快照: stats=%s edge=%s", beat.PersistenceStats, beat.Edge)
	}
	got, err := svc.Get(ctx, view.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.PersistenceStats) != 0 || len(got.Edge) != 0 {
		t.Fatalf("详情残留旧快照: stats=%s edge=%s", got.PersistenceStats, got.Edge)
	}
}

// TestRuntimeStatusFreshness 运行时状态的新鲜度口径：心跳后 age≈0、
// last_heartbeat_at 刷新；推远 last_seen_at 后 age 变大、online 转离线。
func TestRuntimeStatusFreshness(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	view, err := svc.Register(ctx, sampleInput())
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	admin := seedUser(t, "super-rt", true)

	blocks := mustParseBlocks(t, `{"edge":`+sampleEdge+`}`)
	if _, err := svc.Heartbeat(ctx, view.ID, "1.0.0", blocks, nil, nil); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	st, err := svc.RuntimeStatusFor(ctx, admin, view.ID)
	if err != nil {
		t.Fatalf("runtime status: %v", err)
	}
	if st.HeartbeatAgeSec != 0 {
		t.Errorf("heartbeat_age_sec = %d, want 0 right after heartbeat", st.HeartbeatAgeSec)
	}
	if st.Online != model.AgentOnline {
		t.Errorf("online = %q, want online", st.Online)
	}
	if st.LastHeartbeatAt == 0 || len(st.Edge) == 0 {
		t.Fatalf("runtime status 缺字段: %+v", st)
	}
	if !strings.Contains(string(st.Edge), `"replayed_total":42`) {
		t.Errorf("edge 块丢失: %s", st.Edge)
	}

	// 把最后心跳推到离线阈值之外：age 变大、online 转离线。
	old := time.Now().UTC().Add(-10 * time.Minute)
	if err := db.GetDB().Model(&model.Agent{}).Where("id = ?", view.ID).
		Update("last_seen_at", old).Error; err != nil {
		t.Fatalf("update last_seen: %v", err)
	}
	st, err = svc.RuntimeStatusFor(ctx, admin, view.ID)
	if err != nil {
		t.Fatalf("runtime status after aging: %v", err)
	}
	if st.HeartbeatAgeSec < 600 {
		t.Errorf("heartbeat_age_sec = %d, want >= 600", st.HeartbeatAgeSec)
	}
	if st.Online != model.AgentOffline {
		t.Errorf("online = %q, want offline", st.Online)
	}
}

// TestRuntimeStatusVisibility 运行时状态的项目可见性与详情（GetFor）一致：
// 超管全量；项目成员只看自己项目；跨项目/未分配节点拒绝。
func TestRuntimeStatusVisibility(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()
	admin := seedUser(t, "super-sv", true)
	alice := seedUser(t, "alice-sv", false)
	bob := seedUser(t, "bob-sv", false)
	p1 := seedProject(t, alice, model.ProjectRoleAdmin)

	registered, err := svc.Register(ctx, sampleInput())
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := svc.Assign(ctx, admin, registered.ID, p1.ID, 0); err != nil {
		t.Fatalf("assign: %v", err)
	}

	// alice 是 p1 成员：可见。
	if _, err := svc.RuntimeStatusFor(ctx, alice, registered.ID); err != nil {
		t.Fatalf("alice runtime status: %v", err)
	}
	// bob 属于另一个项目：拒绝，错误码与详情一致。
	_, err = svc.RuntimeStatusFor(ctx, bob, registered.ID)
	assertBizError(t, err, apperrors.CodeForbidden)
	// 未分配节点仅超管可见（与 GetFor 同款规则）。
	orphan, err := svc.Register(ctx, RegisterInput{AgentUUID: "uuid-orphan-rt", Hostname: "orphan",
		IP: "10.0.0.99", MAC: "aa:00:00:00:00:98"})
	if err != nil {
		t.Fatalf("register orphan: %v", err)
	}
	if _, err := svc.RuntimeStatusFor(ctx, alice, orphan.ID); err == nil {
		t.Fatal("alice runtime status of unassigned agent should fail")
	}
	if _, err := svc.RuntimeStatusFor(ctx, admin, orphan.ID); err != nil {
		t.Fatalf("admin runtime status of unassigned agent: %v", err)
	}
}

// assertBlockFields 断言详情暴露的两块含 agent 线上形态的全部标志性字段。
func assertBlockFields(t *testing.T, stats, edge json.RawMessage) {
	t.Helper()
	for _, want := range []string{
		`"mechanism"`, `"limit_entries"`, `"limit_bytes"`, `"used_entries"`, `"used_bytes"`,
		`"dropped_total"`, `"evicted_total"`, `"dropped_by_type"`, `"evicted_by_type"`,
		`"degraded"`, `"watermark"`, `"retain_sec"`,
	} {
		if !strings.Contains(string(stats), want) {
			t.Errorf("persistence_stats 缺字段 %s: %s", want, stats)
		}
	}
	for _, want := range []string{
		`"offline"`, `"offline_windows_total"`, `"last_window_start"`, `"last_window_end"`,
		`"local_plan_runs_total"`, `"replayed_total"`,
	} {
		if !strings.Contains(string(edge), want) {
			t.Errorf("edge 缺字段 %s: %s", want, edge)
		}
	}
}

// TestHeartbeatTerminalEnabled issue #96：心跳上报的 terminal_enabled 三态——
// 缺席保持旧值（NULL，旧版本 agent）、携带即覆盖；解析函数与存储一致。
func TestHeartbeatTerminalEnabled(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()
	res, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	load := func() *model.Agent {
		var row model.Agent
		if err := db.GetDB().First(&row, res.Agent.ID).Error; err != nil {
			t.Fatalf("load agent: %v", err)
		}
		return &row
	}
	// 缺席：保持 NULL（从未上报 → 创建会话时按版本兜底）。
	if _, err := svc.Heartbeat(ctx, res.Agent.ID, "0.3.9", nil, nil, nil); err != nil {
		t.Fatalf("heartbeat without flag: %v", err)
	}
	if row := load(); row.TerminalEnabled != nil {
		t.Fatalf("absent flag must keep NULL, got %v", *row.TerminalEnabled)
	}
	// 心跳节流窗口内上报变化也要立即生效。
	flag := true
	if _, err := svc.Heartbeat(ctx, res.Agent.ID, "0.4.0", nil, &flag, nil); err != nil {
		t.Fatalf("heartbeat flag=true: %v", err)
	}
	if row := load(); row.TerminalEnabled == nil || !*row.TerminalEnabled {
		t.Fatalf("flag=true must persist, got %v", row.TerminalEnabled)
	}
	// 携带 false：覆盖为 false（agent 关闭 enable_terminal）。
	off := false
	if _, err := svc.Heartbeat(ctx, res.Agent.ID, "0.4.0", nil, &off, nil); err != nil {
		t.Fatalf("heartbeat flag=false: %v", err)
	}
	if row := load(); row.TerminalEnabled == nil || *row.TerminalEnabled {
		t.Fatalf("flag=false must persist, got %v", row.TerminalEnabled)
	}
	// 解析：缺席/坏体 → nil；布尔 → 指针。
	if got := ParseHeartbeatTerminalEnabled(nil); got != nil {
		t.Fatalf("empty body must parse nil, got %v", *got)
	}
	if got := ParseHeartbeatTerminalEnabled([]byte(`{"persistence_stats":[]}`)); got != nil {
		t.Fatalf("absent flag must parse nil, got %v", *got)
	}
	if got := ParseHeartbeatTerminalEnabled([]byte(`{"terminal_enabled":false}`)); got == nil || *got {
		t.Fatalf(`{"terminal_enabled":false} must parse false, got %v`, got)
	}
	if got := ParseHeartbeatTerminalEnabled([]byte(`{"terminal_enabled":true}`)); got == nil || !*got {
		t.Fatalf(`{"terminal_enabled":true} must parse true, got %v`, got)
	}
}

// TestHeartbeatFileManagerEnabled 心跳上报的 file_manager_enabled 三态：
// 缺席保持旧值（NULL = 不支持）、携带即覆盖；解析函数与存储一致。
func TestHeartbeatFileManagerEnabled(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()
	res, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	load := func() *model.Agent {
		var row model.Agent
		if err := db.GetDB().First(&row, res.Agent.ID).Error; err != nil {
			t.Fatalf("load agent: %v", err)
		}
		return &row
	}
	if _, err := svc.Heartbeat(ctx, res.Agent.ID, "0.4.0", nil, nil, nil); err != nil {
		t.Fatalf("heartbeat without flag: %v", err)
	}
	if row := load(); row.FileManagerEnabled != nil {
		t.Fatalf("absent flag must keep NULL, got %v", *row.FileManagerEnabled)
	}
	flag := true
	if _, err := svc.Heartbeat(ctx, res.Agent.ID, "0.5.0", nil, nil, &flag); err != nil {
		t.Fatalf("heartbeat flag=true: %v", err)
	}
	if row := load(); row.FileManagerEnabled == nil || !*row.FileManagerEnabled {
		t.Fatalf("flag=true must persist, got %v", row.FileManagerEnabled)
	}
	off := false
	if _, err := svc.Heartbeat(ctx, res.Agent.ID, "0.5.0", nil, nil, &off); err != nil {
		t.Fatalf("heartbeat flag=false: %v", err)
	}
	if row := load(); row.FileManagerEnabled == nil || *row.FileManagerEnabled {
		t.Fatalf("flag=false must persist, got %v", row.FileManagerEnabled)
	}
	if got := ParseHeartbeatFileManagerEnabled(nil); got != nil {
		t.Fatalf("empty body must parse nil, got %v", *got)
	}
	if got := ParseHeartbeatFileManagerEnabled([]byte(`{"terminal_enabled":true}`)); got != nil {
		t.Fatalf("absent flag must parse nil, got %v", *got)
	}
	if got := ParseHeartbeatFileManagerEnabled([]byte(`{"file_manager_enabled":false}`)); got == nil || *got {
		t.Fatalf(`{"file_manager_enabled":false} must parse false, got %v`, got)
	}
	if got := ParseHeartbeatFileManagerEnabled([]byte(`{"file_manager_enabled":true}`)); got == nil || !*got {
		t.Fatalf(`{"file_manager_enabled":true} must parse true, got %v`, got)
	}
}
