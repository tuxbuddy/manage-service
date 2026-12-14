package parity

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/common/ut"
)

// TestXRepoAgentPayloadAccepted 是**跨仓契约的字节级回归**（issue #54）：
// 把 manage-agent 实际产出的 payload 形态原样打到控制面摄取面，再从查询面读回，
// 证明节点侧（manage-agent b4a2ba6）与本仓 toptelemetry 契约真能打通——
// 而不是各自各写各的、谁也没跑过对方的报文。
//
// 之所以用字节而不是 map：本用例要守住的是**报文形态**（字段名、ts、
// 无 container 的省略），map 由 Go 自己 marshal 会掩盖字段名写错。
// agent 侧的同源断言见 manage-agent internal/httpreport/process_topk_test.go
// 的 TestProcessTopKContractShape；契约规范见 TuxBuddy
// docs/specs/process-topk-contract.md。
func TestAgentPayloadBytesAcceptedByTopKAPI(t *testing.T) {
	h, token, agentID, projectID := newTopKHandlerEnv(t)
	path := "/api/v1/agents/" + strconv.FormatUint(agentID, 10) + "/topk"

	// 字段与顺序同 agent 侧 TestProcessTopKContractShape 断言的 payload；
	// ts 取当前时刻（agent 实际产出就是 now），否则落在查询窗口外。
	ts := time.Now().Unix()
	payloads := []struct {
		raw      string
		accepted float64
	}{
		{fmt.Sprintf(`{"metric":"topk.process.cpu_pct","ts":%d,`+
			`"entries":[{"pid":7,"comm":"cpu","value":10.5}]}`, ts), 1},
		{fmt.Sprintf(`{"metric":"topk.process.rss_kb","ts":%d,`+
			`"entries":[{"pid":4,"comm":"d","value":160},`+
			`{"pid":2,"comm":"b","value":120}]}`, ts), 2},
	}
	for _, tc := range payloads {
		b := &ut.Body{Body: strings.NewReader(tc.raw), Len: len(tc.raw)}
		rec := ut.PerformRequest(h.Engine, http.MethodPost, path, b,
			ut.Header{Key: "Authorization", Value: "Bearer " + token},
			ut.Header{Key: "Content-Type", Value: "application/json"})
		if rec.Code != 200 {
			t.Fatalf("ingest status = %d body=%s", rec.Code, rec.Body.Bytes())
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		data, _ := out["data"].(map[string]any)
		if data == nil || data["accepted"] != tc.accepted ||
			data["dropped"] != float64(0) {
			t.Fatalf("ingest data = %v, want accepted=%v dropped=0", data, tc.accepted)
		}
	}

	// 查询面读回：agent 的 /proc 采集数据必须能被 Top-K 查询端点查到。
	from := time.Now().Add(-time.Hour).UTC().Unix()
	to := time.Now().Add(time.Hour).UTC().Unix()
	qpath := "/api/v1/projects/" + strconv.FormatUint(projectID, 10) +
		"/metrics/topk?metric=topk.process.cpu_pct&from=" +
		strconv.FormatInt(from, 10) + "&to=" + strconv.FormatInt(to, 10)
	rec := ut.PerformRequest(h.Engine, http.MethodGet, qpath, nil,
		ut.Header{Key: "Authorization", Value: "Bearer " + token})
	if rec.Code != 200 {
		t.Fatalf("query status = %d body=%s", rec.Code, rec.Body.Bytes())
	}
	var qout struct {
		Data struct {
			List []struct {
				Rank int     `json:"rank"`
				PID  uint32  `json:"pid"`
				Comm string  `json:"comm"`
				Sum  float64 `json:"sum"`
			} `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &qout); err != nil {
		t.Fatalf("query body: %v (%s)", err, rec.Body.Bytes())
	}
	if len(qout.Data.List) != 1 || qout.Data.List[0].Rank != 1 ||
		qout.Data.List[0].PID != 7 || qout.Data.List[0].Comm != "cpu" ||
		qout.Data.List[0].Sum != 10.5 {
		t.Fatalf("query list = %+v, want 1 条 rank=1 pid=7 comm=cpu sum=10.5",
			qout.Data.List)
	}
}
