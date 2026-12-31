package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// HeartbeatBlocks 心跳携带的运行时观测块（manage-agent#42/#43 配套）。
//
// 两块都以原样 JSON（json.RawMessage）解析、落库与透传：字段名与 manage-agent
// 线上形态逐字对齐——persistence_stats 数组元素见其 internal/heartbeat/
// persistence.go 的 MechanismStats，edge 见其 internal/edge/edge.go 的 Status；
// agent 后续新增字段控制面不裁剪、不丢（向前兼容）。
type HeartbeatBlocks struct {
	PersistenceStats json.RawMessage `json:"persistence_stats,omitempty" openapi:"array"`
	Edge             json.RawMessage `json:"edge,omitempty" openapi:"object"`
}

// ParseHeartbeatBlocks 从心跳原始 JSON 体中解析两个观测块。
//
// HTTP 心跳体（agent 上报 agent_version + 观测块）与 legacy TCP 心跳的
// SystemInfo JSON blob 同形（都是含这两个键的 JSON 对象），共用本函数。
// 容错规则（观测块异常绝不影响心跳本体——心跳是存活路径）：
//   - body 为空 / 不是 JSON 对象 → 返回 nil（本次心跳无块，落库时清空旧快照）；
//   - 块缺席 → 对应字段为空；
//   - 块类型不符（persistence_stats 非数组、edge 非对象）→ 丢弃该块；
//   - 块内未知字段 → 原样保留。
func ParseHeartbeatBlocks(body []byte) *HeartbeatBlocks {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var raw struct {
		PersistenceStats json.RawMessage `json:"persistence_stats"`
		Edge             json.RawMessage `json:"edge"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil
	}
	blocks := &HeartbeatBlocks{}
	if jsonKindIs(raw.PersistenceStats, '[') {
		blocks.PersistenceStats = raw.PersistenceStats
	}
	if jsonKindIs(raw.Edge, '{') {
		blocks.Edge = raw.Edge
	}
	if len(blocks.PersistenceStats) == 0 && len(blocks.Edge) == 0 {
		return nil
	}
	return blocks
}

// jsonKindIs 判断 JSON 片段的首个非空白字节（'[' = 数组，'{' = 对象）。
// RawMessage 来自已解析成功的父对象，必是合法 JSON，只需判顶层形状。
func jsonKindIs(raw json.RawMessage, kind byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == kind
}

// ParseHeartbeatTerminalEnabled 从心跳原始 JSON 体解析终端能力开关
// （issue #96，字段契约 terminal_enabled bool omitempty，manage-agent#115）。
//
// 返回 nil = 字段缺席（旧版本 agent 从未上报，调用方按 agent_version 兜底
// 判定能力）；非 nil = 最近一次心跳上报的实际 enable_terminal 值。解析失败
// 与缺席同口径返回 nil（能力标志异常绝不影响心跳本体——心跳是存活路径）。
func ParseHeartbeatTerminalEnabled(body []byte) *bool {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var raw struct {
		TerminalEnabled *bool `json:"terminal_enabled"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil
	}
	return raw.TerminalEnabled
}

// ParseHeartbeatFileManagerEnabled 从心跳原始 JSON 体解析文件管理只读能力位
// （字段契约 file_manager_enabled bool omitempty）。返回 nil = 字段缺席
// （旧版本 agent 或未开启 enable_file_manager），一律视为不支持；解析失败
// 与缺席同口径返回 nil（能力标志异常绝不影响心跳本体）。
func ParseHeartbeatFileManagerEnabled(body []byte) *bool {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var raw struct {
		FileManagerEnabled *bool `json:"file_manager_enabled"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil
	}
	return raw.FileManagerEnabled
}

// rawJSON 把落库的 JSON 文本转成响应用的 RawMessage；空串 → nil（omitempty 省略）。
func rawJSON(text string) json.RawMessage {
	if text == "" {
		return nil
	}
	return json.RawMessage(text)
}

// RuntimeStatus 节点运行时状态视图（GET /api/v1/agents/:agent_id/runtime-status）：
// 心跳新鲜度（last_heartbeat_at / heartbeat_age_sec / online）+ 最近一次心跳
// 上报的两个观测块（原样 JSON，字段契约见 HeartbeatBlocks）。
type RuntimeStatus struct {
	ProjectID       uint64 `json:"project_id"`
	AgentID         uint64 `json:"agent_id"`
	Online          string `json:"online"`
	LastHeartbeatAt int64  `json:"last_heartbeat_at"`
	// HeartbeatAgeSec 是请求时点距上次心跳的秒数（now - last_seen_at，
	// 时钟回拨时钳到 0）——比单看时间戳更直接的新鲜度口径。
	HeartbeatAgeSec  int64           `json:"heartbeat_age_sec"`
	PersistenceStats json.RawMessage `json:"persistence_stats,omitempty" openapi:"array"`
	Edge             json.RawMessage `json:"edge,omitempty" openapi:"object"`
}

// RuntimeStatusFor 按操作者数据范围查询节点运行时状态。
// 可见性判定与 GetFor 完全一致（共用 visibleAgent），保证两个读端点口径相同。
func (s *Service) RuntimeStatusFor(ctx context.Context, operator *model.User, agentID uint64) (*RuntimeStatus, error) {
	agent, err := s.visibleAgent(ctx, operator, agentID)
	if err != nil {
		return nil, err
	}
	age := time.Since(agent.LastSeenAt)
	if age < 0 {
		age = 0
	}
	return &RuntimeStatus{
		ProjectID:        agent.ProjectID,
		AgentID:          agent.ID,
		Online:           s.onlineOf(agent),
		LastHeartbeatAt:  agent.LastSeenAt.Unix(),
		HeartbeatAgeSec:  int64(age.Seconds()),
		PersistenceStats: rawJSON(agent.PersistenceStatsJSON),
		Edge:             rawJSON(agent.EdgeStatusJSON),
	}, nil
}
