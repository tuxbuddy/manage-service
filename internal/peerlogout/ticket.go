// Package peerlogout implements the Manage ↔ Ark browser logout handoff.
// Zeus SIDs are client-specific. A ticket identifies a subject, never a
// remote session. The recipient must also see its own browser cookie,
// consume ID once, and only revoke matching OIDC sessions older than Issued.
package peerlogout

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

const Lifetime = 2 * time.Minute
const Path = "/api/v1/auth/oidc/logout/peer"

var ErrInvalid = errors.New("invalid or expired peer logout")

type Ticket struct {
	SubjectHash string    `json:"subject"`
	Issued      time.Time `json:"issued"`
	ID          string    `json:"-"`
}

func Digest(value string) string {
	h := sha256.Sum256([]byte(value))
	return hex.EncodeToString(h[:])
}
func envelope(key, issuer, destination string) (cipher.AEAD, []byte, error) {
	if len(key) < 32 || issuer == "" || (destination != "manage" && destination != "ark") {
		return nil, nil, ErrInvalid
	}
	sum := sha256.Sum256([]byte("tuxbuddy/peer-logout/v1\x00" + key))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCMWithRandomNonce(block)
	return gcm, []byte(destination + "\x00" + issuer), err
}
func Seal(key, issuer, destination, subjectHash string, now time.Time) (string, error) {
	gcm, aad, err := envelope(key, issuer, destination)
	if err != nil || len(subjectHash) != 64 {
		return "", ErrInvalid
	}
	data, err := json.Marshal(Ticket{SubjectHash: subjectHash, Issued: now.UTC()})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(gcm.Seal(nil, nil, data, aad)), nil
}
func Open(key, issuer, destination, raw string, now time.Time) (Ticket, error) {
	var t Ticket
	if len(raw) > 512 {
		return t, ErrInvalid
	}
	gcm, aad, err := envelope(key, issuer, destination)
	if err != nil {
		return t, ErrInvalid
	}
	buf, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil || base64.RawURLEncoding.EncodeToString(buf) != raw {
		return t, ErrInvalid
	}
	data, err := gcm.Open(nil, nil, buf, aad)
	if err != nil || json.Unmarshal(data, &t) != nil || len(t.SubjectHash) != 64 || t.Issued.After(now.Add(5*time.Second)) || !t.Issued.Add(Lifetime).After(now) {
		return Ticket{}, ErrInvalid
	}
	t.ID = "peer:" + Digest(raw)
	return t, nil
}
