package tuxbuddy

import (
	"context"
	"io"
	"os"
	"strings"
)

// APIKeySource is called on each request, including a retry. It must be safe
// for concurrent calls. Use APIKeyFile to follow mounted Secret rotations.
type APIKeySource func(context.Context) (string, error)

// APIKeyFile reopens a small, single-key file on every call. Projected
// Kubernetes Secret volumes update their symlinks on rotation.
func APIKeyFile(path string) APIKeySource {
	return func(ctx context.Context) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		f, err := os.Open(path)
		if err != nil {
			return "", ErrCredential
		}
		defer func() { _ = f.Close() }()
		b, err := io.ReadAll(io.LimitReader(f, 257))
		if err != nil || len(b) > 256 {
			return "", ErrCredential
		}
		return strings.TrimSpace(string(b)), nil
	}
}

// StaticAPIKey validates the Manage service-account key shape at startup.
// Use a rotating source when the key can change during the process lifetime.
func StaticAPIKey(key string) (APIKeySource, error) {
	if !validKey(key) {
		return nil, ErrCredential
	}
	return func(context.Context) (string, error) { return key, nil }, nil
}

func keyCharacter(ch rune) bool {
	return ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '_'
}

func validKey(key string) bool {
	if len(key) != 47 || !strings.HasPrefix(key, "msk_") {
		return false
	}
	for _, ch := range key[4:] {
		if !keyCharacter(ch) {
			return false
		}
	}
	return true
}

// Load validates the current key and suppresses potentially sensitive errors.
func (s APIKeySource) Load(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s == nil {
		return "", ErrCredential
	}
	key, err := s(ctx)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil || !validKey(key) {
		return "", ErrCredential
	}
	return key, nil
}
