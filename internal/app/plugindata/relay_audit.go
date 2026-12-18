package plugindata

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/oekit/pkg/stringx"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// relayOpenResults 是 OPEN 审计允许的结果码集合（与 relay 插件固定分类一致）。
var relayOpenResults = map[string]bool{
	"ok": true, "no_route": true, "denied": true, "unreachable": true,
	"deadline": true, "loop": true, "busy": true, "bad_request": true,
}

func decodeRelayOpenEventItems(data []byte) ([]RelayOpenEvent, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, errors.New("relay open event is not valid JSON: " + err.Error())
	}
	var rawObjs []json.RawMessage
	switch typed := v.(type) {
	case map[string]any:
		raw, _ := json.Marshal(typed)
		rawObjs = append(rawObjs, raw)
	case []any:
		for _, item := range typed {
			raw, err := json.Marshal(item)
			if err != nil {
				return nil, err
			}
			rawObjs = append(rawObjs, raw)
		}
	default:
		return nil, errors.New("relay open event must be a JSON object or array")
	}
	out := make([]RelayOpenEvent, 0, len(rawObjs))
	for _, raw := range rawObjs {
		var ev RelayOpenEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return nil, fmt.Errorf("invalid relay open event: %w", err)
		}
		ev.TraceID = strings.TrimSpace(ev.TraceID)
		ev.NodeID = strings.TrimSpace(ev.NodeID)
		ev.Origin = strings.TrimSpace(ev.Origin)
		ev.Target = strings.TrimSpace(ev.Target)
		ev.Service = strings.TrimSpace(ev.Service)
		ev.Result = strings.ToLower(strings.TrimSpace(ev.Result))
		if ev.Origin == "" || ev.Target == "" || ev.Service == "" {
			return nil, errors.New("relay open event requires origin, target and service")
		}
		if !relayOpenResults[ev.Result] {
			return nil, fmt.Errorf("invalid relay open result %q", ev.Result)
		}
		if ev.DurationMs < 0 || ev.Bytes < 0 {
			return nil, errors.New("relay open duration_ms/bytes must be non-negative")
		}
		out = append(out, ev)
	}
	return out, nil
}

func truncateField(s string, max int) string {
	out, _ := stringx.TruncBytes(s, max)
	return out
}

func (s *Service) ingestRelayOpenEvents(agent *model.Agent, events []RelayOpenEvent) (int, error) {
	if len(events) == 0 {
		return 0, nil
	}
	if conf.GlobalConfig == nil || !conf.GlobalConfig.Relay.AuditEnabled {
		return 0, nil
	}
	projectID := agent.ProjectID
	nodeID := ""
	if s.nodes != nil {
		if row, err := s.nodes.GetByAgentID(context.Background(), agent.ID); err == nil && row != nil {
			projectID = row.ProjectID
			nodeID = row.NodeID
		}
	}
	now := time.Now().UTC()
	rows := make([]*model.RelayOpenEvent, 0, len(events))
	for _, ev := range events {
		observed := now
		if raw := strings.TrimSpace(ev.ObservedAt); raw != "" {
			if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
				observed = ts.UTC()
			} else if ts, err := time.Parse(time.RFC3339, raw); err == nil {
				observed = ts.UTC()
			}
		}
		nid := ev.NodeID
		if nid == "" {
			nid = nodeID
		}
		rows = append(rows, &model.RelayOpenEvent{
			ProjectID: projectID, AgentID: agent.ID,
			NodeID: truncateField(nid, 255), TraceID: truncateField(ev.TraceID, 64),
			Origin: truncateField(ev.Origin, 255), Target: truncateField(ev.Target, 255),
			Service: truncateField(ev.Service, 128), Result: truncateField(ev.Result, 32),
			DurationMs: ev.DurationMs, Bytes: ev.Bytes, ObservedAt: observed, CreatedAt: now,
		})
	}
	if s.openEvents == nil {
		return 0, apperrors.InternalError("relay open audit repository is not configured")
	}
	if err := s.openEvents.Insert(context.Background(), rows); err != nil {
		return 0, apperrors.WrapDB(err)
	}
	return len(rows), nil
}
