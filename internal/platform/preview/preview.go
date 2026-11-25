// Package preview issues and verifies signed preview URLs (ADR-0014).
package preview

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ErrInvalidToken is returned for malformed, forged or expired preview tokens.
// Callers must not distinguish the reason in responses.
var ErrInvalidToken = errors.New("preview: invalid token")

// Token is a verified preview capability.
type Token struct {
	SiteID       string
	DeploymentID string
	ExpiresAt    time.Time
}

// Signer signs and verifies preview capabilities with an installation key.
type Signer struct {
	key []byte
	now func() time.Time
}

// NewSigner creates a signer. The key must be at least 32 bytes.
func NewSigner(key []byte, now func() time.Time) (*Signer, error) {
	if len(key) < 32 {
		return nil, errors.New("preview: signing key must be at least 32 bytes")
	}
	if now == nil {
		now = time.Now
	}
	copied := make([]byte, len(key))
	copy(copied, key)
	return &Signer{key: copied, now: now}, nil
}

// Issue creates a capability for a site and deployment.
func (s *Signer) Issue(siteID, deploymentID string, ttl time.Duration) (string, time.Time, error) {
	if siteID == "" || deploymentID == "" || ttl <= 0 {
		return "", time.Time{}, errors.New("preview: invalid issue parameters")
	}
	expires := s.now().UTC().Add(ttl).Truncate(time.Second)
	payload := fmt.Sprintf("v1|%s|%s|%d", siteID, deploymentID, expires.Unix())
	encodedPayload := base64.RawURLEncoding.EncodeToString([]byte(payload))
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(payload))
	signature := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encodedPayload + "." + signature, expires, nil
}

// Verify parses and authenticates a capability, enforcing its expiry.
func (s *Signer) Verify(token string) (Token, error) {
	encodedPayload, encodedSignature, ok := strings.Cut(token, ".")
	if !ok || encodedPayload == "" || encodedSignature == "" || len(token) > 512 {
		return Token{}, ErrInvalidToken
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(encodedPayload)
	if err != nil {
		return Token{}, ErrInvalidToken
	}
	signature, err := base64.RawURLEncoding.DecodeString(encodedSignature)
	if err != nil {
		return Token{}, ErrInvalidToken
	}
	mac := hmac.New(sha256.New, s.key)
	mac.Write(payloadBytes)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return Token{}, ErrInvalidToken
	}

	parts := strings.Split(string(payloadBytes), "|")
	if len(parts) != 4 || parts[0] != "v1" || parts[1] == "" || parts[2] == "" {
		return Token{}, ErrInvalidToken
	}
	expiresUnix, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil {
		return Token{}, ErrInvalidToken
	}
	expires := time.Unix(expiresUnix, 0).UTC()
	if !expires.After(s.now().UTC()) {
		return Token{}, ErrInvalidToken
	}
	return Token{SiteID: parts[1], DeploymentID: parts[2], ExpiresAt: expires}, nil
}
