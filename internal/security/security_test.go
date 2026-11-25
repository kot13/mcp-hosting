package security

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestGenerateToken(t *testing.T) {
	seen := make(map[string]struct{}, 100)
	for i := 0; i < 100; i++ {
		plaintext, hash, prefix, err := GenerateToken()
		if err != nil {
			t.Fatalf("GenerateToken: %v", err)
		}
		if !strings.HasPrefix(plaintext, TokenPrefix) {
			t.Fatalf("token %q lacks prefix", plaintext)
		}
		if len(plaintext) < 40 {
			t.Fatalf("token too short: %d chars", len(plaintext))
		}
		if string(hash) != string(HashToken(plaintext)) {
			t.Fatal("returned hash does not match HashToken")
		}
		if !strings.HasPrefix(plaintext, prefix) {
			t.Fatalf("prefix %q is not a prefix of the token", prefix)
		}
		if _, dup := seen[plaintext]; dup {
			t.Fatal("duplicate token generated")
		}
		seen[plaintext] = struct{}{}
	}
}

func TestParseScopeList(t *testing.T) {
	scopes, err := ParseScopeList([]string{"sites:read", "sites:write"})
	if err != nil {
		t.Fatalf("ParseScopeList: %v", err)
	}
	if !scopes.Has(ScopeSitesRead) || !scopes.Has(ScopeSitesWrite) {
		t.Fatal("scopes not parsed")
	}
	if scopes.Has(ScopeAdmin) {
		t.Fatal("admin must not be implied by ordinary scopes")
	}
	if _, err := ParseScopeList([]string{"sites:delete"}); err == nil {
		t.Fatal("unknown scope must be rejected")
	}
	parsed, err := ParseScopeArgs([]string{"sites:read, sites:write"})
	if err != nil || len(parsed) != 2 {
		t.Fatalf("ParseScopeArgs = %v, %v", parsed, err)
	}
	if _, err := ParseScopeArgs([]string{""}); err == nil {
		t.Fatal("empty scope list must be rejected")
	}
}

func TestAdminScopeImpliesPermissions(t *testing.T) {
	set := NewScopeSet(ScopeAdmin)
	for _, scope := range AllScopes {
		if !set.Has(scope) {
			t.Fatalf("admin must imply %q", scope)
		}
	}
	if !set.Granted(ScopeAdmin) {
		t.Fatal("admin must count as explicitly granted")
	}
	if NewScopeSet(ScopeSitesRead).Granted(ScopeAdmin) {
		t.Fatal("sites:read must not grant admin")
	}
}

func TestValidateScopesForAccount(t *testing.T) {
	if err := ValidateScopesForAccount("installation_admin", NewScopeSet(ScopeAdmin)); err != nil {
		t.Fatalf("admin account may hold admin scope: %v", err)
	}
	if err := ValidateScopesForAccount("owner", NewScopeSet(ScopeSitesRead, ScopeSitesWrite)); err != nil {
		t.Fatalf("owner may hold site scopes: %v", err)
	}
	for _, scope := range []Scope{ScopeAdmin, ScopeTokensWrite, ScopeAccountsWrite} {
		err := ValidateScopesForAccount("owner", NewScopeSet(scope))
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("owner must not receive %q: %v", scope, err)
		}
	}
}

func TestPrincipalHelpers(t *testing.T) {
	admin := OperatorPrincipal()
	if !admin.IsInstallationAdmin() || !admin.IsOperator() {
		t.Fatal("operator must be an installation admin")
	}
	if err := admin.Require(ScopeAdmin); err != nil {
		t.Fatal(err)
	}

	owner := Principal{ID: "p", AccountID: "a", AccountKind: "owner", Scopes: NewScopeSet(ScopeSitesRead)}
	if owner.IsInstallationAdmin() {
		t.Fatal("owner must not be an installation admin")
	}
	if err := owner.Require(ScopeSitesWrite); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected forbidden, got %v", err)
	}
	if err := owner.Require(ScopeSitesRead); err != nil {
		t.Fatalf("expected allowed, got %v", err)
	}

	scoped := Principal{SiteID: "site_1"}
	if !scoped.CanAccessSite("site_1") || scoped.CanAccessSite("site_2") {
		t.Fatal("site scoping is not enforced")
	}
	if !(Principal{}).CanAccessSite("any") {
		t.Fatal("unscoped principal must access any site subject to tenant checks")
	}
}

type fakeStore struct {
	credential Credential
	err        error
}

func (f fakeStore) LookupCredential(_ context.Context, _ []byte) (Credential, error) {
	return f.credential, f.err
}

func TestAuthenticator(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	valid := Credential{
		TokenID:     "tok_1",
		PrincipalID: "prn_1",
		AccountID:   "acc_1",
		AccountKind: "owner",
		Scopes:      []string{"sites:read"},
	}

	cases := []struct {
		name   string
		store  fakeStore
		header string
		wantOK bool
	}{
		{name: "valid", store: fakeStore{credential: valid}, header: "Bearer mch_valid", wantOK: true},
		{name: "lowercase scheme", store: fakeStore{credential: valid}, header: "bearer mch_valid", wantOK: true},
		{name: "missing header", store: fakeStore{credential: valid}, header: "", wantOK: false},
		{name: "wrong scheme", store: fakeStore{credential: valid}, header: "Basic mch_valid", wantOK: false},
		{name: "no token", store: fakeStore{credential: valid}, header: "Bearer ", wantOK: false},
		{name: "foreign token format", store: fakeStore{credential: valid}, header: "Bearer not-a-platform-token", wantOK: false},
		{
			name:   "unknown",
			store:  fakeStore{err: ErrCredentialNotFound},
			header: "Bearer mch_unknown",
			wantOK: false,
		},
		{
			name: "revoked",
			store: fakeStore{credential: func() Credential {
				c := valid
				c.RevokedAt = now.Add(-time.Minute)
				return c
			}()},
			header: "Bearer mch_revoked",
			wantOK: false,
		},
		{
			name: "expired",
			store: fakeStore{credential: func() Credential {
				c := valid
				c.ExpiresAt = now.Add(-time.Second)
				return c
			}()},
			header: "Bearer mch_expired",
			wantOK: false,
		},
		{
			name: "expires later",
			store: fakeStore{credential: func() Credential {
				c := valid
				c.ExpiresAt = now.Add(time.Hour)
				return c
			}()},
			header: "Bearer mch_ok",
			wantOK: true,
		},
		{
			name: "unknown persisted scope fails closed",
			store: fakeStore{credential: func() Credential {
				c := valid
				c.Scopes = []string{"sites:delete"}
				return c
			}()},
			header: "Bearer mch_weird",
			wantOK: false,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			authenticator := NewAuthenticator(testCase.store, func() time.Time { return now })
			principal, err := authenticator.Authenticate(context.Background(), testCase.header)
			if testCase.wantOK {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if principal.AccountID != "acc_1" || principal.ID != "prn_1" {
					t.Fatalf("unexpected principal: %+v", principal)
				}
				return
			}
			if !errors.Is(err, ErrUnauthenticated) {
				t.Fatalf("expected ErrUnauthenticated, got %v", err)
			}
		})
	}
}

func TestAuthenticatorPropagatesStorageFailure(t *testing.T) {
	authenticator := NewAuthenticator(fakeStore{err: errors.New("disk failure")}, nil)
	if _, err := authenticator.Authenticate(context.Background(), "Bearer mch_whatever"); err == nil || errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("storage failures must not be reported as authentication failures: %v", err)
	}
}
