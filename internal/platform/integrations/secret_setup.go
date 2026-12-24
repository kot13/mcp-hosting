package integrations

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode"

	"mcp-hosting/internal/platform/ids"
	"mcp-hosting/internal/security"
)

const (
	SecretSetupTTL      = 10 * time.Minute
	MaxSecretBytes      = 4096
	MaxSecretsPerSite   = 128
	maxSecretSetups     = 4096
	maxSetupsPerAccount = 128
)

var (
	ErrSecretSetupNotFound = errors.New("integrations: secret setup not found")
	ErrSecretSetupConflict = errors.New("integrations: secret setup is completed, reserved or incompatible")
	ErrSecretSetupLimit    = errors.New("integrations: secret setup limit reached")
	ErrInvalidSecretInput  = errors.New("integrations: invalid secret input")
)

type SecretSetupRequest struct {
	ID         string
	SiteID     string
	Name       string
	Kind       string
	ExpiresAt  time.Time
	Configured bool

	accountID string
	userID    string
	grantID   string
}

func (r SecretSetupRequest) Reference() string { return SecretPrefix + r.Name }

func (r SecretSetupRequest) Status() string {
	if r.Configured {
		return "configured"
	}
	return "pending"
}

// SecretSetup owns the expiring portal requests and resolves site-scoped
// integration secrets. Only the encrypted value survives a process restart.
type SecretSetup struct {
	db       *sql.DB
	cipher   cipher.AEAD
	operator *FileSecretStore
	now      func() time.Time

	mu       sync.Mutex
	requests map[string]SecretSetupRequest
}

func NewSecretSetup(db *sql.DB, key []byte, operator *FileSecretStore, now func() time.Time) (*SecretSetup, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &SecretSetup{db: db, cipher: aead, operator: operator, now: now, requests: make(map[string]SecretSetupRequest)}, nil
}

func (s *SecretSetup) Prepare(ctx context.Context, actor security.Principal, siteID, name, kind string) (SecretSetupRequest, error) {
	if err := requireSecretSetupActor(actor, siteID); err != nil {
		return SecretSetupRequest{}, err
	}
	if !secretSitePattern.MatchString(siteID) || !secretNameReg.MatchString(name) || (kind != TypeTelegram && kind != TypeWebhook) {
		return SecretSetupRequest{}, ErrInvalidSecretInput
	}

	request := SecretSetupRequest{
		SiteID: siteID, Name: name, Kind: kind,
		accountID: actor.AccountID, userID: actor.UserID, grantID: actor.GrantID,
	}
	if _, err := s.siteName(ctx, request); err != nil {
		return SecretSetupRequest{}, err
	}
	if err := s.checkOperatorBinding(ctx, request); err != nil {
		return SecretSetupRequest{}, err
	}
	var existingKind string
	err := s.db.QueryRowContext(ctx, `SELECT kind FROM integration_secrets WHERE site_id = ? AND name = ?`, siteID, name).Scan(&existingKind)
	switch {
	case err == nil && existingKind != kind:
		return SecretSetupRequest{}, ErrSecretSetupConflict
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return SecretSetupRequest{}, err
	}

	request.ID, err = ids.New("iss")
	if err != nil {
		return SecretSetupRequest{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	accountRequests := 0
	for id, previous := range s.requests {
		if !previous.ExpiresAt.After(now) ||
			(previous.SiteID == siteID && previous.Name == name && !previous.Configured) {
			delete(s.requests, id)
			continue
		}
		if previous.accountID == actor.AccountID {
			accountRequests++
		}
	}
	if len(s.requests) >= maxSecretSetups || accountRequests >= maxSetupsPerAccount {
		return SecretSetupRequest{}, ErrSecretSetupLimit
	}
	request.ExpiresAt = now.Add(SecretSetupTTL)
	s.requests[request.ID] = request
	return request, nil
}

func (s *SecretSetup) Status(ctx context.Context, actor security.Principal, siteID, id string) (SecretSetupRequest, error) {
	if err := requireSecretSetupActor(actor, siteID); err != nil {
		return SecretSetupRequest{}, err
	}
	request, _, err := s.PortalRequest(ctx, actor.UserID, id)
	if err != nil {
		return SecretSetupRequest{}, err
	}
	if request.SiteID != siteID || request.accountID != actor.AccountID || request.grantID != actor.GrantID {
		return SecretSetupRequest{}, ErrSecretSetupNotFound
	}
	return request, nil
}

// PortalRequest is visible only to the browser user who initiated the request
// and still holds permission in the same account and grant.
func (s *SecretSetup) PortalRequest(ctx context.Context, userID, id string) (SecretSetupRequest, string, error) {
	s.mu.Lock()
	request, err := s.request(id, userID)
	s.mu.Unlock()
	if err != nil {
		return SecretSetupRequest{}, "", err
	}
	name, err := s.siteName(ctx, request)
	return request, name, err
}

func (s *SecretSetup) Complete(ctx context.Context, userID, id, value string) (SecretSetupRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	request, err := s.request(id, userID)
	if err != nil {
		return SecretSetupRequest{}, err
	}
	if request.Configured {
		return SecretSetupRequest{}, ErrSecretSetupConflict
	}
	if len(value) == 0 || len(value) > MaxSecretBytes || strings.TrimSpace(value) != value ||
		strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return SecretSetupRequest{}, ErrInvalidSecretInput
	}
	if err := s.checkOperatorBinding(ctx, request); err != nil {
		return SecretSetupRequest{}, err
	}
	ciphertext := s.cipher.Seal(nil, nil, []byte(value), secretBinding(request.SiteID, request.Name, request.Kind))
	// The guarded upsert rechecks ownership, membership and consent within
	// the write, so authorization changes cannot race the portal submission.
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO integration_secrets (site_id, name, kind, ciphertext)
		SELECT site.id, ?, ?, ? `+secretSetupSite+`
		AND ((SELECT COUNT(*) FROM integration_secrets WHERE site_id = site.id) < ?
		  OR EXISTS (SELECT 1 FROM integration_secrets WHERE site_id = site.id AND name = ?))
		ON CONFLICT (site_id, name) DO UPDATE SET ciphertext = excluded.ciphertext
		WHERE integration_secrets.kind = excluded.kind`,
		request.Name, request.Kind, ciphertext,
		request.grantID, request.userID, request.SiteID, request.accountID, security.ScopeIntegrationSecretsWrite,
		MaxSecretsPerSite, request.Name)
	if err != nil {
		return SecretSetupRequest{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return SecretSetupRequest{}, err
	}
	if affected != 1 {
		if _, err := s.siteName(ctx, request); err != nil {
			return SecretSetupRequest{}, err
		}
		return SecretSetupRequest{}, ErrSecretSetupConflict
	}
	request.Configured = true
	s.requests[id] = request
	return request, nil
}

func (s *SecretSetup) request(id, userID string) (SecretSetupRequest, error) {
	request, ok := s.requests[id]
	if !ok || request.userID != userID || !request.ExpiresAt.After(s.now()) {
		return SecretSetupRequest{}, ErrSecretSetupNotFound
	}
	return request, nil
}

func requireSecretSetupActor(actor security.Principal, siteID string) error {
	if actor.GrantID == "" || actor.UserID == "" || actor.Audience != "mcp" {
		return security.ErrForbidden
	}
	if !actor.CanAccessSite(siteID) {
		return ErrSecretSetupNotFound
	}
	return actor.Require(security.ScopeIntegrationSecretsWrite)
}

const secretSetupSite = `
	FROM sites site
	JOIN accounts account ON account.id = site.account_id AND account.status = 'active'
	JOIN oauth_grants grant_row ON grant_row.id = ? AND grant_row.account_id = account.id AND grant_row.revoked_at IS NULL
	JOIN users user ON user.id = grant_row.user_id AND user.status = 'active'
	JOIN memberships membership ON membership.account_id = account.id AND membership.user_id = user.id
	WHERE user.id = ? AND site.id = ? AND account.id = ? AND membership.role IN ('owner', 'admin')
	  AND EXISTS (SELECT 1 FROM json_each(grant_row.scopes) WHERE value = ?)`

func (s *SecretSetup) siteName(ctx context.Context, request SecretSetupRequest) (string, error) {
	var name string
	err := s.db.QueryRowContext(ctx, "SELECT site.name "+secretSetupSite,
		request.grantID, request.userID, request.SiteID, request.accountID, security.ScopeIntegrationSecretsWrite).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrSecretSetupNotFound
	}
	return name, err
}

func (s *SecretSetup) checkOperatorBinding(ctx context.Context, request SecretSetupRequest) error {
	_, err := s.operator.Resolve(ctx, request.SiteID, request.Name, request.Kind)
	if err == nil {
		return ErrSecretSetupConflict
	}
	if errors.Is(err, ErrSecretUnavailable) {
		return nil
	}
	return err
}

func (s *SecretSetup) Resolve(ctx context.Context, siteID, name, kind string) (string, error) {
	value, err := s.operator.Resolve(ctx, siteID, name, kind)
	if !errors.Is(err, ErrSecretUnavailable) {
		return value, err
	}
	var ciphertext []byte
	err = s.db.QueryRowContext(ctx, `SELECT ciphertext FROM integration_secrets WHERE site_id = ? AND name = ? AND kind = ?`,
		siteID, name, kind).Scan(&ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrSecretUnavailable
	}
	if err != nil {
		return "", err
	}
	valueBytes, err := s.cipher.Open(nil, nil, ciphertext, secretBinding(siteID, name, kind))
	if err != nil {
		return "", ErrSecretUnavailable
	}
	return string(valueBytes), nil
}

func secretBinding(siteID, name, kind string) []byte {
	return []byte(siteID + "\x00" + name + "\x00" + kind)
}
