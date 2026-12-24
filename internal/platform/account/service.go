// Package account implements account and credential management. It is used by
// the offline CLI and is independent of any transport (constitution §2.IV).
package account

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"mcp-hosting/internal/platform/audit"
	"mcp-hosting/internal/platform/ids"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/security"
)

// Errors returned by the service.
var (
	// ErrAlreadyBootstrapped means an installation admin already exists.
	ErrAlreadyBootstrapped = errors.New("account: installation admin already exists")
	// ErrNameTaken means an account or slug with the name already exists.
	ErrNameTaken = errors.New("account: name already in use")
	// ErrNotFound means the account or site does not exist.
	ErrNotFound = errors.New("account: not found")
	// ErrInvalidName means an account name failed validation.
	ErrInvalidName = errors.New("account: invalid name")
	// ErrInvalidExpiry means the requested credential lifetime is invalid.
	ErrInvalidExpiry = errors.New("account: invalid expiry")
)

// DefaultAdminName is the account name created by bootstrap.
const DefaultAdminName = "installation-admin"

// maxNameLength bounds account names.
const maxNameLength = 120

// Store is the persistence port of account and credential management. The
// SQLite adapter implements it; the service depends only on this interface.
type Store interface {
	Bootstrap(ctx context.Context, account model.Account, principal model.Principal, token model.NewToken, audit model.AuditEvent) (model.Account, model.Principal, error)
	CreateAccountWithPrincipal(ctx context.Context, account model.Account, principal model.Principal, audit model.AuditEvent) (model.Account, model.Principal, error)
	AccountByID(ctx context.Context, id string) (model.Account, error)
	AdminAccount(ctx context.Context) (model.Account, error)
	PrimaryPrincipal(ctx context.Context, accountID string) (model.Principal, error)
	InsertToken(ctx context.Context, token model.NewToken, audit model.AuditEvent) error
	RevokeToken(ctx context.Context, tokenID, note string, audit model.AuditEvent, now time.Time) error
	ListTokens(ctx context.Context, accountID string) ([]model.Token, error)
	GetSite(ctx context.Context, id string) (model.Site, error)
}

// Service manages accounts and credentials.
type Service struct {
	store Store
	now   func() time.Time
}

// NewService creates the service. now may be nil (time.Now).
func NewService(store Store, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{store: store, now: now}
}

// BootstrapResult is returned by Bootstrap. The plaintext credential is present
// exactly once and must be shown to the operator immediately.
type BootstrapResult struct {
	Account   model.Account
	Principal model.Principal
	Token     string
}

// Bootstrap creates the installation admin, its principal and an admin
// credential. A second call returns ErrAlreadyBootstrapped and changes nothing.
func (s *Service) Bootstrap(ctx context.Context, accountName string) (BootstrapResult, error) {
	name := strings.TrimSpace(accountName)
	if name == "" {
		name = DefaultAdminName
	}
	if err := ValidateName(name); err != nil {
		return BootstrapResult{}, err
	}

	now := s.now().UTC()
	accountID, err := ids.New("acc")
	if err != nil {
		return BootstrapResult{}, err
	}
	principalID, err := ids.New("prn")
	if err != nil {
		return BootstrapResult{}, err
	}
	tokenID, err := ids.New("tok")
	if err != nil {
		return BootstrapResult{}, err
	}
	plaintext, hash, prefix, err := security.GenerateToken()
	if err != nil {
		return BootstrapResult{}, err
	}

	account := model.Account{
		ID:        accountID,
		Name:      name,
		Kind:      model.KindInstallationAdmin,
		CreatedAt: now,
		UpdatedAt: now,
	}
	principal := model.Principal{
		ID:        principalID,
		AccountID: accountID,
		Kind:      model.PrincipalKindAccount,
		Name:      name,
		CreatedAt: now,
	}
	newToken := model.NewToken{
		ID:        tokenID,
		SiteID:    "",
		TokenHash: hash,
		Prefix:    prefix,
		Scopes:    []string{string(security.ScopeAdmin)},
		CreatedAt: now,
	}
	// The admin credential never expires: losing it would require file-system
	// level recovery. Rotation is an explicit CLI operation.
	event := audit.OperatorEvent(audit.ActionBootstrap, model.AuditResultSuccess, "cli:bootstrap", "initial installation admin", now)
	event.ActorAccountID = accountID

	created, createdPrincipal, err := s.store.Bootstrap(ctx, account, principal, newToken, event)
	if err != nil {
		if errors.Is(err, model.ErrUniqueViolation) {
			return BootstrapResult{}, ErrAlreadyBootstrapped
		}
		return BootstrapResult{}, err
	}
	return BootstrapResult{Account: created, Principal: createdPrincipal, Token: plaintext}, nil
}

// Create creates an owner account and its primary principal.
func (s *Service) Create(ctx context.Context, actor security.Principal, name string) (model.Account, model.Principal, error) {
	if err := actor.Require(security.ScopeAccountsWrite); err != nil {
		return model.Account{}, model.Principal{}, err
	}
	name = strings.TrimSpace(name)
	if err := ValidateName(name); err != nil {
		return model.Account{}, model.Principal{}, err
	}

	now := s.now().UTC()
	accountID, err := ids.New("acc")
	if err != nil {
		return model.Account{}, model.Principal{}, err
	}
	principalID, err := ids.New("prn")
	if err != nil {
		return model.Account{}, model.Principal{}, err
	}
	account := model.Account{
		ID:        accountID,
		Name:      name,
		Kind:      model.KindOwner,
		CreatedAt: now,
		UpdatedAt: now,
	}
	principal := model.Principal{
		ID:        principalID,
		AccountID: accountID,
		Kind:      model.PrincipalKindAccount,
		Name:      name,
		CreatedAt: now,
	}
	event := audit.OperatorEvent(audit.ActionAccountCreate, model.AuditResultSuccess, "cli:account-create", "", now)
	event.ActorAccountID = accountID

	created, createdPrincipal, err := s.store.CreateAccountWithPrincipal(ctx, account, principal, event)
	if err != nil {
		if errors.Is(err, model.ErrUniqueViolation) {
			return model.Account{}, model.Principal{}, ErrNameTaken
		}
		return model.Account{}, model.Principal{}, err
	}
	return created, createdPrincipal, nil
}

// IssueTokenInput describes a credential to issue.
type IssueTokenInput struct {
	// AccountID owns the principal the credential is issued to.
	AccountID string
	// SiteID optionally restricts the credential to one site.
	SiteID string
	// Scopes are validated against the account kind (no privilege escalation).
	Scopes []string
	// TTL is the credential lifetime; 0 means no expiry.
	TTL time.Duration
	// RequestID correlates the operation with a caller request.
	RequestID string
}

// IssuedToken is returned once; Token is the only copy of the plaintext.
type IssuedToken struct {
	Token     model.Token
	Plaintext string
	Scopes    []string
}

// IssueToken creates a scoped credential for an account principal.
func (s *Service) IssueToken(ctx context.Context, actor security.Principal, in IssueTokenInput) (IssuedToken, error) {
	if err := actor.Require(security.ScopeTokensWrite); err != nil {
		return IssuedToken{}, err
	}
	if strings.TrimSpace(in.AccountID) == "" {
		return IssuedToken{}, ErrNotFound
	}
	if in.TTL < 0 {
		return IssuedToken{}, ErrInvalidExpiry
	}
	scopeSet, err := security.ParseScopeList(in.Scopes)
	if err != nil {
		return IssuedToken{}, err
	}
	if len(scopeSet) == 0 {
		return IssuedToken{}, fmt.Errorf("%w: at least one scope is required", security.ErrForbidden)
	}
	if scopeSet.Granted(security.ScopeIntegrationSecretsWrite) {
		return IssuedToken{}, fmt.Errorf("%w: integrations:secrets:write requires MCP OAuth", security.ErrForbidden)
	}
	if err := security.ValidateCollectionToken("service", strings.TrimSpace(in.SiteID), scopeSet); err != nil {
		return IssuedToken{}, err
	}

	target, err := s.store.AccountByID(ctx, in.AccountID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return IssuedToken{}, ErrNotFound
		}
		return IssuedToken{}, err
	}
	if err := security.ValidateScopesForAccount(target.Kind, scopeSet); err != nil {
		return IssuedToken{}, err
	}

	principal, err := s.store.PrimaryPrincipal(ctx, target.ID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return IssuedToken{}, ErrNotFound
		}
		return IssuedToken{}, err
	}

	if in.SiteID != "" {
		site, err := s.store.GetSite(ctx, in.SiteID)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) {
				return IssuedToken{}, ErrNotFound
			}
			return IssuedToken{}, err
		}
		if site.AccountID != target.ID {
			// Never confirm the existence of another tenant's site.
			return IssuedToken{}, ErrNotFound
		}
	}

	now := s.now().UTC()
	tokenID, err := ids.New("tok")
	if err != nil {
		return IssuedToken{}, err
	}
	plaintext, hash, prefix, err := security.GenerateToken()
	if err != nil {
		return IssuedToken{}, err
	}
	var expiresAt *time.Time
	if in.TTL > 0 {
		expiry := now.Add(in.TTL)
		expiresAt = &expiry
	}

	newToken := model.NewToken{
		ID:          tokenID,
		PrincipalID: principal.ID,
		SiteID:      in.SiteID,
		TokenHash:   hash,
		Prefix:      prefix,
		Scopes:      scopeSet.Strings(),
		CreatedAt:   now,
		ExpiresAt:   expiresAt,
	}
	requestID := in.RequestID
	if requestID == "" {
		requestID = "cli:token-create"
	}
	event := audit.Event(actor, in.SiteID, audit.ActionTokenCreate, model.AuditResultSuccess, requestID, "", now)
	event.ActorAccountID = target.ID
	if err := s.store.InsertToken(ctx, newToken, event); err != nil {
		return IssuedToken{}, err
	}

	return IssuedToken{
		Token: model.Token{
			ID:          tokenID,
			PrincipalID: principal.ID,
			SiteID:      in.SiteID,
			Prefix:      prefix,
			Scopes:      scopeSet.Strings(),
			CreatedAt:   now,
			ExpiresAt:   expiresAt,
		},
		Plaintext: plaintext,
		Scopes:    scopeSet.Strings(),
	}, nil
}

// RevokeToken revokes a credential immediately. Revoking twice is a no-op.
func (s *Service) RevokeToken(ctx context.Context, actor security.Principal, tokenID, note string) error {
	if err := actor.Require(security.ScopeTokensWrite); err != nil {
		return err
	}
	now := s.now().UTC()
	event := audit.Event(actor, "", audit.ActionTokenRevoke, model.AuditResultSuccess, "cli:token-revoke", note, now)
	if err := s.store.RevokeToken(ctx, tokenID, note, event, now); err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return ErrNotFound
		}
		return err
	}
	return nil
}

// Tokens lists credential metadata for an account.
func (s *Service) Tokens(ctx context.Context, actor security.Principal, accountID string) ([]model.Token, error) {
	if err := actor.Require(security.ScopeTokensWrite); err != nil {
		return nil, err
	}
	return s.store.ListTokens(ctx, accountID)
}

// Admin returns the installation admin account or ErrNotFound.
func (s *Service) Admin(ctx context.Context) (model.Account, error) {
	admin, err := s.store.AdminAccount(ctx)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return model.Account{}, ErrNotFound
		}
		return model.Account{}, err
	}
	return admin, nil
}

// ValidateName validates an account name.
func ValidateName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return fmt.Errorf("%w: name must not be empty", ErrInvalidName)
	}
	if utf8.RuneCountInString(trimmed) > maxNameLength {
		return fmt.Errorf("%w: name must be at most %d characters", ErrInvalidName, maxNameLength)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: name must not contain control characters", ErrInvalidName)
		}
	}
	return nil
}
