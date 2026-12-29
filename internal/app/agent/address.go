package agent

import (
	"context"
	"net/netip"
	"strings"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// AddressMatch exposes only the identity of an exact result.
type AddressMatch = dao.AddressMatch

// MatchAddressFor returns zero, one or two visible matches. The latter
// is an ambiguity signal only and cannot select a target for the operator.
func (s *Service) MatchAddressFor(ctx context.Context, user *model.User, ip string) ([]AddressMatch, error) {
	all, ids, err := s.scopeFor(ctx, user)
	if err != nil {
		return nil, err
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil || addr.Zone() != "" {
		return nil, apperrors.BadRequest("exact_ip requires an IPv4 or IPv6 address in keyword")
	}
	matches, err := s.repo.MatchAddress(ctx, addr, ids, all)
	if err != nil {
		return nil, wrapDBError(err)
	}
	return matches, nil
}
