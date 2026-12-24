// Package security contains credential generation, scope checks and the
// transport-independent authorization primitives of the platform.
package security

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Scope is a permission granted to a token. Authorization is scope based:
// a token can never do more than its scopes allow, and the installation-admin
// scope is only issuable to principals of the installation admin account
// (ADR-0003).
type Scope string

const (
	// ScopeAdmin grants installation-admin capabilities. It is never granted
	// to owner accounts.
	ScopeAdmin Scope = "admin"
	// ScopeSitesRead allows reading sites of the principal's account.
	ScopeSitesRead Scope = "sites:read"
	// ScopeSitesWrite allows creating and updating sites of the principal's account.
	ScopeSitesWrite Scope = "sites:write"
	// ScopeCollectionsRead allows reading records through the management REST API.
	ScopeCollectionsRead Scope = "collections:read"
	// ScopeCollectionsWrite allows batch upsert through the management REST API.
	ScopeCollectionsWrite Scope = "collections:write"
	// Commerce management scopes are intentionally separate from site and
	// collection access: an integration allowed to read a catalog must not
	// thereby read orders or customer data.
	ScopeCommerceOrdersRead  Scope = "commerce:orders:read"
	ScopeCommerceOrdersWrite Scope = "commerce:orders:write"
	ScopeCommercePIIRead     Scope = "commerce:pii:read"
	ScopeCommercePIIErase    Scope = "commerce:pii:erase"
	// Integration management has its own read/write scopes: an order reader
	// must not automatically see recipients or retry external delivery.
	ScopeIntegrationsRead        Scope = "integrations:read"
	ScopeIntegrationsWrite       Scope = "integrations:write"
	ScopeIntegrationSecretsWrite Scope = "integrations:secrets:write"
	// ScopeTokensWrite allows issuing and revoking credentials (admin only).
	ScopeTokensWrite Scope = "tokens:write"
	// ScopeAccountsWrite allows creating accounts (admin only).
	ScopeAccountsWrite Scope = "accounts:write"
)

// AllScopes lists every scope known to this version. Unknown scopes are rejected
// at token creation and at authentication time.
var AllScopes = []Scope{
	ScopeAdmin,
	ScopeSitesRead,
	ScopeSitesWrite,
	ScopeCollectionsRead,
	ScopeCollectionsWrite,
	ScopeCommerceOrdersRead,
	ScopeCommerceOrdersWrite,
	ScopeCommercePIIRead,
	ScopeCommercePIIErase,
	ScopeIntegrationsRead,
	ScopeIntegrationsWrite,
	ScopeIntegrationSecretsWrite,
	ScopeTokensWrite,
	ScopeAccountsWrite,
}

// ParseScope parses an exact scope name.
func ParseScope(s string) (Scope, error) {
	for _, known := range AllScopes {
		if string(known) == s {
			return known, nil
		}
	}
	return "", fmt.Errorf("security: unknown scope %q", s)
}

// ScopeSet is a set of granted scopes. The zero value is an empty, usable set.
type ScopeSet map[Scope]struct{}

// NewScopeSet builds a set from already validated scopes.
func NewScopeSet(scopes ...Scope) ScopeSet {
	set := make(ScopeSet, len(scopes))
	for _, s := range scopes {
		set[s] = struct{}{}
	}
	return set
}

// ParseScopeList validates and converts a persisted scope list.
func ParseScopeList(list []string) (ScopeSet, error) {
	set := make(ScopeSet, len(list))
	for _, raw := range list {
		s, err := ParseScope(raw)
		if err != nil {
			return nil, err
		}
		set[s] = struct{}{}
	}
	return set, nil
}

// Granted reports whether the scope was granted explicitly (ignoring admin
// implication). Used to prevent issuing the admin scope to non-admin accounts.
func (s ScopeSet) Granted(scope Scope) bool {
	if s == nil {
		return false
	}
	_, ok := s[scope]
	return ok
}

// Has reports whether the scope is effective: either granted directly or
// implied by the admin scope.
func (s ScopeSet) Has(scope Scope) bool {
	if s.Granted(ScopeAdmin) {
		return true
	}
	return s.Granted(scope)
}

// Strings returns the scopes in stable order.
func (s ScopeSet) Strings() []string {
	if len(s) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(s))
	for scope := range s {
		out = append(out, string(scope))
	}
	sort.Strings(out)
	return out
}

// ErrForbidden means the principal lacks the required scope or role.
var ErrForbidden = errors.New("security: forbidden")

// ErrUnauthenticated is returned for a missing, malformed, unknown, expired or
// revoked credential. Callers must not distinguish these cases in responses.
var ErrUnauthenticated = errors.New("security: unauthenticated")

// Principal is an authenticated identity.
type Principal struct {
	// ID is the principal identifier (user or account principal).
	ID string
	// UserID is the authenticated platform user, empty for account principals.
	UserID string
	// Role is the membership role inside AccountID.
	Role Role
	// Kind is "user", "service" or "account".
	Kind string
	// Audience restricts the credential to a resource ("management" or "mcp").
	Audience string
	// GrantID links an OAuth credential to its user consent grant.
	GrantID string
	// AccountID is the tenant the principal belongs to.
	AccountID string
	// AccountKind is one of model.KindInstallationAdmin or model.KindOwner.
	AccountKind string
	// Scopes is the effective set of scopes of the presented token.
	Scopes ScopeSet
	// SiteID limits the credential to a single site when non-empty.
	SiteID string
}

// Role is a membership role inside an account.
type Role string

// Roles, ordered from least to most privileged.
const (
	RoleNone   Role = ""
	RoleViewer Role = "viewer"
	RoleMember Role = "member"
	RoleAdmin  Role = "admin"
	RoleOwner  Role = "owner"
)

// ParseRole validates a stored role.
func ParseRole(value string) (Role, bool) {
	switch Role(value) {
	case RoleViewer, RoleMember, RoleAdmin, RoleOwner:
		return Role(value), true
	default:
		return RoleNone, false
	}
}

// Rank orders roles for comparisons; unknown roles rank below viewer.
func (r Role) Rank() int {
	switch r {
	case RoleViewer:
		return 1
	case RoleMember:
		return 2
	case RoleAdmin:
		return 3
	case RoleOwner:
		return 4
	default:
		return 0
	}
}

// Allows maps scopes to the minimum role required in the active account.
func (r Role) Allows(scope Scope) bool {
	required := RoleViewer
	switch scope {
	case ScopeSitesRead, ScopeCollectionsRead, ScopeCommerceOrdersRead, ScopeCommercePIIRead, ScopeIntegrationsRead:
		required = RoleViewer
	case ScopeSitesWrite, ScopeCollectionsWrite, ScopeCommerceOrdersWrite, ScopeIntegrationsWrite:
		required = RoleMember
	case ScopeCommercePIIErase:
		required = RoleAdmin
	case ScopeTokensWrite, ScopeAccountsWrite, ScopeIntegrationSecretsWrite:
		required = RoleAdmin
	case ScopeAdmin:
		required = RoleOwner
	default:
		required = RoleOwner
	}
	return r.Rank() >= required.Rank()
}

// IsInstallationAdmin reports whether the principal belongs to the installation
// admin account. Admin operations are separate from ordinary owner operations.
func (p Principal) IsInstallationAdmin() bool {
	return p.AccountKind == "installation_admin"
}

// Can reports whether the principal holds an effective scope and its role in
// the active account permits that scope. Deny by default: an empty role never
// grants anything.
func (p Principal) Can(scope Scope) bool {
	if !p.Scopes.Has(scope) {
		return false
	}
	if p.IsOperator() || p.Kind == "operator" {
		return true
	}
	role := p.Role
	if role == RoleNone && p.UserID == "" {
		// Legacy account principals predate memberships: they own their account.
		role = RoleOwner
	}
	return role.Allows(scope)
}

// Require returns ErrForbidden unless the principal holds the scope and role.
func (p Principal) Require(scope Scope) error {
	if !p.Can(scope) {
		return ErrForbidden
	}
	return nil
}

// RequireRole returns ErrForbidden when the membership role is below minimum.
func (p Principal) RequireRole(minimum Role) error {
	if p.IsOperator() {
		return nil
	}
	role := p.Role
	if role == RoleNone && p.UserID == "" {
		role = RoleOwner
	}
	if role.Rank() < minimum.Rank() {
		return ErrForbidden
	}
	return nil
}

// CanAccessSite enforces per-site credential scoping. Tenant ownership is
// checked separately by the domain services.
func (p Principal) CanAccessSite(siteID string) bool {
	return p.SiteID == "" || p.SiteID == siteID
}

// IsOperator reports whether this is the local operator principal used by the
// offline CLI (ADR-0007). It is never produced by token authentication.
func (p Principal) IsOperator() bool {
	return p.ID == operatorPrincipalID
}

const operatorPrincipalID = "local-operator"

// OperatorPrincipal is the local, out-of-band operator identity of the CLI. It
// exists because the CLI already has full access to the data directory
// (ADR-0007); it never leaves the process boundary.
func OperatorPrincipal() Principal {
	return Principal{
		ID:          operatorPrincipalID,
		AccountID:   "",
		AccountKind: "installation_admin",
		Scopes:      NewScopeSet(ScopeAdmin),
	}
}

// ValidateScopesForAccount rejects scope escalation: the admin scope may only be
// granted when the owning account is the installation admin account. Admin-only
// scopes are likewise restricted.
func ValidateScopesForAccount(accountKind string, scopes ScopeSet) error {
	adminScopes := []Scope{ScopeAdmin, ScopeTokensWrite, ScopeAccountsWrite}
	if accountKind == "installation_admin" {
		return nil
	}
	for _, scope := range adminScopes {
		if scopes.Granted(scope) {
			return fmt.Errorf("%w: scope %q requires the installation admin account", ErrForbidden, scope)
		}
	}
	return nil
}

// ValidateCollectionToken requires record-only scopes on a site-bound service token.
func ValidateCollectionToken(kind, siteID string, scopes ScopeSet) error {
	if !scopes.Granted(ScopeCollectionsRead) && !scopes.Granted(ScopeCollectionsWrite) {
		return nil
	}
	if kind != "service" || siteID == "" {
		return fmt.Errorf("%w: collection scopes require a site-bound service token", ErrForbidden)
	}
	for scope := range scopes {
		if scope != ScopeCollectionsRead && scope != ScopeCollectionsWrite {
			return fmt.Errorf("%w: collection scopes cannot be combined with broader scopes", ErrForbidden)
		}
	}
	return nil
}

// ParseScopeArgs parses a comma/space separated scope list from CLI input.
func ParseScopeArgs(raw []string) (ScopeSet, error) {
	var all []string
	for _, chunk := range raw {
		for _, part := range strings.FieldsFunc(chunk, func(r rune) bool {
			return r == ',' || r == ' '
		}) {
			all = append(all, part)
		}
	}
	if len(all) == 0 {
		return nil, errors.New("security: no scopes given")
	}
	return ParseScopeList(all)
}
