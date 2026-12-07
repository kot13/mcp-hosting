package security

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

// TokenPrefix marks platform credentials so they are recognizable in logs and
// secret scanners.
const TokenPrefix = "mch_"

// tokenBytes is the raw entropy of a credential (256 bits).
const tokenBytes = 32

// HashToken returns the SHA-256 digest of a credential. Only digests are
// persisted, so a database leak does not leak usable credentials.
func HashToken(plaintext string) []byte {
	sum := sha256.Sum256([]byte(plaintext))
	return sum[:]
}

// GenerateToken creates a new credential and returns the plaintext (shown to the
// caller exactly once), its digest and a short prefix for display.
func GenerateToken() (plaintext string, hash []byte, prefix string, err error) {
	buf := make([]byte, tokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", nil, "", fmt.Errorf("security: generate token: %w", err)
	}
	plaintext = TokenPrefix + base64.RawURLEncoding.EncodeToString(buf)
	return plaintext, HashToken(plaintext), displayPrefix(plaintext), nil
}

func displayPrefix(plaintext string) string {
	const prefixLen = len(TokenPrefix) + 8
	if len(plaintext) <= prefixLen {
		return plaintext
	}
	return plaintext[:prefixLen]
}

// Credential is the persisted authentication record returned by a
// CredentialStore.
type Credential struct {
	TokenID     string
	PrincipalID string
	UserID      string
	AccountID   string
	AccountKind string
	SiteID      string
	Scopes      []string
	Kind        string
	Audience    string
	Role        Role
	ExpiresAt   time.Time
	RevokedAt   time.Time
}

// ErrCredentialNotFound is returned by CredentialStore when no token matches.
var ErrCredentialNotFound = errors.New("security: credential not found")

// CredentialStore looks up a credential by its SHA-256 digest.
type CredentialStore interface {
	LookupCredential(ctx context.Context, tokenHash []byte) (Credential, error)
}

// OAuthIntrospector resolves OAuth access tokens issued by the embedded
// authorization server. It is optional so that offline CLI mode keeps working
// without the HTTP layer.
type OAuthIntrospector interface {
	Introspect(ctx context.Context, token string) (Principal, error)
}

// Authenticator validates bearer credentials. It is transport independent: HTTP,
// CLI and (later) MCP adapters call the same implementation.
type Authenticator struct {
	store CredentialStore
	oauth OAuthIntrospector
	now   func() time.Time
}

// WithOAuth attaches the OAuth introspection path used for MCP access tokens.
func (a *Authenticator) WithOAuth(introspector OAuthIntrospector) *Authenticator {
	a.oauth = introspector
	return a
}

// NewAuthenticator creates an authenticator. now may be nil (time.Now).
func NewAuthenticator(store CredentialStore, now func() time.Time) *Authenticator {
	if now == nil {
		now = time.Now
	}
	return &Authenticator{store: store, now: now}
}

// Authenticate parses an Authorization header value and resolves the principal.
// All credential failures collapse into ErrUnauthenticated so callers cannot
// distinguish "unknown", "revoked" and "expired" tokens.
func (a *Authenticator) Authenticate(ctx context.Context, authorization string) (Principal, error) {
	scheme, token, ok := strings.Cut(strings.TrimSpace(authorization), " ")
	if !ok || !strings.EqualFold(scheme, "bearer") {
		return Principal{}, ErrUnauthenticated
	}
	token = strings.TrimSpace(token)
	if token == "" || len(token) > 512 || !strings.HasPrefix(token, TokenPrefix) {
		return Principal{}, ErrUnauthenticated
	}

	cred, err := a.store.LookupCredential(ctx, HashToken(token))
	if err != nil {
		if errors.Is(err, ErrCredentialNotFound) {
			// OAuth access tokens are opaque and live in a separate store; a
			// management credential lookup miss is not conclusive.
			if a.oauth != nil && strings.HasPrefix(token, "mch_o_") {
				return a.oauth.Introspect(ctx, token)
			}
			return Principal{}, ErrUnauthenticated
		}
		return Principal{}, fmt.Errorf("security: credential lookup: %w", err)
	}

	now := a.now()
	if !cred.RevokedAt.IsZero() || (!cred.ExpiresAt.IsZero() && !cred.ExpiresAt.After(now)) {
		return Principal{}, ErrUnauthenticated
	}

	scopes, err := ParseScopeList(cred.Scopes)
	if err != nil {
		// A persisted unknown scope means the row predates this binary or was
		// tampered with; fail closed without revealing details.
		return Principal{}, ErrUnauthenticated
	}

	kind := cred.Kind
	if kind == "" {
		kind = "service"
	}
	audience := cred.Audience
	if audience == "" {
		audience = "management"
	}
	if err := ValidateCollectionToken(kind, cred.SiteID, scopes); err != nil {
		return Principal{}, ErrUnauthenticated
	}
	return Principal{
		ID:          cred.PrincipalID,
		UserID:      cred.UserID,
		Role:        cred.Role,
		Kind:        kind,
		Audience:    audience,
		AccountID:   cred.AccountID,
		AccountKind: cred.AccountKind,
		Scopes:      scopes,
		SiteID:      cred.SiteID,
	}, nil
}
