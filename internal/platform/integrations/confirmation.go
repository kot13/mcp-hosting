package integrations

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrConfirmationInvalid = errors.New("integrations: confirmation is invalid")

type integrationConfirmationPayload struct {
	Version     string `json:"v"`
	Kind        string `json:"k"`
	PrincipalID string `json:"p"`
	SiteID      string `json:"s"`
	TargetID    string `json:"t"`
	Binding     string `json:"b"`
	ExpiresUnix int64  `json:"e"`
}

func (s *Service) integrationConfirmationMAC(payload string) []byte {
	mac := hmac.New(sha256.New, s.cfg.ConfirmationKey)
	mac.Write([]byte("mcp-integration|" + payload))
	return mac.Sum(nil)
}

func (s *Service) issueIntegrationConfirmation(principalID, siteID, kind, targetID, binding string) (string, time.Time, error) {
	if len(s.cfg.ConfirmationKey) < 32 {
		return "", time.Time{}, errors.New("integrations: confirmation key is unavailable")
	}
	expires := s.cfg.Now().UTC().Add(s.cfg.ConfirmationTTL)
	payload := integrationConfirmationPayload{
		Version: "v1", Kind: kind, PrincipalID: principalID, SiteID: siteID,
		TargetID: targetID, Binding: binding, ExpiresUnix: expires.Unix(),
	}
	encoded, _ := json.Marshal(payload)
	body := base64.RawURLEncoding.EncodeToString(encoded)
	return body + "." + base64.RawURLEncoding.EncodeToString(s.integrationConfirmationMAC(body)), expires, nil
}

func (s *Service) verifyIntegrationConfirmation(token, principalID, siteID, kind, targetID, binding string) error {
	if len(s.cfg.ConfirmationKey) < 32 {
		return ErrConfirmationInvalid
	}
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return fmt.Errorf("%w: confirmation token is malformed", ErrConfirmationInvalid)
	}
	actual, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !hmac.Equal(s.integrationConfirmationMAC(parts[0]), actual) {
		return fmt.Errorf("%w: confirmation token signature is invalid", ErrConfirmationInvalid)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return fmt.Errorf("%w: confirmation token is malformed", ErrConfirmationInvalid)
	}
	var payload integrationConfirmationPayload
	if err := json.Unmarshal(decoded, &payload); err != nil {
		return fmt.Errorf("%w: confirmation token is malformed", ErrConfirmationInvalid)
	}
	if payload.Version != "v1" || s.cfg.Now().UTC().Unix() > payload.ExpiresUnix {
		return fmt.Errorf("%w: confirmation token has expired; run the check again", ErrConfirmationInvalid)
	}
	switch {
	case payload.Kind != kind:
		return fmt.Errorf("%w: confirmation token was issued for another operation", ErrConfirmationInvalid)
	case payload.PrincipalID != principalID:
		return fmt.Errorf("%w: confirmation token belongs to another principal", ErrConfirmationInvalid)
	case payload.SiteID != siteID:
		return fmt.Errorf("%w: confirmation token belongs to another site", ErrConfirmationInvalid)
	case payload.TargetID != targetID:
		return fmt.Errorf("%w: confirmation token belongs to another target", ErrConfirmationInvalid)
	case payload.Binding != binding:
		return fmt.Errorf("%w: the target changed; run the check again", ErrConfirmationInvalid)
	}
	return nil
}

// IssueProbeConfirmation binds a confirmed probe to the configuration shown.
func (s *Service) IssueProbeConfirmation(principalID, siteID string, entry Entry) (string, time.Time, error) {
	_, fingerprint := entry.Snapshot()
	return s.issueIntegrationConfirmation(principalID, siteID, "test", entry.ID, fingerprint)
}

func (s *Service) VerifyProbeConfirmation(token, principalID, siteID string, entry Entry) error {
	_, fingerprint := entry.Snapshot()
	return s.verifyIntegrationConfirmation(token, principalID, siteID, "test", entry.ID, fingerprint)
}
