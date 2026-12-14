package conf

import "testing"

// TestParseNNSStaticInstances 静态实例解析。
//
// 判据：
//   - 标准形态 svc=ip:port,ip:port 正确解析；
//   - 多服务用分号分隔；
//   - 坏条目（缺端口 / 端口非数字 / 端口 0）被跳过，**其余保留**；
//   - 空输入返回 nil。
func TestParseNNSStaticInstances(t *testing.T) {
	got := parseNNSStaticInstances("svc-a=10.0.0.1:9090,10.0.0.2:9090;svc-b=10.0.0.3:9090")
	if len(got) != 2 {
		t.Fatalf("services = %d, want 2: %+v", len(got), got)
	}
	a := got["svc-a"]
	if len(a) != 2 {
		t.Fatalf("svc-a instances = %d, want 2: %+v", len(a), a)
	}
	if a[0].IP != "10.0.0.1" || a[0].Port != 9090 {
		t.Fatalf("first instance wrong: %+v", a[0])
	}
	if a[1].IP != "10.0.0.2" || a[1].Port != 9090 {
		t.Fatalf("second instance wrong: %+v", a[1])
	}
	b := got["svc-b"]
	if len(b) != 1 || b[0].IP != "10.0.0.3" {
		t.Fatalf("svc-b wrong: %+v", b)
	}
}

// TestParseNNSStaticInstancesSkipsBadEntries 坏条目跳过、其余保留。
func TestParseNNSStaticInstancesSkipsBadEntries(t *testing.T) {
	got := parseNNSStaticInstances("svc=10.0.0.1:9090,bad,10.0.0.2:0,10.0.0.3:abc,10.0.0.4:9091")
	if len(got) != 1 {
		t.Fatalf("service missing: %+v", got)
	}
	list := got["svc"]
	if len(list) != 2 {
		t.Fatalf("instances = %d, want 2 (bad ones skipped): %+v", len(list), list)
	}
	if list[0].IP != "10.0.0.1" || list[1].IP != "10.0.0.4" {
		t.Fatalf("kept instances wrong: %+v", list)
	}
}

// TestParseNNSStaticInstancesEmpty 空输入返回 nil。
func TestParseNNSStaticInstancesEmpty(t *testing.T) {
	if got := parseNNSStaticInstances(""); got != nil {
		t.Fatalf("empty input must yield nil, got %+v", got)
	}
	if got := parseNNSStaticInstances("   "); got != nil {
		t.Fatalf("blank input must yield nil, got %+v", got)
	}
	// 全部条目非法 → 无有效实例 → nil（不返回空 map）。
	if got := parseNNSStaticInstances("svc=bad"); got != nil {
		t.Fatalf("all-invalid input must yield nil, got %+v", got)
	}
}

// TestGetBoolWithDefault 布尔缺省语义。
func TestGetBoolWithDefault(t *testing.T) {
	if !getBoolWithDefault("FUXI_TEST_BOOL_UNSET", true) {
		t.Fatal("unset key must fall back to default")
	}
	if getBoolWithDefault("FUXI_TEST_BOOL_UNSET", false) {
		t.Fatal("unset key must fall back to default false")
	}
	t.Setenv("FUXI_TEST_BOOL_SET", "true")
	if !getBoolWithDefault("FUXI_TEST_BOOL_SET", false) {
		t.Fatal("set key must win over default")
	}
	t.Setenv("FUXI_TEST_BOOL_SET", "false")
	if getBoolWithDefault("FUXI_TEST_BOOL_SET", true) {
		t.Fatal("explicit false must win over default true")
	}
}

// TestFirstNonEmpty / TestFirstNonZero 缺省选择。
func TestFirstNonEmpty(t *testing.T) {
	if got := firstNonEmpty("", "b", "c"); got != "b" {
		t.Fatalf("got %q", got)
	}
	if got := firstNonEmpty(); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestFirstNonZero(t *testing.T) {
	if got := firstNonZero(0, 9090, 1); got != 9090 {
		t.Fatalf("got %d", got)
	}
	if got := firstNonZero(); got != 0 {
		t.Fatalf("got %d", got)
	}
}
