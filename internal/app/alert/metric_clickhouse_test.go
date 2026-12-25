package alert

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/app/bpftelemetry"
	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	"github.com/tuxbuddy/manage-service/internal/conf"
)

// TestMetricRuleUsesClickHouseStoreWhenEnabled 回归：ClickHouse 部署下指标只写入 CH
// （关系库 metric_samples 为空）。#94 聚合下推若直连关系库，指标规则将永远拿不到样本、
// 告警永不触发。本用例只给 CH 侧造聚合结果、关系库零样本，断言 EvaluateOnce 仍能命中。
func TestMetricRuleUsesClickHouseStoreWhenEnabled(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	base := time.Now().UTC()
	(*clock)(base)

	var aggQueries, evidenceQueries int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		switch {
		case strings.Contains(q, "max_v") && strings.Contains(q, "GROUP BY agent_id"):
			aggQueries++
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"data":[{"agent_id":"%d","max_v":99,"min_v":99,"cnt":"6","first_tu":"%d","last_tu":"%d"}]}`,
				agent.ID, base.Add(-time.Minute).Unix(), base.Unix())
		case strings.Contains(q, "ORDER BY ts DESC"):
			evidenceQueries++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))
		default:
			// ensureDatabase / ensureTable / ALTER TABLE 等建表语句返回空成功。
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	oldCH := conf.GlobalConfig.ClickHouse
	conf.GlobalConfig.ClickHouse = conf.ClickHouseConfig{
		URL: srv.URL, Database: "msg_etl", Table: "manage_metrics", User: "default",
	}
	metricsvc.ResetClickHouseStoreForTest()
	bpftelemetry.ResetClickHouseMirrorForTest()
	t.Cleanup(func() {
		bpftelemetry.ResetClickHouseMirrorForTest()
		metricsvc.ResetClickHouseStoreForTest()
		conf.GlobalConfig.ClickHouse = oldCH
	})

	// 重新构造告警服务，让 metric 服务按 ClickHouse 配置装配存储。
	chSvc := newService(newFakeLinker(), &fakeNotify{})
	chSvc.now = svc.now
	if _, err := chSvc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "cpu-ch", Source: "metric", Kind: "cpu_usage", Threshold: 90, DurationSec: 60,
	}); err != nil {
		t.Fatal(err)
	}

	fired, err := chSvc.EvaluateOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fired != 1 {
		t.Fatalf("fired = %d, want 1 (metric rule must read ClickHouse when enabled)", fired)
	}
	if aggQueries == 0 {
		t.Fatalf("ClickHouse aggregate query not issued (aggQueries=0)")
	}
	if evidenceQueries == 0 {
		t.Fatalf("ClickHouse evidence series query not issued (evidenceQueries=0)")
	}
}
