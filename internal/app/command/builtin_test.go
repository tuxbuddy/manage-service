package command

import (
	"context"
	"strings"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// hostRootForbiddenChars 是特权面一律拒绝的字符集（镜像 manage-agent
// privileged.go 的 hostShellMetachars + 换行）。
const hostRootForbiddenChars = ";|&`$><()\n\r"

// TestBuiltinRenderHostRootSafe issue #60 判据 1/4 的控制面半边：全部
// 内置命令用默认/样例参数渲染后，每一段（按行拆分）都不得含特权面拒绝
// 的元字符或换行——否则该内置命令在 host_root 节点上必然被拒。
// agent 侧的对偶断言见 manage-agent privileged_test.go
// TestCheckHostCommandBuiltinForms（渲染形态逐条过闸门）。
func TestBuiltinRenderHostRootSafe(t *testing.T) {
	// 样例参数：覆盖所有内置命令的必填/可选占位符。
	sampleValues := map[string]string{
		"target": "10.60.226.43",
		"lines":  "200",
		"path":   "/var/log/syslog",
		"eth":    "eth0",
		"key":    "ocm_file_change",
	}
	for _, def := range builtinCommands {
		t.Run(def.Title, func(t *testing.T) {
			params, err := ParseParams(mustMarshalParams(t, def.Params))
			if err != nil {
				t.Fatalf("parse params: %v", err)
			}
			line, err := Render(def.Content, params, sampleValues)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			segments := splitCommandSegments(line)
			if len(segments) == 0 {
				t.Fatal("no segments")
			}
			for _, segment := range segments {
				if idx := strings.IndexAny(segment, hostRootForbiddenChars); idx >= 0 {
					t.Fatalf("segment %q contains forbidden char %q (issue #60)",
						segment, segment[idx])
				}
			}
			// 预检与渲染结论一致：内置命令必须通过特权面硬闸。
			if ok, note := HostRootCheck(line, true); !ok {
				t.Fatalf("HostRootCheck rejected builtin %q: %s", line, note)
			}
		})
	}
}

func mustMarshalParams(t *testing.T, params []Param) string {
	t.Helper()
	raw, err := MarshalParams(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	return raw
}

// TestRunSplitsBuiltinSegments issue #60：多行内置命令按行拆成多条
// action（一条 action 一行 argv），单行内置命令仍是每节点一条；
// 自定义命令（即使多行）保持整串单 action。
func TestRunSplitsBuiltinSegments(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	if _, err := env.svc.SeedBuiltins(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	views, _, _, _, err := env.svc.List(ctx, env.alice, env.projectID, 1, 50, "", "", "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var overview, ping *View
	for _, v := range views {
		switch v.Title {
		case "系统概览":
			overview = v
		case "Ping 连通性":
			ping = v
		}
	}
	if overview == nil || ping == nil {
		t.Fatalf("builtins missing: overview=%v ping=%v", overview, ping)
	}

	// 系统概览 = uptime / free -h / df -h 三行 → 3 条 action。
	overviewActions, err := env.svc.Run(ctx, env.alice, env.projectID, overview.ID,
		[]uint64{env.agentID}, nil)
	if err != nil {
		t.Fatalf("run overview: %v", err)
	}
	if len(overviewActions) != 3 {
		t.Fatalf("overview actions = %d, want 3", len(overviewActions))
	}
	wantLines := []string{"uptime", "free -h", "df -h"}
	for i, action := range overviewActions {
		if action.CommandLine != wantLines[i] {
			t.Fatalf("action[%d] = %q, want %q", i, action.CommandLine, wantLines[i])
		}
		if action.Status != model.CommandActionPending {
			t.Fatalf("action[%d] status = %s", i, action.Status)
		}
	}
	// 同批次（batch_id 一致），便于按批清理/追踪。
	for _, action := range overviewActions[1:] {
		if action.BatchID != overviewActions[0].BatchID {
			t.Fatalf("batch id mismatch: %s vs %s", action.BatchID, overviewActions[0].BatchID)
		}
	}

	// 单行内置命令：每节点仍只有一条 action。
	pingActions, err := env.svc.Run(ctx, env.alice, env.projectID, ping.ID,
		[]uint64{env.agentID}, map[string]string{"target": "10.0.0.1"})
	if err != nil {
		t.Fatalf("run ping: %v", err)
	}
	if len(pingActions) != 1 {
		t.Fatalf("ping actions = %d, want 1", len(pingActions))
	}

	// 自定义多行命令：整串一条 action（非特权面 sh -c 按脚本执行）。
	custom, err := env.svc.Create(ctx, env.alice, env.projectID, CreateInput{
		Title: "multi-line", Content: "echo a\necho b",
	})
	if err != nil {
		t.Fatalf("create custom: %v", err)
	}
	customActions, err := env.svc.Run(ctx, env.alice, env.projectID, custom.ID,
		[]uint64{env.agentID}, nil)
	if err != nil {
		t.Fatalf("run custom: %v", err)
	}
	if len(customActions) != 1 || !strings.Contains(customActions[0].CommandLine, "\n") {
		t.Fatalf("custom actions = %+v, want single multi-line action", customActions)
	}
}

// TestHostRootCheck 预检语义（issue #60 判据 3）：元字符/换行拒、干净
// 命令过；内置多行按拆分后逐行检查，自定义多行整串拒。
func TestHostRootCheck(t *testing.T) {
	cases := []struct {
		name       string
		line       string
		builtin    bool
		compatible bool
	}{
		{"clean single", "df -h", false, true},
		{"builtin multi-line", "uptime\nfree -h\ndf -h", true, true},
		{"custom multi-line", "echo a\necho b", false, false},
		{"pipe", "ps aux | head", false, false},
		{"semicolon", "uptime; reboot", false, false},
		{"redirect", "df > /etc/passwd", false, false},
		{"substitution", "cat $(id)", false, false},
		{"metachar in builtin segment", "df -h; id", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, note := HostRootCheck(tc.line, tc.builtin)
			if ok != tc.compatible {
				t.Fatalf("HostRootCheck(%q, builtin=%v) = %v (%s), want %v",
					tc.line, tc.builtin, ok, note, tc.compatible)
			}
			if note == "" {
				t.Fatal("note must not be empty")
			}
		})
	}
}

// TestPreviewHostRootPrecheck 预览接口附带特权面预检（issue #60 判据 3）。
func TestPreviewHostRootPrecheck(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	clean, err := env.svc.Create(ctx, env.alice, env.projectID, CreateInput{
		Title: "clean", Content: "df -h",
	})
	if err != nil {
		t.Fatalf("create clean: %v", err)
	}
	result, err := env.svc.Preview(ctx, env.alice, env.projectID, clean.ID, nil)
	if err != nil {
		t.Fatalf("preview clean: %v", err)
	}
	if !result.HostRootCompatible || result.HostRootNote == "" {
		t.Fatalf("clean preview precheck: %+v", result)
	}

	dirty, err := env.svc.Create(ctx, env.alice, env.projectID, CreateInput{
		Title: "dirty", Content: "df -h | grep x",
	})
	if err != nil {
		t.Fatalf("create dirty: %v", err)
	}
	result, err = env.svc.Preview(ctx, env.alice, env.projectID, dirty.ID, nil)
	if err != nil {
		t.Fatalf("preview dirty: %v", err)
	}
	if result.HostRootCompatible {
		t.Fatalf("dirty preview must be flagged incompatible: %+v", result)
	}
	if !strings.Contains(result.HostRootNote, "特权面") {
		t.Fatalf("note must explain privileged plane: %q", result.HostRootNote)
	}
}

// TestSeedBuiltinsRefreshesLegacyContent 版本演进：存量库里旧形态（含
// 元字符）的内置命令在 SeedBuiltins 后被刷新为特权面兼容形态（issue #60）。
func TestSeedBuiltinsRefreshesLegacyContent(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	if _, err := env.svc.SeedBuiltins(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// 模拟旧版本库里的系统概览（分号串联形态）。
	views, _, _, _, err := env.svc.List(ctx, env.alice, env.projectID, 1, 50, "", "", "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var overview *View
	for _, v := range views {
		if v.Title == "系统概览" {
			overview = v
		}
	}
	if overview == nil {
		t.Fatal("系统概览 missing")
	}
	if err := dao.NewCommandRepository().Update(ctx, overview.ID, map[string]any{
		"content": "uptime; echo; free -h; echo; df -h",
	}); err != nil {
		t.Fatalf("corrupt content: %v", err)
	}
	if _, err := env.svc.SeedBuiltins(ctx); err != nil {
		t.Fatalf("reseed: %v", err)
	}
	refreshed, err := env.svc.Get(ctx, env.alice, overview.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if strings.Contains(refreshed.Content, ";") {
		t.Fatalf("legacy content not refreshed: %q", refreshed.Content)
	}
	if ok, note := HostRootCheck(refreshed.Content, true); !ok {
		t.Fatalf("refreshed builtin still incompatible: %s", note)
	}
}
