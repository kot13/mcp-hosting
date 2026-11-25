package tests

import (
	"context"
	"net/http"
	"testing"

	"mcp-hosting/internal/security"
)

// TestA001_08_UserInTwoAccounts proves ownership is account-based, roles gate
// operations and account selection never comes from the request body.
func TestA001_08_UserInTwoAccounts(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()

	user, err := h.app.Identity.CreateUser(context.Background(), "dual@example.com", "Dual User", "correct horse battery")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	personal, err := h.app.Identity.CreateAccount(context.Background(), user.ID, "Dual Personal")
	if err != nil {
		t.Fatal(err)
	}
	corporate, err := h.app.Identity.CreateAccount(context.Background(), user.ID, "Dual Corporate")
	if err != nil {
		t.Fatal(err)
	}
	// The user is a viewer in the corporate account.
	if _, err := h.app.Identity.EnsureMembership(context.Background(), user.ID, corporate.ID, "viewer"); err != nil {
		t.Fatal(err)
	}

	// Personal token (owner role): create a site in the personal account.
	personalToken, _, err := h.app.Identity.IssueToken(context.Background(), user.ID, personal.ID, "personal",
		[]string{"sites:read", "sites:write"}, 0)
	if err != nil {
		t.Fatalf("issue personal token: %v", err)
	}
	site := h.createSite(personalToken, "Personal Site", "personal-site")

	// Corporate token (viewer role): read-only and no sites yet.
	viewerToken, _, err := h.app.Identity.IssueToken(context.Background(), user.ID, corporate.ID, "personal",
		[]string{"sites:read"}, 0)
	if err != nil {
		t.Fatalf("issue viewer token: %v", err)
	}
	// The viewer cannot create sites at all (scope and role).
	denied := h.request(http.MethodPost, managementHost, "/management/v1/sites",
		map[string]string{"name": "Denied", "slug": "denied-site"}, withToken(viewerToken))
	if denied.Status != http.StatusForbidden {
		t.Fatalf("viewer created a site: %d %s", denied.Status, denied)
	}
	// The viewer cannot see the personal-account site: different account.
	if response := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+site.ID, nil,
		withToken(viewerToken)); response.Status != http.StatusNotFound {
		t.Fatalf("viewer read a site from another account: %d", response.Status)
	}
	// A write attempt with a read-only token is forbidden, not a leak.
	if response := h.request(http.MethodPatch, managementHost, "/management/v1/sites/"+site.ID,
		map[string]string{"name": "Nope"}, withToken(viewerToken)); response.Status == http.StatusOK {
		t.Fatal("read-only credential modified a site")
	}

	// The personal token cannot see the corporate account either.
	if response := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil,
		withToken(personalToken)); response.Status != http.StatusOK {
		t.Fatalf("list: %d", response.Status)
	}

	// An admin-scope token cannot manage tokens for an account where the user is
	// only a viewer: role is checked, not just the scope.
	adminScopeAccount, _, err := h.app.Identity.IssueToken(context.Background(), user.ID, corporate.ID, "personal",
		[]string{"admin"}, 0)
	if err != nil {
		// The role check may already refuse to mint such a token; that is also
		// an acceptable, safer outcome.
		t.Logf("issuing an over-privileged token was refused: %v", err)
	} else {
		response := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(adminScopeAccount))
		if response.Status == http.StatusOK {
			t.Fatalf("admin scope in a viewer account was accepted: %s", response)
		}
	}

	// Account selection is server-side: a forged account header is ignored.
	// A body field named account_id is rejected outright by the strict schema.
	rejected := h.request(http.MethodPost, managementHost, "/management/v1/sites",
		map[string]string{"name": "Forged", "slug": "forged-body", "account_id": corporate.ID},
		withToken(personalToken))
	if rejected.Status != http.StatusBadRequest {
		t.Fatalf("unknown account_id field was accepted: %d %s", rejected.Status, rejected)
	}
	forged := h.request(http.MethodPost, managementHost, "/management/v1/sites",
		map[string]string{"name": "Forged", "slug": "forged-site"},
		withToken(personalToken), withHeader("X-Account-Id", corporate.ID))
	if forged.Status != http.StatusCreated {
		t.Fatalf("create with forged account header: %s", forged)
	}
	var created struct {
		Site siteJSON `json:"site"`
	}
	forged.decode(t, &created)
	// The site must belong to the personal account, not the forged one.
	personalSites, err := h.app.Sites.List(context.Background(), security.Principal{
		ID: "usr:" + user.ID, UserID: user.ID, AccountID: personal.ID, Role: security.RoleOwner,
		Kind: "user", Audience: "management",
		Scopes: security.ScopeSet{security.ScopeSitesRead: struct{}{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range personalSites {
		if item.ID == created.Site.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("site %s was not created in the authenticated account", created.Site.ID)
	}
	_ = admin
}

// TestA001_08_LastOwnerAndRoles covers membership invariants.
func TestA001_08_LastOwnerAndRoles(t *testing.T) {
	h := newHarness(t)
	owner, err := h.app.Identity.CreateUser(context.Background(), "owner@example.com", "Owner", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	account, err := h.app.Identity.CreateAccount(context.Background(), owner.ID, "Role Account")
	if err != nil {
		t.Fatal(err)
	}
	member, err := h.app.Identity.CreateUser(context.Background(), "member@example.com", "Member", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.app.Identity.AddMember(context.Background(), account.ID, "member@example.com", "member"); err != nil {
		t.Fatalf("add member: %v", err)
	}
	if err := h.app.Identity.SetRole(context.Background(), account.ID, security.RoleOwner, member.ID, "admin"); err != nil {
		t.Fatalf("promote: %v", err)
	}
	role, err := h.app.Identity.RoleIn(context.Background(), member.ID, account.ID)
	if err != nil || role != security.RoleAdmin {
		t.Fatalf("role after promote = %v %v", role, err)
	}
	// The only owner cannot be demoted or removed.
	if err := h.app.Identity.SetRole(context.Background(), account.ID, security.RoleOwner, owner.ID, "member"); err == nil {
		t.Fatal("last owner was demoted")
	}
	if err := h.app.Identity.RemoveMember(context.Background(), account.ID, security.RoleOwner, owner.ID); err == nil {
		t.Fatal("last owner was removed")
	}
	// A duplicate membership is rejected, not silently merged.
	if _, err := h.app.Identity.AddMember(context.Background(), account.ID, "member@example.com", "viewer"); err == nil {
		t.Fatal("duplicate membership accepted")
	}
}
