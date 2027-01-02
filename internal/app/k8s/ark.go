package k8s

import (
	"context"
	"fmt"
	"time"

	"github.com/tuxbuddy/manage-service/internal/app/auth"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

// InventoryItem deliberately excludes arbitrary node/container labels, images,
// annotations and raw runtime data. A pod is an observation, not a claim of readiness.
type InventoryItem struct {
	Kind       string    `json:"kind"`
	UID        string    `json:"uid"`
	Name       string    `json:"name"`
	Namespace  string    `json:"namespace,omitempty"`
	AgentID    uint64    `json:"agent_id"`
	HostUUID   string    `json:"host_uuid"`
	ClusterID  uint64    `json:"cluster_id"`
	ProjectID  uint64    `json:"project_id"`
	ReportedAt time.Time `json:"reported_at"`
}
type InventorySnapshot struct {
	ProjectID uint64          `json:"project_id"`
	Items     []InventoryItem `json:"items"`
	Total     int             `json:"total"`
}

func (s *Service) ArkInventory(ctx context.Context, projectID uint64) (*InventorySnapshot, error) {
	bound, err := auth.ReadProject(ctx, auth.ScopeReadK8s)
	if err != nil || projectID == 0 || bound != projectID {
		return nil, apperrors.Forbidden("a matching project k8s:read credential is required")
	}
	const limit = 10000
	rows, err := s.k8s.ListScoped(ctx, []uint64{projectID}, "", limit+1)
	if err != nil {
		return nil, apperrors.InternalError("unable to read Kubernetes inventory")
	}
	if len(rows) > limit {
		return nil, apperrors.InternalError("Kubernetes snapshot exceeds inventory limit")
	}
	out := &InventorySnapshot{ProjectID: projectID, Items: []InventoryItem{}}
	seen := map[string]InventoryItem{}
	for _, row := range rows {
		item := InventoryItem{ProjectID: row.ProjectID, AgentID: row.AgentID, ClusterID: row.ClusterID, HostUUID: row.AgentUUID, ReportedAt: row.ReportedAt.UTC()}
		switch row.Kind {
		case KindNode:
			if row.Name == "" || row.ResourceID == "" {
				continue
			}
			item.Kind, item.UID, item.Name = "k8s_node", row.ResourceID, row.Name
		case KindContainer:
			labels := UnmarshalLabels(row.LabelsJSON)
			item.Kind, item.UID, item.Name, item.Namespace = "k8s_pod", labels["pod.uid"], labels["pod.name"], row.Namespace
			if item.UID == "" || item.Name == "" || item.Namespace == "" {
				continue
			}
		default:
			continue
		}
		key := fmt.Sprintf("%d/%s/%s", item.AgentID, item.Kind, item.UID)
		if prev, ok := seen[key]; ok {
			if prev.Name != item.Name || prev.Namespace != item.Namespace {
				return nil, apperrors.InternalError("ambiguous Kubernetes resource identity")
			}
			continue
		}
		seen[key] = item
		out.Items = append(out.Items, item)
	}
	out.Total = len(out.Items)
	return out, nil
}
