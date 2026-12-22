package auth

import (
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/peerlogout"
)

func TestUnifiedBrowserLogout(t *testing.T) {
	idp := newMockOIDCProvider(t)
	s := newOIDCTestService(t, idp, nil)
	key := strings.Repeat("z", 48)
	t.Setenv("ARK_LOGOUT_KEY", key)
	t.Setenv("ARK_CONSOLE_ORIGIN", "https://ark.example.test")
	ctx := t.Context()
	create := func(sub, sid string) *Session {
		t.Helper()
		row, err := s.CreateSession(42, SessionMeta{Source: SessionSourceOIDC, OIDCIssuer: idp.issuer, OIDCSub: sub, OIDCSID: sid})
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	token := func(sub string, at time.Time) string {
		raw, err := peerlogout.Seal(key, idp.issuer, "manage", peerlogout.Digest(sub), at)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	check := func(row *Session, exists bool) {
		t.Helper()
		v, err := s.BrowserSession(ctx, row.ID)
		if err != nil || (v != nil) != exists {
			t.Fatal("unexpected session state", err)
		}
	}
	first, duplicate, other := create("a", "browser-1"), create("a", "browser-1"), create("a", "browser-2")
	pw, err := s.CreateSession(42)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []*Session{first, pw} {
		wrong := token("b", time.Now())
		if _, clear, err := s.ConsumePeerLogout(ctx, row.ID, wrong); err != nil || clear {
			t.Fatal("wrong user cleared", err)
		}
	}
	if _, clear, err := s.ConsumePeerLogout(ctx, pw.ID, token("a", time.Now())); err != nil || clear {
		t.Fatal("password cleared", err)
	}
	if _, clear, err := s.ConsumePeerLogout(ctx, first.ID, token("a", first.CreatedAt.Add(-time.Second))); err != nil || clear {
		t.Fatal("fresh login cleared", err)
	}
	raw := token("a", time.Now())
	landing, clear, err := s.ConsumePeerLogout(ctx, first.ID, raw)
	if err != nil || landing != "https://ark.example.test/" || !clear {
		t.Fatal(landing, clear, err)
	}
	check(first, false)
	check(duplicate, false)
	check(other, true)
	check(pw, true)
	if _, clear, err = s.ConsumePeerLogout(ctx, other.ID, raw); err != nil || clear {
		t.Fatal("replay", err)
	}
	check(other, true)
	out, err := s.StartPeerLogout(ctx, other.ID)
	if err != nil || out == "" {
		t.Fatal(err)
	}
	if _, err = peerlogout.Open(key, idp.issuer, "ark", out, time.Now()); err != nil {
		t.Fatal(err)
	}
	dest, err := s.PeerDestination(out)
	if err != nil || dest != "https://ark.example.test"+peerlogout.Path+"?state="+out {
		t.Fatal("bad peer redirect")
	}
	check(other, false)
	check(pw, true)
	if out, err = s.StartPeerLogout(ctx, pw.ID); err != nil || out != "" {
		t.Fatal("password minted a ticket")
	}
	t.Setenv("ARK_CONSOLE_ORIGIN", "https://ark.example.test/path")
	if _, err = s.PeerDestination(raw); err == nil {
		t.Fatal("accepted invalid destination")
	}
}
