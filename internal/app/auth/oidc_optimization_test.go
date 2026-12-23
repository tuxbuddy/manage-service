package auth

import (
	"context"
	"testing"
	"time"
)

// TestOIDCDiscoverySingleFlightConcurrent 并发首次登录只触发一次 discovery，
// 其余协程等待同一结果（避免 IdP 惊群与重复构造 JWKS verifier）。
func TestOIDCDiscoverySingleFlightConcurrent(t *testing.T) {
	m := newMockOIDCProvider(t)
	gate := make(chan struct{})
	m.discoveryGate = gate
	s := newOIDCTestService(t, m, nil)

	const n = 8
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			_, _, _, err := s.OIDCAuthorizeURL(context.Background())
			errs <- err
		}()
	}
	deadline := time.Now().Add(3 * time.Second)
	for m.discoveryHits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if m.discoveryHits.Load() != 1 {
		close(gate)
		t.Fatalf("discovery hits before gate release = %d, want 1", m.discoveryHits.Load())
	}
	time.Sleep(50 * time.Millisecond)
	if hits := m.discoveryHits.Load(); hits != 1 {
		close(gate)
		t.Fatalf("concurrent callers fetched discovery %d times, want 1", hits)
	}
	close(gate)
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent authorize err: %v", err)
		}
	}
}

func benchOIDCService(b *testing.B) *Service {
	b.Helper()
	s := &Service{secret: []byte("bench-secret-key")}
	var err error
	if s.oidcStateCipher, err = deriveDomainAEAD(s.secret, oidcStateAAD); err != nil {
		b.Fatal(err)
	}
	if s.oidcSessionCipher, err = deriveDomainAEAD(s.secret, oidcSessionTokenAAD); err != nil {
		b.Fatal(err)
	}
	return s
}

func BenchmarkOIDCStateSealOpen(b *testing.B) {
	s := benchOIDCService(b)
	rec := oidcState{
		State: "state-0123456789", Nonce: "nonce-0123456789", Verifier: "verifier-0123456789abcdef0123456789abcdef",
		RedirectURI: "https://manage.example.com/api/v1/auth/oidc/callback", ReturnTo: "/manage/workbench",
		CreatedAt: time.Now(),
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sealed, err := s.sealOIDCState(rec)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := s.openOIDCState(sealed); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkOIDCSessionIDTokenSealOpen(b *testing.B) {
	s := benchOIDCService(b)
	raw := "eyJhbGciOiJSUzI1NiIsImtpZCI6IjAxMjM0In0.eyJzdWIiOiJ1LTEiLCJzaWQiOiJzLTEifQ.signature"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sealed, err := s.sealSessionIDToken("session-0123456789", raw)
		if err != nil {
			b.Fatal(err)
		}
		if got := s.openSessionIDToken("session-0123456789", sealed); got != raw {
			b.Fatal("roundtrip mismatch")
		}
	}
}
