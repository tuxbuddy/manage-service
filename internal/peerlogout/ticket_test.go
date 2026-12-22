package peerlogout

import (
	"strings"
	"testing"
	"time"
)

func TestPeerLogoutEnvelope(t *testing.T) {
	const issuer = "https://id.example.test"
	key := strings.Repeat("k", 40)
	now := time.Now()
	h := Digest("same-sub")
	raw, err := Seal(key, issuer, "ark", h, now)
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := Open(key, issuer, "ark", raw, now.Add(1*time.Second))
	if err != nil || ticket.SubjectHash != h || ticket.ID == "" || !ticket.Issued.Equal(now) {
		t.Fatal("handoff rejected", err)
	}
	next, err := Seal(key, issuer, "ark", h, now)
	if err != nil || next == raw {
		t.Fatal("ticket reuse")
	}
	for _, f := range []struct {
		key, iss, dest, raw string
		at                  time.Time
	}{
		{key, issuer, "manage", raw, now}, {key, issuer + "/", "ark", raw, now}, {key + "x", issuer, "ark", raw, now},
		{key, issuer, "ark", raw + "A", now}, {key, issuer, "ark", raw[:len(raw)-5], now},
		{key, issuer, "ark", raw, now.Add(-time.Minute)}, {key, issuer, "ark", raw, now.Add(Lifetime)},
	} {
		if _, err = Open(f.key, f.iss, f.dest, f.raw, f.at); err == nil {
			t.Error("invalid handoff allowed")
		}
	}
}
