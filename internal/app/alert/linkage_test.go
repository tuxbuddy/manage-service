package alert

import "testing"

// TestDefaultTemplateForCPUThrottling（manage-service#47 判据3）：节流证据
// （cpu.*）缺省联动 Off-CPU 诊断模板——被限流的任务 runnable 却上不了 CPU，
// 与 Off-CPU 证据在同一诊断链互补，不落未知类别的悬空口径。
func TestDefaultTemplateForCPUThrottling(t *testing.T) {
	got := defaultTemplateFor("cpu.throttling")
	if got != "sched_offcpu" {
		t.Fatalf("cpu.throttling → %q, want sched_offcpu", got)
	}
	// 与 Off-CPU 链既有 kind 同模板（同链共存的映射面证据）。
	if defaultTemplateFor("memory.oom") != got || defaultTemplateFor("sched.runqlat") != got {
		t.Fatalf("cpu.throttling 应与 Off-CPU 链 kind 同模板: %q", got)
	}
	// 其他域映射不受影响。
	if defaultTemplateFor("net.tcp_retrans") != "net_path" {
		t.Fatalf("net.* 映射被改动")
	}
	if defaultTemplateFor("blockio.latency") != "blockio_slow" {
		t.Fatalf("blockio.* 映射被改动")
	}
}

// TestTemplateMappingsIncludeCPU：控制台缺省映射快照含 cpu.* 条目
// （展示面与实际联动一致）。
func TestTemplateMappingsIncludeCPU(t *testing.T) {
	found := false
	for _, m := range TemplateMappings() {
		if m["kind_prefix"] == "cpu.*" && m["template"] == "sched_offcpu" {
			found = true
		}
	}
	if !found {
		t.Fatalf("TemplateMappings 缺 cpu.* 条目: %+v", TemplateMappings())
	}
}
