package parity

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/tuxbuddy/manage-service/internal/app/verify"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestComparisonHTTPBindsSavedWindowsAndAttempt(t *testing.T) {
	h, token, agent := newDiagnosisAPIEnv(t)
	RegisterVerification(h)
	ctx := context.Background()
	repo := dao.NewVerificationRepository()
	row := &model.VerificationTask{
		ProjectID: 1, AgentID: agent, ResourceID: "uuid-diag-api", AttemptID: 1, Status: model.VerifyStatusPending, OperatorID: 1,
		BaselineWindowSec: 60, VerifyAfterSec: 2, VerifyWindowSec: 60,
		SelectorsJSON:  `[{"source":"metric","name":"cpu_usage","agg":"avg"}]`,
		ThresholdsJSON: `[{"selector":"metric:cpu_usage:avg","direction":"decrease","min_pct":20}]`,
	}
	if err := repo.Create(ctx, row); err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Truncate(time.Second).Add(-120 * time.Second)
	if ok, err := repo.MarkRunning(ctx, row.ID, 1, `{"metric:cpu_usage:avg":{"count":1,"avg":60,"max":60,"min":60,"p50":60,"p95":60,"p99":60}}`, base, base.Add(2*time.Second)); err != nil || !ok {
		t.Fatalf("running %v %v", ok, err)
	}
	if err := S().Verify.StepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	v, err := repo.GetByID(ctx, row.ID)
	if err != nil || v.EvidenceID == "" || v.Status != "inconclusive" {
		t.Fatalf("worker %v %+v", err, v)
	}
	if err = dao.NewMetricRepository().Insert(ctx, []*model.MetricSample{
		{AgentID: agent, Metric: "cpu_usage", Value: 60, TS: base.Add(-30 * time.Second)},
		{AgentID: agent, Metric: "cpu_usage", Value: 23, TS: base.Add(30 * time.Second)},
		{AgentID: agent, Metric: "cpu_usage", Value: 100, TS: base.Add(62 * time.Second)},
	}); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/api/v1/projects/1/verification-tasks/%d/sample-comparison", row.ID)
	request := func(q, auth string, want int) *verify.SampleComparison {
		t.Helper()
		status, b := diagPerform(h, "GET", path+q, "", ut.Header{Key: "Authorization", Value: "Bearer " + auth})
		if status != want {
			t.Fatalf("query=%s status=%d want=%d response=%.300s", q, status, want, b)
		}
		if want != 200 {
			return nil
		}
		var out struct {
			Data struct {
				Comparison *verify.SampleComparison `json:"comparison"`
			} `json:"data"`
		}
		if err := json.Unmarshal(b, &out); err != nil || out.Data.Comparison == nil {
			t.Fatalf("bad response %v %.300s", err, b)
		}
		return out.Data.Comparison
	}
	q := "?attempt_id=1&evidence_id=" + v.EvidenceID
	request(q, "", 401)
	for _, invalid := range []string{"", "?attempt_id=1", "?evidence_id=x", "?attempt_id=0&evidence_id=x", "?attempt_id=x&evidence_id=x", q + "&attempt_id=1", q + "&evidence_id=x"} {
		request(invalid, token, 400)
	}
	request(q+"x", token, 409)
	request("?attempt_id=2&evidence_id="+v.EvidenceID, token, 409)
	r := request(q, token, 200)
	if r.TaskID != row.ID || r.ProjectID != 1 || r.EvidenceID != v.EvidenceID || r.Archived || !r.Changed || len(r.Metrics) != 1 {
		t.Fatalf("comparison %+v", r)
	}
	m := r.Metrics[0]
	if m.Before.Changed || m.After.Saved.Count != 0 || m.After.Current.Count != 1 || m.After.Current.Avg != 23 {
		t.Fatalf("changed window %+v", m)
	}
	after, err := repo.GetByID(ctx, row.ID)
	if err != nil || after.EvidenceJSON != v.EvidenceJSON || after.Status != v.Status || after.AttemptID != v.AttemptID {
		t.Fatalf("comparison changed task %+v %v", after, err)
	}
}
