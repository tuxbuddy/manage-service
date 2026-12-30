package plugindata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	maxMetricsPerPayload = 20000
	maxFutureSkew        = 10 * time.Minute
	// SysInfoPlugin 是旧 sysinfo-collector 插件名。
	SysInfoPlugin = "sysinfo_collector"
)

// Service 负责旧插件数据入库与查询。
type Service struct {
	rows       *dao.PluginDataRepository
	ch         *clickhouseStore
	agents     *dao.AgentRepository
	nodes      *dao.RelayNodeRepository
	openEvents *dao.RelayOpenEventRepository
}

func NewService() *Service {
	return &Service{
		rows:       dao.NewPluginDataRepository(),
		ch:         sharedClickHouseStore(),
		agents:     dao.NewAgentRepository(),
		nodes:      dao.NewRelayNodeRepository(),
		openEvents: dao.NewRelayOpenEventRepository(),
	}
}

// insertRows 写入插件原始数据：配置 ClickHouse 时写 CH（与指标面同库），
// 未配置或初始化失败时回退 SQLite instance_plugin_data。
func (s *Service) insertRows(ctx context.Context, rows []*model.InstancePluginData) error {
	if s.ch != nil {
		return s.ch.Insert(ctx, rows)
	}
	return s.rows.Insert(ctx, rows)
}

func (s *Service) listRows(ctx context.Context, agentID uint64, plugin, group, keyword string, limit int) ([]*model.InstancePluginData, error) {
	if s.ch != nil {
		return s.ch.List(ctx, agentID, plugin, group, keyword, limit)
	}
	return s.rows.List(ctx, agentID, plugin, group, keyword, limit)
}

func (s *Service) listLatestRows(ctx context.Context, agentID uint64, plugin, group, keyword string, limit int) ([]*model.InstancePluginData, error) {
	if s.ch != nil {
		return s.ch.ListLatest(ctx, agentID, plugin, group, keyword, limit)
	}
	rows, err := s.rows.List(ctx, agentID, plugin, group, keyword, limit)
	if err != nil {
		return nil, err
	}
	return dedupeLatest(rows), nil
}

// Ingest 解析一份原始插件上报并落库。
//
// data_type 分流（issue #8）：0/1 走旧 MetricsData 路径；41/42 委托给
// 类型化遥测处理（bpf 直方图 / 内核事件，装配时注入）；其余类型明确
// 拒绝（4xx + 指标），不做猜测性解析。
// 数值型指标同时写入 metric_samples，保持旧 os_monitor 图表可用；
// 字符串型指标（BIOS、内核模块、用户、sysctl 等）只写 instance_plugin_data。
func (s *Service) Ingest(ctx context.Context, agentID uint64, raw []byte) (int, error) {
	return s.IngestUpload(ctx, agentID, raw, "")
}

// IngestUpload recognizes an optional identity for the legacy MetricsData
// path (data type 0/1). Typed messages keep their existing delivery contracts.
func (s *Service) IngestUpload(ctx context.Context, agentID uint64, raw []byte, upload string) (int, error) {
	if upload != "" && !dao.ValidPluginUploadID(upload) {
		return 0, apperrors.BadRequest("invalid plugin upload ID")
	}
	state, err := s.agents.AccessStateByID(ctx, agentID)
	if err != nil {
		// This is the admission read. Never classify a later failure as a
		// non-write just because an error contains a SQLite busy message.
		if ctx.Err() == nil && s.agents.IsSQLiteReadBusy(err) {
			return 0, apperrors.RefusedIngest("sqlite busy: agent status unavailable before ingest", err)
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, apperrors.NotFound("agent not found")
		}
		return 0, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if state.Status != model.AgentStatusAllowed || !state.AgentInstalled {
		return 0, apperrors.Forbidden("agent is blocked or not installed")
	}
	// 下游仅需节点身份与项目归属（relay open 事件），不加载整行大字段。
	agent := &model.Agent{ID: agentID, ProjectID: state.ProjectID}
	// 类型化分流：白名单外返回 UnsupportedDataTypeError（可诊断 4xx + 计数）。
	typed, err := DecodeTyped(raw)
	if err != nil {
		var unsupported *UnsupportedDataTypeError
		if errors.As(err, &unsupported) {
			countUnknownDataType()
			return 0, apperrors.BadRequest(err.Error())
		}
		return 0, apperrors.BadRequest("invalid plugin payload: " + err.Error())
	}
	if typed != nil {
		if typed.EdgePlan != nil {
			return s.ingestEdgePlan(ctx, agentID, state.ProjectID, typed.EdgePlan)
		}
		if typed.DataType == DataTypeRelayOpenEvent {
			if typed.Plugin != "relay" {
				return 0, apperrors.BadRequest("relay open events require plugin name relay")
			}
			return s.ingestRelayOpenEvents(agent, typed.RelayOpenEvents)
		}
		if typed.DataType == DataTypeVulnFinding {
			if typed.Plugin != "vuln-scanner" {
				return 0, apperrors.BadRequest("vuln findings require plugin name vuln-scanner")
			}
			handler := vulnFindingsIngestHandler()
			if handler == nil {
				return 0, apperrors.InternalError("vuln findings handler is not wired")
			}
			return handler(ctx, agentID, typed.VulnFindings)
		}
		if typed.DataType == DataTypeBaselineFinding {
			// 插件名与清单 name 逐字一致（拼写分裂是 vuln-scanner 的存量
			// 教训：datachan 原样转发插件自编码帧）。
			if typed.Plugin != "baseline-scanner" {
				return 0, apperrors.BadRequest("baseline findings require plugin name baseline-scanner")
			}
			handler := baselineFindingsIngestHandler()
			if handler == nil {
				return 0, apperrors.InternalError("baseline findings handler is not wired")
			}
			return handler(ctx, agentID, typed.Attr, typed.BaselineFindings)
		}
		handler := typedIngestHandler()
		if handler == nil {
			return 0, apperrors.InternalError("typed telemetry handler is not wired")
		}
		return handler.IngestTyped(ctx, agentID, typed)
	}
	payload, err := Decode(raw)
	if err != nil {
		return 0, apperrors.BadRequest("invalid plugin payload: " + err.Error())
	}
	if len(payload.Metrics) == 0 {
		return 0, nil
	}
	if len(payload.Metrics) > maxMetricsPerPayload {
		return 0, apperrors.PayloadTooLarge("plugin batch exceeds the metric limit")
	}
	now := time.Now().UTC()
	if upload != "" && s.ch != nil {
		// ClickHouse persists created_at at millisecond precision.
		now = now.Truncate(time.Millisecond)
	}
	rows := make([]*model.InstancePluginData, 0, len(payload.Metrics))
	for _, metric := range payload.Metrics {
		name := strings.TrimSpace(metric.Name)
		group := strings.TrimSpace(metric.Group)
		if name == "" {
			continue
		}
		ts := pluginMetricTime(metric.TS, now)
		tags := metric.Tags
		if tags == nil {
			tags = map[string]string{}
		}
		encodedTags, _ := json.Marshal(tags)
		rows = append(rows, &model.InstancePluginData{
			AgentID: agentID, Plugin: payload.Plugin, Version: payload.Version,
			DataType: payload.DataType, GroupName: group, MetricName: name,
			NumValue: metric.Num, StrValue: metric.Str, TagsJSON: string(encodedTags),
			TS: ts, CreatedAt: now,
		})
	}
	result, received, err := s.storeUpload(ctx, state.ProjectID, upload, raw, rows)
	if err != nil {
		if errors.Is(err, dao.ErrPluginUploadConflict) {
			return 0, apperrors.Conflict("plugin upload ID does not match the original upload")
		}
		if errors.Is(err, dao.ErrPluginWindowFull) {
			return 0, apperrors.RefusedIngest("plugin receipt window awaiting confirmation", err)
		}
		// Only the raw batch has not committed. Never request a replay
		// after a later metric projection or typed handler fails.
		if errors.Is(err, dao.ErrIncompleteBatchRolledBack) {
			return 0, apperrors.RefusedIngest("incomplete plugin batch rolled back; retry later", err)
		}
		if errors.Is(err, dao.ErrTelemetryNotWritten) {
			return 0, apperrors.RefusedIngest("sqlite busy: plugin batch not accepted; retry later", err)
		}
		return 0, apperrors.Wrap(apperrors.CodeDBError, "insert plugin data failed", err)
	}
	if result.Duplicate && !result.Reconciled {
		return 0, nil
	}
	if result.Reconciled {
		now = received
	}
	samples := pluginSamples(payload.Metrics, now)
	if len(samples) > 0 {
		metricSvc := metricsvc.NewService()
		for start := 0; start < len(samples); start += 5000 {
			end := start + 5000
			if end > len(samples) {
				end = len(samples)
			}
			if err := metricSvc.Ingest(ctx, agentID, samples[start:end]); err != nil && !isNoValidSamples(err) {
				uploads.Lock()
				uploads.counts.FailedProjections++
				uploads.Unlock()
				// 插件原始数据已经落库；数值指标失败不回滚，避免 agent 重试造成重复。
				break
			}
		}
	}
	if result.Duplicate {
		return 0, nil
	}
	return len(rows), nil
}

func pluginMetricTime(ts, received time.Time) time.Time {
	if ts.IsZero() || ts.After(received.Add(maxFutureSkew)) {
		return received
	}
	return ts.UTC()
}

// Derive samples only after confirming raw storage. Reusing the first
// receive time makes both the missing-time default and future-skew cutoff
// independent of how long it took the collector to retry.
func pluginSamples(metrics []Metric, received time.Time) []metricsvc.Sample {
	samples := make([]metricsvc.Sample, 0, len(metrics))
	for _, m := range metrics {
		if m.Num == nil {
			continue
		}
		name := strings.TrimSpace(m.Name)
		if name == "" {
			continue
		}
		if len(name) > 64 {
			name = name[:64]
		}
		tags := make(map[string]string, len(m.Tags)+1)
		for k, v := range m.Tags {
			tags[k] = v
		}
		if group := strings.TrimSpace(m.Group); group != "" {
			if _, ok := tags["group"]; !ok {
				tags["group"] = group
			}
		}
		samples = append(samples, metricsvc.Sample{
			Metric: name, Value: *m.Num, Tags: tags, TS: pluginMetricTime(m.TS, received).Unix(),
		})
	}
	return samples
}

func isNoValidSamples(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no valid samples")
}

// List 查询插件数据；latest=true 时每个 metric 只保留最新一条。
func (s *Service) List(ctx context.Context, operator *model.User, agentID uint64,
	plugin, group, keyword string, latest bool, limit int,
) ([]*model.InstancePluginData, error) {
	if _, err := agentsvc.NewService().GetFor(ctx, operator, agentID); err != nil {
		return nil, err
	}
	if latest {
		rows, err := s.listLatestRows(ctx, agentID, plugin, group, keyword, limit)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "list plugin data failed", err)
		}
		return rows, nil
	}
	rows, err := s.listRows(ctx, agentID, plugin, group, keyword, limit)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list plugin data failed", err)
	}
	return rows, nil
}

// LatestGroup 返回某节点某插件/分组的最新值；供 inventory 合并补丁/系统参数。
func (s *Service) LatestGroup(ctx context.Context, agentID uint64, plugin, group string) ([]*model.InstancePluginData, error) {
	return s.listLatestRows(ctx, agentID, plugin, group, "", 5000)
}

// Groups 返回插件/分组清单与最后上报时间。
func (s *Service) Groups(ctx context.Context, operator *model.User, agentID uint64) ([]*dao.PluginGroup, error) {
	if _, err := agentsvc.NewService().GetFor(ctx, operator, agentID); err != nil {
		return nil, err
	}
	var (
		rows []*dao.PluginGroup
		err  error
	)
	if s.ch != nil {
		rows, err = s.ch.Groups(ctx, agentID)
	} else {
		rows, err = s.rows.Groups(ctx, agentID)
	}
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list plugin groups failed", err)
	}
	return rows, nil
}

// RunRetention 周期清理过期插件数据；RetentionHours <= 0 时禁用。
func (s *Service) RunRetention(ctx context.Context, logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
}) {
	hours := 168
	if conf.GlobalConfig != nil && conf.GlobalConfig.PluginData.RetentionHours >= 0 {
		hours = conf.GlobalConfig.PluginData.RetentionHours
	}
	if hours <= 0 {
		return
	}
	if s.ch != nil {
		// ClickHouse 表已按保留期配置 TTL；周期清理不再发 ALTER DELETE，
		// 避免每小时对千万行表创建 mutation。
		logger.Info("plugin data retention delegated to clickhouse table TTL", "hours", hours)
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cutoff := time.Now().UTC().Add(-time.Duration(hours) * time.Hour)
			// 离线回执保存在控制库，按签收时间保留。迟到的快照也有完整保留期。
			if _, err := s.rows.DeleteEdgePlansBefore(ctx, cutoff); err != nil {
				logger.Warn("offline plan retention failed", "error", err.Error())
			}
			if s.ch != nil {
				continue
			}
			deleted, err := s.rows.DeleteBefore(ctx, cutoff)
			if err != nil {
				logger.Warn("plugin data retention failed", "error", err.Error())
			} else if deleted > 0 {
				logger.Info("plugin data retention cleaned", "deleted", deleted)
			}
		}
	}
}

// DecodeMetrics 只解码不落库，供测试与调试。
func DecodeMetrics(raw []byte) ([]Metric, error) {
	payload, err := Decode(raw)
	if err != nil {
		return nil, err
	}
	return payload.Metrics, nil
}

// FormatSummary 返回适合日志/接口的简短摘要。
func (s *Service) FormatSummary(agentID uint64, count int) string {
	return fmt.Sprintf("agent %d plugin data rows=%d", agentID, count)
}

func dedupeLatest(rows []*model.InstancePluginData) []*model.InstancePluginData {
	seen := make(map[string]bool, len(rows))
	out := make([]*model.InstancePluginData, 0, len(rows))
	for _, row := range rows {
		key := row.Plugin + "\x00" + row.GroupName + "\x00" + row.MetricName
		// 旧 sysinfo 插件把“模块名/参数名”放在 str_value，metric_name 是
		// 通用名（module/system_arg）；这类行必须按 str_value 区分。
		if row.StrValue != "" {
			key += "\x00" + row.StrValue
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, row)
	}
	return out
}
