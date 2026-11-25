package tests

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"mcp-hosting/internal/platform/account"
	"mcp-hosting/internal/security"
)

// A001-02: Bootstrap выдаёт credential один раз; повтор не сбрасывает
// настройки. Отозванный и просроченный токены недействительны.
func TestA001_02_BootstrapAndCredentialLifecycle(t *testing.T) {
	h := newHarness(t)
	adminToken := h.bootstrapAdmin()

	if !strings.HasPrefix(adminToken, "mch_") {
		t.Fatalf("bootstrap token has unexpected format: %q", adminToken)
	}
	if len(adminToken) < 40 {
		t.Fatalf("bootstrap token looks too short: %d chars", len(adminToken))
	}

	list := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(adminToken))
	if list.Status != http.StatusOK {
		t.Fatalf("admin token rejected: status=%d body=%s", list.Status, list)
	}

	// Repeated bootstrap must not create a second administrator or reset
	// anything: the existing credential keeps working.
	if _, err := h.app.Accounts.Bootstrap(context.Background(), "another-admin"); !errors.Is(err, account.ErrAlreadyBootstrapped) {
		t.Fatalf("expected ErrAlreadyBootstrapped, got %v", err)
	}
	h.execSQL("SELECT 1")
	if got := h.queryInt("SELECT COUNT(*) FROM accounts WHERE kind = 'installation_admin'"); got != 1 {
		t.Fatalf("installation admins = %d, want 1", got)
	}
	list = h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(adminToken))
	if list.Status != http.StatusOK {
		t.Fatalf("admin token stopped working after repeated bootstrap: %s", list)
	}

	// The plaintext credential is never stored or returned again: listing
	// credentials exposes only a prefix.
	tokens, err := h.app.Accounts.Tokens(context.Background(), security.OperatorPrincipal(), h.adminAccountID())
	if err != nil {
		t.Fatalf("list tokens: %v", err)
	}
	if len(tokens) != 1 {
		t.Fatalf("tokens = %d, want 1", len(tokens))
	}
	if !strings.HasPrefix(adminToken, tokens[0].Prefix) {
		t.Fatal("stored prefix does not match the issued token")
	}
	for _, token := range tokens {
		if token.Prefix == adminToken {
			t.Fatal("plaintext token was persisted")
		}
	}

	owner := h.newOwner("Bike Store")
	ownerToken := h.issueToken(owner, "sites:read", "sites:write")

	// A credential cannot gain admin rights.
	if _, err := h.app.Accounts.IssueToken(context.Background(), security.OperatorPrincipal(), account.IssueTokenInput{
		AccountID: owner,
		Scopes:    []string{"admin"},
	}); !errors.Is(err, security.ErrForbidden) {
		t.Fatalf("owner must not receive the admin scope: %v", err)
	}

	// Revoked credential is invalid immediately.
	if err := h.app.Accounts.RevokeToken(context.Background(), security.OperatorPrincipal(), ownerToken.TokenID, "test"); err != nil {
		t.Fatalf("revoke token: %v", err)
	}
	revoked := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(ownerToken.Token))
	if revoked.Status != http.StatusUnauthorized || revoked.errorCode() != "unauthorized" {
		t.Fatalf("revoked token must be 401 unauthorized: status=%d body=%s", revoked.Status, revoked)
	}

	// Expired credential is invalid.
	expiring := h.issueTTLToken(owner, 30*time.Millisecond, "sites:read")
	time.Sleep(80 * time.Millisecond)
	expired := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(expiring.Token))
	if expired.Status != http.StatusUnauthorized {
		t.Fatalf("expired token must be 401: status=%d body=%s", expired.Status, expired)
	}

	// Missing, malformed and unknown credentials are all 401 without detail.
	for name, option := range map[string]requestOption{
		"missing":   func(*http.Request) {},
		"malformed": withRawAuthorization("Basic abc"),
		"garbage":   withToken("mch_not-a-real-token"),
		"empty":     withRawAuthorization("Bearer "),
	} {
		t.Run(name, func(t *testing.T) {
			response := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, option)
			if response.Status != http.StatusUnauthorized {
				t.Fatalf("status=%d body=%s", response.Status, response)
			}
			if strings.Contains(response.String(), "mch_") {
				t.Fatalf("error response echoed a credential: %s", response)
			}
		})
	}

	// A valid owner credential still works.
	fresh := h.issueToken(owner, "sites:read")
	ok := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(fresh.Token))
	if ok.Status != http.StatusOK {
		t.Fatalf("valid owner token rejected: status=%d body=%s", ok.Status, ok)
	}
}
