package auth

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/tuxbuddy/manage-service/internal/peerlogout"
	"gorm.io/gorm"
)

// BrowserSession reads the current login method without extending the idle
// timeout. This lets a previously open tab notice logout without a keepalive.
func (s *Service) BrowserSession(ctx context.Context, id string) (*Session, error) {
	if !s.CookieSessionsEnabled() || id == "" {
		return nil, nil
	}
	row, err := s.sessionRepo.Get(ctx, id)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if row.ID != id || now.Sub(row.CreatedAt) > s.cookie.maxAbs || now.Sub(row.LastSeenAt) > s.cookie.idle {
		return nil, nil
	}
	return sessionFromRecord(row, row.LastSeenAt), nil
}

func (s *Service) logoutSettings() (origin, key string, err error) {
	origin = normalizeOrigin(os.Getenv("ARK_CONSOLE_ORIGIN"))
	key = os.Getenv("ARK_LOGOUT_KEY")
	if key == "" {
		return "", "", nil
	}
	if !strings.HasPrefix(origin, "https://") || len(key) < 32 || key == os.Getenv("ARK_ACCESS_TOKEN") || key == os.Getenv("ARK_CONTEXT_TOKEN") || key == s.oidc.ClientSecret {
		return "", "", peerlogout.ErrInvalid
	}
	return origin, key, nil
}

func (s *Service) revokeBrowser(ctx context.Context, id string, t peerlogout.Ticket) (bool, error) {
	rows, err := s.oidcRepo.LogoutBrowser(ctx, id, s.oidc.IssuerURL, t.SubjectHash, t.ID, t.Issued, t.Issued.Add(peerlogout.Lifetime).Local())
	if err != nil {
		return false, err
	}
	s.invalidateSessionTokens(ctx, rows)
	if t.ID != "" {
		_ = s.oidcRepo.CleanupLogoutJTI(ctx, time.Now())
	}
	return len(rows) > 0, nil
}

// StartPeerLogout revokes this browser's Manage OIDC sessions before the
// redirect. No password session can mint a peer logout ticket.
func (s *Service) StartPeerLogout(ctx context.Context, id string) (string, error) {
	row, err := s.BrowserSession(ctx, id)
	if err != nil {
		return "", err
	}
	if row == nil || row.Source != SessionSourceOIDC || !s.MatchesOIDCIssuer(row.OIDCIssuer) || row.OIDCSub == "" {
		if id != "" {
			err = s.sessionRepo.Delete(ctx, id)
		}
		return "", err
	}
	t := peerlogout.Ticket{SubjectHash: peerlogout.Digest(row.OIDCSub), Issued: time.Now()}
	if _, err = s.revokeBrowser(ctx, id, t); err != nil {
		return "", err
	}
	_, key, err := s.logoutSettings()
	if err != nil || key == "" {
		return "", err
	}
	return peerlogout.Seal(key, row.OIDCIssuer, "ark", t.SubjectHash, t.Issued)
}

// PeerDestination accepts no caller-supplied URL. Zeus has already returned
// the browser to our registered logout callback with the matching state.
func (s *Service) PeerDestination(ticket string) (string, error) {
	if ticket == "" {
		return OIDCLogoutLandingURL, nil
	}
	origin, key, err := s.logoutSettings()
	if err != nil {
		return "", err
	}
	if _, err = peerlogout.Open(key, s.oidc.IssuerURL, "ark", ticket, time.Now()); err != nil {
		return "", err
	}
	return origin + peerlogout.Path + "?state=" + ticket, nil
}
func (s *Service) ConsumePeerLogout(ctx context.Context, id, raw string) (string, bool, error) {
	origin, key, err := s.logoutSettings()
	if !s.OIDCEnabled() || err != nil || key == "" {
		return "", false, peerlogout.ErrInvalid
	}
	t, err := peerlogout.Open(key, s.oidc.IssuerURL, "manage", raw, time.Now())
	if err != nil {
		return "", false, err
	}
	clear, err := s.revokeBrowser(ctx, id, t)
	return origin + "/", clear, err
}
