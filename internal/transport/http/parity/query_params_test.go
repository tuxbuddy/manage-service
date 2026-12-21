// query_params_test.go 查询参数校验统一回归：非法 from/to、agent_id、
// project_id 必须 400，不再静默退化成「不限/全节点」或溢出成巨大 id。
package parity

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// firstProjectID 取当前测试库中的首个项目 id（BPF 环境只有一个项目）。
func firstProjectID(t *testing.T) uint64 {
	t.Helper()
	var project model.Project
	if err := db.GetDB().Order("id ASC").First(&project).Error; err != nil {
		t.Fatalf("load project: %v", err)
	}
	return project.ID
}

// TestMetricQueryParamValidation 指标与 Top-K 查询的时间与 agent_id 参数校验。
func TestMetricQueryParamValidation(t *testing.T) {
	h, token, _, projectID := newTopKHandlerEnv(t)
	base := "/api/v1/projects/" + strconv.FormatUint(projectID, 10)

	cases := []struct {
		name string
		path string
	}{
		{"topk bad from", base + "/metrics/topk?metric=topk.sched.wakeup_wait_ns&from=not-a-time"},
		{"topk bad to", base + "/metrics/topk?metric=topk.sched.wakeup_wait_ns&to=not-a-time"},
		{"topk bad agent_id", base + "/metrics/topk?metric=topk.sched.wakeup_wait_ns&agent_id=abc"},
		{"tags bad from", base + "/metrics/tags?tag=pid&metric=cpu_usage&from=not-a-time"},
		{"tags bad agent_id", base + "/metrics/tags?tag=pid&metric=cpu_usage&agent_id=-1"},
		{"series bad agent_id", base + "/metrics/series?metric=cpu_usage&agent_id=abc"},
		{"raw metrics bad agent_id", base + "/metrics?metric=cpu_usage&agent_id=abc"},
	}
	for _, tc := range cases {
		code, out := topKDo(t, h, token, http.MethodGet, tc.path, nil)
		if code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400 (body=%v)", tc.name, code, out)
		}
	}
}

// TestBPFQueryParamValidation BPF 遥测查询的时间与 agent_id 参数校验。
func TestBPFQueryParamValidation(t *testing.T) {
	h, token, _ := newBPFHandlerEnv(t)
	// 从环境里拿项目 id：直接用 admin 可见项目查询（newBPFHandlerEnv 只返回 agentID）。
	// BPF 环境固定建一个项目，这里通过 /api/v1/projects 不可用（未注册路由），
	// 改由调用方式取项目：重新读取 DB 中唯一项目。
	projectID := firstProjectID(t)
	base := "/api/v1/projects/" + strconv.FormatUint(projectID, 10) + "/bpf"

	cases := []struct {
		name string
		path string
	}{
		{"kinds bad from", base + "/kinds?from=not-a-time"},
		{"kinds bad to", base + "/kinds?to=not-a-time"},
		{"histograms bad agent_id", base + "/histograms?agent_id=abc"},
		{"kernel-events bad agent_id", base + "/kernel-events?agent_id=-1"},
	}
	for _, tc := range cases {
		code, out := bpfGet(h, token, tc.path)
		if code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400 (body=%v)", tc.name, code, out)
		}
	}
}

// TestServiceAccountListProjectIDValidation 服务账号列表的 project_id 参数校验：
// 负数/非数字不得被转成巨大 uint64 去查库。
func TestServiceAccountListProjectIDValidation(t *testing.T) {
	h, token := newServiceAccountEnv(t)
	for _, raw := range []string{"-1", "abc"} {
		code, out := saRequest(t, h, http.MethodGet, "/api/v1/service-accounts?project_id="+raw, token, "", "")
		if code != http.StatusBadRequest {
			t.Fatalf("project_id=%s: status = %d, want 400 (body=%v)", raw, code, out)
		}
	}
}
