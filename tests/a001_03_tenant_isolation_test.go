package tests

import (
	"context"
	"net/http"
	"testing"
)

// A001-03: Два аккаунта создают сайты; ни один не читает и не меняет сайты
// другого, включая прямой перебор ID.
func TestA001_03_TenantIsolation(t *testing.T) {
	h := newHarness(t)
	adminToken := h.bootstrapAdmin()

	ownerA := h.newOwner("Owner A")
	ownerB := h.newOwner("Owner B")
	tokenA := h.issueToken(ownerA, "sites:read", "sites:write").Token
	tokenB := h.issueToken(ownerB, "sites:read", "sites:write").Token

	siteA := h.createSite(tokenA, "Alpha Site", "alpha")
	siteB := h.createSite(tokenB, "Beta Site", "beta")

	if siteA.OwnerAccountID != ownerA || siteB.OwnerAccountID != ownerB {
		t.Fatalf("ownership mismatch: %s (%s), %s (%s)", siteA.ID, siteA.OwnerAccountID, siteB.ID, siteB.OwnerAccountID)
	}
	if siteA.Status != "unpublished" {
		t.Fatalf("stage 001 sites must be unpublished, got %q", siteA.Status)
	}
	if siteA.PotentialURL != "http://alpha.localhost:8080" {
		t.Fatalf("unexpected potential url: %q", siteA.PotentialURL)
	}

	// Each owner lists only their own sites.
	listA := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(tokenA))
	var envelopeA sitesEnvelope
	listA.decode(t, &envelopeA)
	if len(envelopeA.Sites) != 1 || envelopeA.Sites[0].ID != siteA.ID {
		t.Fatalf("owner A sees %+v", envelopeA.Sites)
	}
	listB := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(tokenB))
	var envelopeB sitesEnvelope
	listB.decode(t, &envelopeB)
	if len(envelopeB.Sites) != 1 || envelopeB.Sites[0].ID != siteB.ID {
		t.Fatalf("owner B sees %+v", envelopeB.Sites)
	}

	// Multi-tenancy is explicit: the installation admin account does not see
	// sites owned by other accounts unless it is a member of them.
	adminList := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(adminToken))
	var adminEnvelope sitesEnvelope
	adminList.decode(t, &adminEnvelope)
	if len(adminEnvelope.Sites) != 0 {
		t.Fatalf("installation admin saw %d foreign sites, want 0", len(adminEnvelope.Sites))
	}
	// ...and it cannot read a foreign site directly either.
	foreignRead := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteA.ID, nil, withToken(adminToken))
	if foreignRead.Status != http.StatusNotFound {
		t.Fatalf("installation admin read a foreign site: %d", foreignRead.Status)
	}

	// Cross-tenant reads and writes are indistinguishable from missing objects.
	for _, probe := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/management/v1/sites/" + siteB.ID, nil},
		{http.MethodPatch, "/management/v1/sites/" + siteB.ID, map[string]string{"name": "Hijacked"}},
		{http.MethodGet, "/management/v1/sites/site_doesnotexist", nil},
	} {
		response := h.request(probe.method, managementHost, probe.path, probe.body, withToken(tokenA))
		if response.Status != http.StatusNotFound || response.errorCode() != "not_found" {
			t.Fatalf("%s %s: status=%d body=%s", probe.method, probe.path, response.Status, response)
		}
	}

	// Owner B's site is untouched.
	var after siteEnvelope
	h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteB.ID, nil, withToken(tokenB)).decode(t, &after)
	if after.Site.Name != "Beta Site" {
		t.Fatalf("cross-tenant write changed the site: %+v", after.Site)
	}

	// Database-level check: ownership and row counts did not change.
	if got := h.queryInt("SELECT COUNT(*) FROM sites WHERE account_id = ?", ownerA); got != 1 {
		t.Fatalf("owner A site rows = %d", got)
	}
	if got := h.queryInt("SELECT COUNT(*) FROM sites WHERE account_id = ?", ownerB); got != 1 {
		t.Fatalf("owner B site rows = %d", got)
	}

	// A site-scoped credential is limited to its site and cannot create sites.
	siteScoped := h.issueSiteToken(ownerA, siteA.ID, "sites:read", "sites:write")
	own := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteA.ID, nil, withToken(siteScoped.Token))
	if own.Status != http.StatusOK {
		t.Fatalf("site-scoped credential must read its site: %s", own)
	}
	scopedList := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(siteScoped.Token))
	var scopedEnvelope sitesEnvelope
	scopedList.decode(t, &scopedEnvelope)
	if len(scopedEnvelope.Sites) != 1 || scopedEnvelope.Sites[0].ID != siteA.ID {
		t.Fatalf("site-scoped listing = %+v", scopedEnvelope.Sites)
	}
	foreign := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteB.ID, nil, withToken(siteScoped.Token))
	if foreign.Status != http.StatusNotFound {
		t.Fatalf("site-scoped credential reached a foreign site: %s", foreign)
	}
	createScoped := h.request(http.MethodPost, managementHost, "/management/v1/sites",
		map[string]string{"name": "Extra", "slug": "extra"}, withToken(siteScoped.Token))
	if createScoped.Status != http.StatusForbidden || createScoped.errorCode() != "forbidden" {
		t.Fatalf("site-scoped credential must not create sites: %s", createScoped)
	}

	// Denied cross-tenant reads are audited without leaking payload data.
	events, err := h.app.Store.ListAudit(context.Background(), siteB.ID, 50)
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	denied := false
	for _, event := range events {
		if event.Action == "site.read" && event.Result == "denied" {
			denied = true
			if event.RequestID == "" || event.RequestID == "unknown" {
				t.Fatalf("denied audit event has no request correlation: %+v", event)
			}
		}
	}
	if !denied {
		t.Fatal("cross-tenant read was not audited as denied")
	}
}
