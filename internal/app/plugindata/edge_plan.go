package plugindata

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const edgePlanPrefix = "edge-local-plan:"

// Only the versioned edge-local-plan envelope carries PlanResult JSON.
// Legacy collectors with type 1 continue to use protobuf MetricsData.
// The type 3 exception does not allow arbitrary log ingestion.
func decodeEdgePlan(shell typedShell) (*model.EdgePlanRun, error) {
	invalid := errors.New("invalid offline plan result")
	name := strings.TrimPrefix(shell.plugin, edgePlanPrefix)
	if name == "" || name != strings.TrimSpace(name) || len(name) > 112 || !utf8.ValidString(name) ||
		strings.IndexFunc(name, unicode.IsControl) >= 0 || shell.version != "1" || len(shell.dataEntries) != 1 {
		return nil, invalid
	}
	raw := shell.dataEntries[0]
	if len(raw) > 512<<10 || !utf8.Valid(raw) {
		return nil, invalid
	}
	var p struct {
		Plan      string `json:"plan"`
		Kind      string `json:"kind"`
		TS        int64  `json:"ts"`
		OK        *bool  `json:"ok"`
		Denied    bool   `json:"denied"`
		Error     string `json:"error"`
		Output    string `json:"output"`
		Truncated bool   `json:"truncated"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&p) != nil || len(bytes.TrimSpace(raw[dec.InputOffset():])) != 0 ||
		p.OK == nil || p.Plan != name || p.TS <= 0 || p.TS > time.Now().Add(maxFutureSkew).Unix() ||
		len(p.Output) > 64<<10 || len(p.Error) > 4096 || (*p.OK && (p.Denied || p.Error != "")) {
		return nil, invalid
	}
	if !(shell.dataType == DataTypeTMMetrics && p.Kind == "collect_metric" || shell.dataType == 3 && p.Kind == "diag_snapshot") {
		return nil, invalid
	}
	return &model.EdgePlanRun{Plan: name, Kind: p.Kind, OK: *p.OK, Truncated: p.Truncated,
		ObservedAt: time.Unix(p.TS, 0).UTC(), Payload: raw}, nil
}

func (s *Service) ingestEdgePlan(ctx context.Context, agentID, projectID uint64, row *model.EdgePlanRun) (int, error) {
	node, err := s.agents.GetByID(ctx, agentID)
	if err != nil {
		return 0, apperrors.Wrap(apperrors.CodeDBError, "offline plan identity unavailable", err)
	}
	if node.AgentUUID == "" || node.ProjectID != projectID || !node.AgentInstalled || node.Status != model.AgentStatusAllowed {
		return 0, apperrors.Forbidden("offline plan identity changed")
	}
	row.AgentID, row.ProjectID, row.ReceivedAt = agentID, projectID, time.Now().UTC()
	if err := s.rows.InsertEdgePlan(ctx, row, node.AgentUUID); err != nil {
		return 0, apperrors.Wrap(apperrors.CodeDBError, "insert offline plan failed", err)
	}
	return 1, nil
}
