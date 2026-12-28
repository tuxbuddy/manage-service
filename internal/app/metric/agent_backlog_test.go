package metric

import (
	"fmt"
	"testing"
	"time"
)

// v0.5.0 和 v0.6.0 将失败批次与新样本合并，最多保留最后 10,000 条。
// 使用固定的客户端边界，防止服务端常量变小后测试也随之放宽。
func TestAgentBacklogIngest(t *testing.T) {
	for _, n := range []int{5_000, 5_001, 10_000, 10_001} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			svc, _, _, agent := setup(t)
			now := time.Now().Unix()
			batch := make([]Sample, n)
			for i := range batch {
				batch[i] = Sample{Metric: "load1", TS: now - int64(n-1-i), Value: float64(i)}
			}
			ctx := t.Context()
			ingestErr := svc.Ingest(ctx, agent.ID, batch)
			raw, err := svc.metrics.QueryByAgents(ctx, []uint64{agent.ID}, "load1", time.Time{}, time.Time{}, 10_000)
			if err != nil {
				t.Fatal(err)
			}
			latest, err := svc.metrics.LatestFromTable(ctx, agent.ID)
			if err != nil {
				t.Fatal(err)
			}
			if n > 10_000 {
				if ingestErr == nil || len(raw) != 0 || len(latest) != 0 {
					t.Fatalf("oversized batch: err=%v stored=%d latest=%d", ingestErr, len(raw), len(latest))
				}
				return
			}
			if ingestErr != nil || len(raw) != n || len(latest) != 1 {
				t.Fatalf("agent retry: err=%v stored=%d latest=%d", ingestErr, len(raw), len(latest))
			}
			for i, r := range raw {
				if r.TS.Unix() != batch[i].TS || r.Value != batch[i].Value {
					t.Fatalf("history changed at %d", i)
				}
			}
			if latest[0].TS.Unix() != now || latest[0].Value != float64(n-1) {
				t.Fatalf("latest regressed after replay: %+v", latest[0])
			}
		})
	}
}
