package dao

import (
	"context"
	"database/sql"
	"net/netip"
	"strings"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// AddressMatch intentionally excludes credentials, heartbeat data and labels.
type AddressMatch struct {
	ID        uint64 `json:"id"`
	ProjectID uint64 `json:"project_id"`
	IP        string `json:"ip"`
	Hostname  string `json:"hostname"`
}

// MatchAddress searches the caller's visible inventory before any pagination.
// Two matches already make the address ambiguous. Stream the small projection
// so alternate IPv6 spellings cannot crowd the intended target off the page.
func (r *AgentRepository) MatchAddress(ctx context.Context, addr netip.Addr, projects []uint64, all bool) (matches []AddressMatch, err error) {
	out := make([]AddressMatch, 0, 2)
	if !addr.IsValid() || addr.Zone() != "" || (!all && len(projects) == 0) {
		return out, nil
	}
	q := r.db.WithContext(ctx).Model(&model.Agent{}).Select("id, project_id, ip, hostname")
	if !all {
		q = q.Where("project_id IN ?", projects)
	}
	addr = addr.Unmap()
	if addr.Is4() {
		// A valid IPv4-mapped IPv6 address starts with a zero group or "::".
		q = q.Where("(ip = ? OR ip LIKE '0%:%' OR ip LIKE '::%')", addr.String())
	} else {
		q = q.Where("ip LIKE '%:%'")
	}
	rows, err := q.Rows()
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); err == nil && closeErr != nil {
			matches, err = nil, closeErr
		}
	}()
	for rows.Next() {
		var match AddressMatch
		var name sql.NullString
		if err := rows.Scan(&match.ID, &match.ProjectID, &match.IP, &name); err != nil {
			return nil, err
		}
		current, err := netip.ParseAddr(strings.TrimSpace(match.IP))
		if err != nil || current.Zone() != "" || current.Unmap() != addr {
			continue
		}
		match.Hostname = name.String
		out = append(out, match)
		if len(out) == 2 {
			break
		}
	}
	return out, rows.Err()
}
