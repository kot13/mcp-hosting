package tests

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"mcp-hosting/internal/security"
)

// TestReview_RemovedMemberLosesCredentials proves a removed member neither keeps
// a working PAT nor falls back to the owner role.
func TestReview_RemovedMemberLosesCredentials(t *testing.T) {
	h := newHarness(t)
	owner, err := h.app.Identity.CreateUser(context.Background(), "owner2@example.com", "Owner", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	account, err := h.app.Identity.CreateAccount(context.Background(), owner.ID, "Removal Account")
	if err != nil {
		t.Fatal(err)
	}
	user, err := h.app.Identity.CreateUser(context.Background(), "leaver@example.com", "Leaver", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.app.Identity.AddMember(context.Background(), account.ID, "leaver@example.com", "member"); err != nil {
		t.Fatal(err)
	}
	token, _, err := h.app.Identity.IssueToken(context.Background(), user.ID, account.ID, "personal",
		[]string{"sites:read", "sites:write"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The credential works while the membership exists.
	if response := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(token)); response.Status != http.StatusOK {
		t.Fatalf("member token before removal: %d", response.Status)
	}
	if err := h.app.Identity.RemoveMember(context.Background(), account.ID, security.RoleOwner, user.ID); err != nil {
		t.Fatalf("remove member: %v", err)
	}
	// After removal the same token is dead, not silently upgraded to owner.
	if response := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(token)); response.Status != http.StatusUnauthorized {
		t.Fatalf("removed member token still works: %d %s", response.Status, response)
	}
	if _, err := h.app.Identity.RoleIn(context.Background(), user.ID, account.ID); err == nil {
		t.Fatal("membership still exists")
	}
}

// TestReview_AdminCannotGrantOwnership proves separation of duties.
func TestReview_AdminCannotGrantOwnership(t *testing.T) {
	h := newHarness(t)
	owner, err := h.app.Identity.CreateUser(context.Background(), "duty-owner@example.com", "Owner", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	account, err := h.app.Identity.CreateAccount(context.Background(), owner.ID, "Duty Account")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.app.Identity.CreateUser(context.Background(), "duty-admin@example.com", "Admin", "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.app.Identity.AddMember(context.Background(), account.ID, "duty-admin@example.com", "admin"); err != nil {
		t.Fatal(err)
	}
	admin, _ := h.app.Identity.UserByEmail(context.Background(), "duty-admin@example.com")
	if _, err := h.app.Identity.CreateUser(context.Background(), "duty-target@example.com", "Target", "correct horse battery"); err != nil {
		t.Fatal(err)
	}

	// An admin cannot promote anyone (including themselves) to owner.
	if _, err := h.app.Identity.AddMemberWithRole(context.Background(), account.ID, security.RoleAdmin,
		"duty-target@example.com", "owner"); err == nil {
		t.Fatal("admin granted ownership to another user")
	}
	if err := h.app.Identity.SetRole(context.Background(), account.ID, security.RoleAdmin, admin.ID, "owner"); err == nil {
		t.Fatal("admin promoted themselves to owner")
	}
	// An admin can still manage non-owner roles.
	if _, err := h.app.Identity.AddMemberWithRole(context.Background(), account.ID, security.RoleAdmin,
		"duty-target@example.com", "member"); err != nil {
		t.Fatalf("admin could not add a member: %v", err)
	}
}

// TestReview_ConcurrentOwnersCannotOrphanAccount proves the owner invariant holds
// under concurrency.
func TestReview_ConcurrentOwnersCannotOrphanAccount(t *testing.T) {
	h := newHarness(t)
	first, err := h.app.Identity.CreateUser(context.Background(), "own-a@example.com", "A", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	account, err := h.app.Identity.CreateAccount(context.Background(), first.ID, "Two Owners")
	if err != nil {
		t.Fatal(err)
	}
	second, err := h.app.Identity.CreateUser(context.Background(), "own-b@example.com", "B", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.app.Identity.AddMember(context.Background(), account.ID, "own-b@example.com", "owner"); err != nil {
		t.Fatal(err)
	}

	var wait sync.WaitGroup
	results := make(chan error, 2)
	wait.Add(2)
	go func() {
		defer wait.Done()
		results <- h.app.Identity.SetRole(context.Background(), account.ID, security.RoleOwner, second.ID, "member")
	}()
	go func() {
		defer wait.Done()
		results <- h.app.Identity.SetRole(context.Background(), account.ID, security.RoleOwner, first.ID, "member")
	}()
	wait.Wait()
	close(results)
	failures := 0
	for err := range results {
		if err != nil {
			failures++
		}
	}
	if failures == 0 {
		t.Fatal("both owners were demoted concurrently")
	}
	members, err := h.app.Identity.Members(context.Background(), account.ID)
	if err != nil {
		t.Fatal(err)
	}
	owners := 0
	for _, member := range members {
		if member.Role == "owner" {
			owners++
		}
	}
	if owners != 1 {
		t.Fatalf("owners after concurrent demotions = %d, want 1", owners)
	}
}

// TestReview_BundleValidationDoesNotApplySchema proves validation is plan-only
// and publish applies the migration atomically.
func TestReview_BundleValidationDoesNotApplySchema(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Plan Only", "plan-only")
	before := h.schemaRevision(admin, siteID)

	bundleData := bundleWithSchema(t, "", collectionSchema(""))
	deploymentID := h.prepareAndUpload(admin, siteID, bundleData)
	if response := h.validateDeployment(admin, siteID, deploymentID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	// The effective schema must be untouched by validation.
	if after := h.schemaRevision(admin, siteID); after != before {
		t.Fatalf("validation changed the schema revision: %d -> %d", before, after)
	}
	if response := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/collections/products/records", nil, withToken(admin)); response.Status != http.StatusNotFound {
		t.Fatalf("unpublished deployment is visible in management API: %d", response.Status)
	}
	publish := h.publishDeployment(admin, siteID, deploymentID, "")
	if publish.Status != http.StatusOK {
		t.Fatalf("publish: %s", publish)
	}
	if after := h.schemaRevision(admin, siteID); after == before {
		t.Fatal("publish did not apply the bundle schema")
	}
}
