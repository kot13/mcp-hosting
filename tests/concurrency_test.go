package tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
)

// TestConcurrentIdempotentCreate proves that parallel requests with the same
// Idempotency-Key create exactly one site (ADR-0005).
func TestConcurrentIdempotentCreate(t *testing.T) {
	h := newHarness(t)
	adminToken := h.bootstrapAdmin()

	const workers = 8
	body := map[string]string{"name": "Concurrent Site", "slug": "concurrent-site"}

	type outcome struct {
		status int
		body   []byte
		err    error
	}
	results := make(chan outcome, workers)
	start := make(chan struct{})
	var group sync.WaitGroup
	for i := 0; i < workers; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			status, responseBody, _, err := h.rawRequest(http.MethodPost, managementHost, "/management/v1/sites", body,
				withToken(adminToken), withHeader("Idempotency-Key", "concurrent-1"))
			results <- outcome{status: status, body: responseBody, err: err}
		}()
	}
	close(start)
	group.Wait()
	close(results)

	ids := make(map[string]struct{})
	for result := range results {
		if result.err != nil {
			t.Fatalf("request failed: %v", result.err)
		}
		if result.status != http.StatusCreated {
			t.Fatalf("status = %d, body = %s", result.status, result.body)
		}
		var envelope siteEnvelope
		if err := json.Unmarshal(result.body, &envelope); err != nil {
			t.Fatalf("decode: %v", err)
		}
		ids[envelope.Site.ID] = struct{}{}
	}
	if len(ids) != 1 {
		t.Fatalf("concurrent replays returned %d distinct sites: %v", len(ids), ids)
	}
	if got := h.queryInt("SELECT COUNT(*) FROM sites"); got != 1 {
		t.Fatalf("sites = %d, want 1", got)
	}
}

// TestConcurrentPatchKeepsBothFields is a regression test for lost updates: a
// PATCH must write only the fields it changes (COALESCE update), so parallel
// edits of name and slug both survive.
func TestConcurrentPatchKeepsBothFields(t *testing.T) {
	h := newHarness(t)
	adminToken := h.bootstrapAdmin()
	site := h.createSite(adminToken, "Concurrent Patch", "concurrent-patch")

	for iteration := 0; iteration < 20; iteration++ {
		name := fmt.Sprintf("Name %d", iteration)
		slug := fmt.Sprintf("slug-%d", iteration)

		var group sync.WaitGroup
		errorsCh := make(chan error, 2)
		group.Add(2)
		go func() {
			defer group.Done()
			status, body, _, err := h.rawRequest(http.MethodPatch, managementHost, "/management/v1/sites/"+site.ID,
				map[string]string{"name": name}, withToken(adminToken))
			if err != nil {
				errorsCh <- err
				return
			}
			if status != http.StatusOK {
				errorsCh <- fmt.Errorf("name patch status=%d body=%s", status, body)
			}
		}()
		go func() {
			defer group.Done()
			status, body, _, err := h.rawRequest(http.MethodPatch, managementHost, "/management/v1/sites/"+site.ID,
				map[string]string{"slug": slug}, withToken(adminToken))
			if err != nil {
				errorsCh <- err
				return
			}
			if status != http.StatusOK {
				errorsCh <- fmt.Errorf("slug patch status=%d body=%s", status, body)
			}
		}()
		group.Wait()
		close(errorsCh)
		for err := range errorsCh {
			t.Fatalf("iteration %d: %v", iteration, err)
		}

		status, body, _, err := h.rawRequest(http.MethodGet, managementHost, "/management/v1/sites/"+site.ID, nil, withToken(adminToken))
		if err != nil {
			t.Fatal(err)
		}
		if status != http.StatusOK {
			t.Fatalf("get after patch: status=%d body=%s", status, body)
		}
		var envelope siteEnvelope
		if err := json.Unmarshal(body, &envelope); err != nil {
			t.Fatal(err)
		}
		if envelope.Site.Name != name {
			t.Fatalf("iteration %d: name = %q, want %q (lost update)", iteration, envelope.Site.Name, name)
		}
		if envelope.Site.Slug != slug {
			t.Fatalf("iteration %d: slug = %q, want %q (lost update)", iteration, envelope.Site.Slug, slug)
		}
	}
}

// TestScopedAdminCredentialIsNotSuperuser is a regression test for the scope
// bypass: belonging to the installation-admin account is not enough, the token
// itself must carry the admin scope to act across tenants.
func TestScopedAdminCredentialIsNotSuperuser(t *testing.T) {
	h := newHarness(t)
	h.bootstrapAdmin()
	adminAccount := h.adminAccountID()

	owner := h.newOwner("Scoped Owner")
	ownerToken := h.issueToken(owner, "sites:read", "sites:write").Token
	foreignSite := h.createSite(ownerToken, "Foreign Site", "foreign-site")

	// Limited credential for the admin account: site scopes only, no admin scope.
	limited := h.issueToken(adminAccount, "sites:read", "sites:write")

	list := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(limited.Token))
	if list.Status != http.StatusOK {
		t.Fatalf("list: %d %s", list.Status, list)
	}
	var envelope sitesEnvelope
	list.decode(t, &envelope)
	if len(envelope.Sites) != 0 {
		t.Fatalf("limited admin-account token saw foreign sites: %+v", envelope.Sites)
	}

	crossTenant := h.request(http.MethodPatch, managementHost, "/management/v1/sites/"+foreignSite.ID,
		map[string]string{"name": "Hijacked"}, withToken(limited.Token))
	if crossTenant.Status != http.StatusNotFound {
		t.Fatalf("limited admin-account token modified a foreign site: %d %s", crossTenant.Status, crossTenant)
	}

	// The admin scope grants installation operations but never cross-tenant
	// visibility: the admin account still sees only its own sites.
	fullAdmin := h.issueToken(adminAccount, "admin")
	all := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(fullAdmin.Token))
	var allSites sitesEnvelope
	all.decode(t, &allSites)
	if len(allSites.Sites) != 0 {
		t.Fatalf("admin scope bypassed tenant isolation: %+v", allSites.Sites)
	}
	foreign := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+foreignSite.ID, nil, withToken(fullAdmin.Token))
	if foreign.Status != http.StatusNotFound {
		t.Fatalf("admin scope read a foreign site: %d", foreign.Status)
	}
}
