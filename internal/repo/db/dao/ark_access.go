package dao

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// ArkAccess is a per-request snapshot, never a transferable grant. Only the
// directory fields are safe to forward to the browser. Resource keys are for
// the server to intersect with its last inventory, including between syncs.
type ArkAccess struct {
	State    string       `json:"state"`
	Global   bool         `json:"global"`
	Projects []ArkProject `json:"projects"`
	Selected string       `json:"selected,omitempty"`
	Hosts    []ArkHost    `json:"hosts,omitempty"`
	Clusters []string     `json:"clusters,omitempty"`
}

type ArkProject struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}
type ArkHost struct {
	ID      string `json:"id"`
	UUID    string `json:"uuid"`
	Cluster string `json:"cluster_id"`
}

// ArkAccess reads identity, membership and inventory in one DB snapshot.
// No JIT, cached auth users, username/email matches or role hints from Ark.
func (r *UserRepository) ArkAccess(ctx context.Context, issuer, subject, project string, overview bool) (ArkAccess, error) {
	out := ArkAccess{State: "unlinked", Projects: []ArkProject{}}
	id := func(n uint64) string { return strconv.FormatUint(n, 10) }
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var u model.User
		err := tx.Select("id", "oidc_issuer", "oidc_sub", "status", "is_super_admin").
			Where("oidc_issuer = ? AND oidc_sub = ?", issuer, subject).First(&u).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		// Also compare bytes on databases with case-insensitive collations.
		if u.OIDCIssuer == nil || u.OIDCSub == nil || *u.OIDCIssuer != issuer || *u.OIDCSub != subject {
			return nil
		}
		if u.Status != model.UserStatusActive {
			out.State = "disabled"
			return nil
		}
		out.State, out.Global = "active", u.IsSuperAdmin
		q := tx.Table("projects AS p").Order("p.id")
		if u.IsSuperAdmin {
			q = q.Select("p.id, p.name, 'global' AS role")
		} else {
			q = q.Select("p.id, p.name, m.role").Joins("JOIN project_members AS m ON m.project_id=p.id AND m.user_id=?", u.ID)
		}
		var rows []struct {
			ID         uint64
			Name, Role string
		}
		if err = q.Scan(&rows).Error; err != nil {
			return err
		}
		var selected uint64
		for _, p := range rows {
			if !u.IsSuperAdmin && p.Role != model.ProjectRoleAdmin && p.Role != model.ProjectRoleMember {
				continue
			}
			out.Projects = append(out.Projects, ArkProject{ID: id(p.ID), Name: p.Name, Role: p.Role})
			if project == id(p.ID) || (!u.IsSuperAdmin && project == "" && selected == 0) {
				selected = p.ID
			}
		}
		if selected == 0 {
			return nil
		}
		out.Selected = id(selected)
		if overview {
			return nil
		}
		var clusters []uint64
		if err = tx.Model(&model.Cluster{}).Where("project_id = ?", selected).Pluck("id", &clusters).Error; err != nil {
			return err
		}
		environments := map[uint64]bool{0: true}
		for _, cid := range clusters {
			environments[cid] = true
			out.Clusters = append(out.Clusters, id(cid))
		}
		var agents []model.Agent
		if err = tx.Select("id", "agent_uuid", "cluster_id").Where("project_id = ?", selected).Find(&agents).Error; err != nil {
			return err
		}
		for _, a := range agents {
			if a.AgentUUID != "" && environments[a.ClusterID] {
				out.Hosts = append(out.Hosts, ArkHost{ID: id(a.ID), UUID: a.AgentUUID, Cluster: id(a.ClusterID)})
			}
		}
		return nil
	}, &sql.TxOptions{ReadOnly: true})
	return out, err
}
