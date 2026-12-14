package bpftelemetry

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/app/plugindata"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 真实环境 rollup 验证（issue #52）：多批造数 → 落 1m/5m/1h 三层 →
// 对比原始层与 rollup 层的实际占用与分位一致性。
//
// 未设置 MYSQL_TEST_HOST 时跳过（沿用既有真实依赖模式）；docker compose
// 见 deploy/e2e/compose.yaml，脚本入口 scripts/e2e/run-real.sh。
//
// 造数规模与文档 §4.4 的行数模型同形：15s 上报节奏 × 32 个 le 槽位，
// 覆盖 2 小时（对齐到整点 ⇒ 1m/5m/1h 各层都落在完整桶上）。
const (
	realEnvSpanHours   = 2
	realEnvBatchGap    = 15 * time.Second
	realEnvLESlots     = 32
	realEnvItemsPerPay = 40
)

// realEnvModelRate 文档 §4.4 的每节点每小时行数模型（32 个 le 槽位）：
//
//	原始层：240 批/小时 × 32 le = 7680
//	1m 层：60 桶/小时 × (32 le + 1 总量哨兵)
//	5m 层：12 桶/小时 × (32 le + 1 总量哨兵)
//	1h 层：1 桶/小时 × (32 le + 1 总量哨兵)
func realEnvModelRate(granularity string) float64 {
	le := float64(realEnvLESlots + 1) // +1 总量哨兵行（le = -1）
	switch granularity {
	case GranularityRaw:
		return 240 * float64(realEnvLESlots)
	case Granularity1m:
		return 60 * le
	case Granularity5m:
		return 12 * le
	case Granularity1h:
		return 1 * le
	}
	return 0
}

// setupRealEnvMySQL 真实 MySQL 环境 + 唯一命名的管理员/项目/节点。
func setupRealEnvMySQL(t *testing.T) (uint64, *model.User, time.Time) {
	t.Helper()
	host := os.Getenv("MYSQL_TEST_HOST")
	if host == "" {
		t.Skip("MYSQL_TEST_HOST is not set")
	}
	port, _ := strconv.Atoi(os.Getenv("MYSQL_TEST_PORT"))
	if port == 0 {
		port = 3306
	}
	if err := db.Init(&conf.DatabaseConfig{
		Driver: "mysql", Host: host, Port: port,
		User: os.Getenv("MYSQL_TEST_USER"), Password: os.Getenv("MYSQL_TEST_PASSWORD"),
		DBName: os.Getenv("MYSQL_TEST_DATABASE"),
	}); err != nil {
		t.Fatalf("init mysql: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		BPFTelemetry: conf.BPFTelemetryConfig{
			HistoryWindowHours: 24, MaxItemsPerPayload: 1000,
			RollupEnabled: true, RetentionHours: 720,
			Rollup1mRetentionHours: 720, Rollup5mRetentionHours: 2160,
			Rollup1hRetentionHours: 4320,
		},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	admin := &model.User{Username: "root-rollup-" + suffix, PasswordHash: "x",
		DisplayName: "root", IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	project := &model.Project{Name: "rollup-" + suffix, OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "uuid-rollup-" + suffix, ProjectID: project.ID,
		Hostname: "node-rollup", IP: "10.0.0.9", Status: model.AgentStatusAllowed,
		AgentInstalled: true, RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	t.Cleanup(func() {
		gormDB := db.GetDB()
		_ = gormDB.Where("agent_id = ?", agent.ID).Delete(&model.BPFHistogramBucket{}).Error
		_ = gormDB.Where("agent_id = ?", agent.ID).Delete(&model.BPFHistogramSample{}).Error
		_ = gormDB.Where("agent_id = ?", agent.ID).Delete(&model.BPFHistogramRollup{}).Error
		_ = gormDB.Delete(&model.Agent{}, agent.ID).Error
		_ = gormDB.Delete(&model.Project{}, project.ID).Error
		_ = gormDB.Delete(&model.User{}, admin.ID).Error
	})
	// 起点对齐到整点：1m / 5m / 1h 三层都落在完整桶上。
	start := now.UTC().Truncate(time.Hour).Add(-realEnvSpanHours * time.Hour)
	return agent.ID, admin, start
}

// realEnvBuckets 构造一批的 32 个 le 槽位（节点侧同口径：le = 1 << slot）。
func realEnvBuckets(t *testing.T, batch int) map[float64]uint64 {
	t.Helper()
	buckets := make(map[float64]uint64, realEnvLESlots)
	base := uint64(batch%97 + 1)
	for slot := 0; slot < realEnvLESlots; slot++ {
		le := float64(uint64(1) << slot)
		buckets[le] = base + uint64(slot)
	}
	return buckets
}

// countRows 统计某层的行数（按 agent 隔离，不受同库其它测试数据影响）。
func countRows(t *testing.T, agentID uint64, granularity string) int64 {
	t.Helper()
	var n int64
	gormDB := db.GetDB().WithContext(context.Background())
	switch granularity {
	case GranularityRaw:
		if err := gormDB.Model(&model.BPFHistogramBucket{}).
			Where("agent_id = ?", agentID).Count(&n).Error; err != nil {
			t.Fatalf("count raw buckets: %v", err)
		}
	default:
		if err := gormDB.Model(&model.BPFHistogramRollup{}).
			Where("agent_id = ? AND granularity = ?", agentID, granularity).
			Count(&n).Error; err != nil {
			t.Fatalf("count %s rollups: %v", granularity, err)
		}
	}
	return n
}

// tableBytes 读 information_schema 的表占用（诊断用；MySQL 统计为近似值）。
func tableBytes(t *testing.T, tables []string) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	gormDB := db.GetDB().WithContext(context.Background())
	rows, err := gormDB.Raw(
		"SELECT table_name, (data_length + index_length) AS bytes "+
			"FROM information_schema.tables WHERE table_schema = ? AND table_name IN ?",
		os.Getenv("MYSQL_TEST_DATABASE"), tables).Rows()
	if err != nil {
		t.Fatalf("read table bytes: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		var bytes int64
		if err := rows.Scan(&name, &bytes); err != nil {
			t.Fatalf("scan table bytes: %v", err)
		}
		out[name] = bytes
	}
	return out
}

// TestRollupRealEnvOccupancyAndQuantiles 真实关系库上的 rollup 验证（#52）：
//  1. 多批造数落三层，量测各层实际行数；
//  2. 按实测速率投影文档 §4.4 的三档保留组合，校验与模型偏差可解释；
//  3. 桶边界对齐窗口上，原始层与 rollup 层的 P50/P95/P99 完全一致；
//  4. rollup 关闭时长窗口回落原始层（不返回空结果）；
//  5. 分层清理互不影响。
func TestRollupRealEnvOccupancyAndQuantiles(t *testing.T) {
	agentID, admin, start := setupRealEnvMySQL(t)
	ctx := context.Background()
	svc := NewService()
	plugindata.SetTypedHandler(svc)
	t.Cleanup(func() { plugindata.SetTypedHandler(nil) })

	// 造数：2 小时 × 15s 节奏 = 480 批，每批 32 个 le 槽位。
	totalBatches := int(realEnvSpanHours * time.Hour / realEnvBatchGap) // 480
	ingested := 0
	for first := 0; first < totalBatches; first += realEnvItemsPerPay {
		items := make([]plugindata.TypedItem, 0, realEnvItemsPerPay)
		for i := first; i < first+realEnvItemsPerPay && i < totalBatches; i++ {
			observed := start.Add(time.Duration(i) * realEnvBatchGap)
			items = append(items, histogramItemWithBuckets(t, rfc3339(observed),
				map[string]any{"pid": i % 16}, realEnvBuckets(t, i)))
		}
		payload := &plugindata.TypedPayload{
			Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram, Items: items,
		}
		n, err := svc.IngestTyped(ctx, agentID, payload)
		if err != nil {
			t.Fatalf("ingest batch %d: %v", first, err)
		}
		ingested += n
	}
	if ingested != totalBatches {
		t.Fatalf("ingested = %d, want %d", ingested, totalBatches)
	}

	// 1) 各层实际行数 vs 文档模型速率。
	spanHours := float64(realEnvSpanHours)
	measured := map[string]float64{}
	for _, granularity := range []string{GranularityRaw, Granularity1m, Granularity5m, Granularity1h} {
		rows := countRows(t, agentID, granularity)
		rate := float64(rows) / spanHours
		measured[granularity] = rate
		model := realEnvModelRate(granularity)
		deviation := (rate - model) / model
		if deviation < 0 {
			deviation = -deviation
		}
		if deviation > 0.1 {
			t.Fatalf("%s rate = %.1f 行/小时, 模型 %.1f, 偏差 %.1f%%（>10%%）",
				granularity, rate, model, deviation*100)
		}
		t.Logf("%s 层：%d 行 / %g 小时 = %.1f 行/小时（模型 %.1f）",
			granularity, rows, spanHours, rate, model)
	}

	// 2) 三档保留组合投影（文档 §4.4）：现状 / 加三层 / 原始层缩到 168h。
	combo := func(rawHours, h1m, h5m, h1h float64) float64 {
		return measured[GranularityRaw]*rawHours +
			measured[Granularity1m]*h1m +
			measured[Granularity5m]*h5m +
			measured[Granularity1h]*h1h
	}
	onlyRaw := combo(720, 0, 0, 0)
	withRollup := combo(720, 720, 2160, 4320)
	shortRaw := combo(168, 720, 2160, 4320)
	ratioWith := (withRollup - onlyRaw) / onlyRaw
	ratioShort := (shortRaw - onlyRaw) / onlyRaw
	// 文档模型：+43%（加三层但原始层不变）与 −34%（原始层缩到 7 天）。
	if ratioWith < 0.43*0.7 || ratioWith > 0.43*1.3 {
		t.Fatalf("加三层组合比率 = %+.1f%%, 文档模型 +43%%（偏差 >30%%）", ratioWith*100)
	}
	// 负比率的容差带是 [−34%×1.3, −34%×0.7]（值越负越「省」）。
	if ratioShort < -0.34*1.3 || ratioShort > -0.34*0.7 {
		t.Fatalf("原始层缩到 168h 组合比率 = %+.1f%%, 文档模型 −34%%（偏差 >30%%）", ratioShort*100)
	}
	bytes := tableBytes(t, []string{"bpf_histogram_buckets", "bpf_histogram_rollups"})
	t.Logf("实际占用：%v（MySQL 统计为近似值）", bytes)

	// 3) 桶边界对齐窗口：原始层与 rollup 层的分位必须完全一致。
	from, to := start, start.Add(realEnvSpanHours*time.Hour)
	rawDist, err := svc.QueryHistograms(ctx, admin, HistogramQuery{
		ProjectID: projectIDOf(t, agentID), Kind: "blockio.latency", From: from, To: to,
	})
	if err != nil || len(rawDist) != 1 {
		t.Fatalf("raw dist = %d err=%v", len(rawDist), err)
	}
	if rawDist[0].Granularity != GranularityRaw {
		t.Fatalf("raw granularity = %q, want %q", rawDist[0].Granularity, GranularityRaw)
	}
	// 800h 窗口超出原始层保留期（720h）⇒ 选中 rollup 层；数据只落在同一段
	// 时间里，两层覆盖的样本集合相同 ⇒ 分位必须一致。
	rollDist, err := svc.QueryHistograms(ctx, admin, HistogramQuery{
		ProjectID: projectIDOf(t, agentID), Kind: "blockio.latency",
		From: from.Add(-800 * time.Hour), To: to,
	})
	if err != nil || len(rollDist) != 1 {
		t.Fatalf("rollup dist = %d err=%v", len(rollDist), err)
	}
	if rollDist[0].Granularity == GranularityRaw {
		t.Fatalf("rollup granularity = %q, want a rollup layer", rollDist[0].Granularity)
	}
	if rawDist[0].TotalCount != rollDist[0].TotalCount {
		t.Fatalf("total = raw %d / rollup %d", rawDist[0].TotalCount, rollDist[0].TotalCount)
	}
	if rawDist[0].P50 != rollDist[0].P50 || rawDist[0].P95 != rollDist[0].P95 ||
		rawDist[0].P99 != rollDist[0].P99 {
		t.Fatalf("quantiles = raw p50=%v p95=%v p99=%v / rollup p50=%v p95=%v p99=%v",
			rawDist[0].P50, rawDist[0].P95, rawDist[0].P99,
			rollDist[0].P50, rollDist[0].P95, rollDist[0].P99)
	}
	t.Logf("分位一致：p50=%v p95=%v p99=%v（rollup 层 %q，总量 %d）",
		rawDist[0].P50, rawDist[0].P95, rawDist[0].P99,
		rollDist[0].Granularity, rawDist[0].TotalCount)

	// 4) rollup 关闭：长窗口回落原始层（不返回空结果）。
	conf.GlobalConfig.BPFTelemetry.RollupEnabled = false
	fallback, err := svc.QueryHistograms(ctx, admin, HistogramQuery{
		ProjectID: projectIDOf(t, agentID), Kind: "blockio.latency",
		From: from.Add(-800 * time.Hour), To: to,
	})
	if err != nil || len(fallback) != 1 {
		t.Fatalf("fallback dist = %d err=%v", len(fallback), err)
	}
	if fallback[0].Granularity != GranularityRaw ||
		fallback[0].TotalCount != rawDist[0].TotalCount {
		t.Fatalf("fallback = granularity %q total %d, want %q / %d",
			fallback[0].Granularity, fallback[0].TotalCount, GranularityRaw, rawDist[0].TotalCount)
	}
	conf.GlobalConfig.BPFTelemetry.RollupEnabled = true

	// 5) 分层清理互不影响：只清 1m 层。
	repo := dao.NewBPFTelemetryRepository()
	cutoff := to.Add(-30 * time.Minute)
	removed, err := repo.DeleteRollupsBefore(ctx, Granularity1m, cutoff)
	if err != nil {
		t.Fatalf("cleanup 1m: %v", err)
	}
	if removed == 0 {
		t.Fatal("1m 层清理未删除任何行")
	}
	for _, granularity := range []string{Granularity5m, Granularity1h} {
		rows, err := repo.ListRollupBuckets(ctx, dao.RollupFilter{
			Granularity: granularity, AgentID: agentID,
		})
		if err != nil {
			t.Fatalf("list %s: %v", granularity, err)
		}
		if len(rows) == 0 {
			t.Fatalf("%s 层被 1m 层的清理连带删除", granularity)
		}
	}
}
