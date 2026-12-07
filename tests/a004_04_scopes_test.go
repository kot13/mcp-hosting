package tests

import (
	"net/http"
	"strings"
	"testing"
)

// TestA004_04_ScopesAreEnforced proves that each tool requires the documented
// scope and that a read-only token cannot mutate (A004-04).
func TestA004_04_ScopesAreEnforced(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()

	// A read-only token for the admin account (admin scope alone does not grant
	// scopes: each tool requires its documented scope).
	readOnly := h.issueToken(h.adminAccountID(), "sites:read").Token
	adminSession := h.mcpConnect(t, admin)
	siteID := h.siteIDFromMCP(t, adminSession, "Scoped", "scoped-site")
	h.applySchema(admin, siteID, collectionSchema(""))
	h.deployBundle(admin, siteID, zipFixture(t, "plain"))

	reader := h.mcpConnect(t, readOnly)
	// Read tools work.
	callToolOK(t, reader, "list_sites", map[string]any{})
	callToolOK(t, reader, "get_site", map[string]any{"site_id": siteID})
	callToolOK(t, reader, "list_collections", map[string]any{"site_id": siteID})
	callToolOK(t, reader, "list_records", map[string]any{"site_id": siteID, "collection": "products"})
	callToolOK(t, reader, "list_deployments", map[string]any{"site_id": siteID})
	callToolOK(t, reader, "list_media", map[string]any{"site_id": siteID})

	// Mutations are forbidden with a clear code.
	mutations := []struct {
		tool string
		args map[string]any
	}{
		{"create_site", map[string]any{"name": "Denied", "slug": "denied"}},
		{"update_site", map[string]any{"site_id": siteID, "name": "Renamed"}},
		{"prepare_deployment", map[string]any{"site_id": siteID, "size_bytes": 10, "sha256": strings.Repeat("a", 64)}},
		{"validate_deployment", map[string]any{"site_id": siteID, "deployment_id": "dep_x"}},
		{"publish_deployment", map[string]any{"site_id": siteID, "deployment_id": "dep_x"}},
		{"rollback_deployment", map[string]any{"site_id": siteID, "deployment_id": "dep_x", "expected_active_deployment_id": "dep_y"}},
		{"plan_schema_change", map[string]any{"site_id": siteID, "expected_revision": 2, "schema": map[string]any{}}},
		{"apply_schema_change", map[string]any{"site_id": siteID, "plan_id": "plan_x"}},
		{"upsert_records", map[string]any{"site_id": siteID, "collection": "products", "records": []map[string]any{}}},
		{"delete_records", map[string]any{"site_id": siteID, "collection": "products", "ids": []string{"rec_x"}}},
		{"prepare_media_upload", map[string]any{"site_id": siteID, "mime": "image/png", "size_bytes": 10, "sha256": strings.Repeat("a", 64)}},
		{"delete_media", map[string]any{"site_id": siteID, "media_id": "med_x"}},
	}
	for _, mutation := range mutations {
		envelope := callToolError(t, reader, mutation.tool, mutation.args)
		code, _ := envelope["code"].(string)
		if code != "forbidden" {
			t.Fatalf("%s code = %q, want forbidden (%+v)", mutation.tool, code, envelope)
		}
		if retryable, _ := envelope["retryable"].(bool); retryable {
			t.Fatalf("%s must not be retryable", mutation.tool)
		}
	}

	// The site was not changed by the denied calls.
	sitePayload := callToolOK(t, adminSession, "get_site", map[string]any{"site_id": siteID})
	site, _ := sitePayload["site"].(map[string]any)
	if site["name"] != "Scoped" {
		t.Fatalf("denied update changed the site: %+v", site)
	}
}

// TestA004_04_TenantIsolation proves two owners cannot see each other's
// resources through any tool (A004-04).
func TestA004_04_TenantIsolation(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	adminSession := h.mcpConnect(t, admin)
	siteA := h.siteIDFromMCP(t, adminSession, "Owner A", "owner-a")
	h.applySchema(admin, siteA, collectionSchema(""))
	created := h.upsert(admin, siteA, "products", []map[string]any{product("A item", "a-item", true)})
	var list struct {
		Items []map[string]any `json:"items"`
	}
	created.decode(t, &list)
	recordA, _ := list.Items[0]["id"].(string)
	h.deployBundle(admin, siteA, zipFixture(t, "plain"))

	// Second owner with full site scopes.
	otherAccount := h.newOwner("Owner B")
	otherToken := h.issueToken(otherAccount, "sites:read", "sites:write").Token
	otherSession := h.mcpConnect(t, otherToken)
	siteB := h.siteIDFromMCP(t, otherSession, "Owner B Site", "owner-b-site")

	// list_sites only shows owned sites.
	visible := callToolOK(t, otherSession, "list_sites", map[string]any{})
	items, _ := visible["items"].([]any)
	for _, item := range items {
		entry, _ := item.(map[string]any)
		if entry["id"] == siteA {
			t.Fatalf("owner B sees owner A site: %+v", entry)
		}
	}

	// Foreign ids are indistinguishable from missing ones.
	foreignCalls := []struct {
		tool string
		args map[string]any
	}{
		{"get_site", map[string]any{"site_id": siteA}},
		{"update_site", map[string]any{"site_id": siteA, "name": "Hijacked"}},
		{"list_collections", map[string]any{"site_id": siteA}},
		{"list_records", map[string]any{"site_id": siteA, "collection": "products"}},
		{"get_record", map[string]any{"site_id": siteA, "collection": "products", "record_id": recordA}},
		{"upsert_records", map[string]any{"site_id": siteA, "collection": "products", "records": []map[string]any{{"title": "x", "slug": "x"}}}},
		{"list_deployments", map[string]any{"site_id": siteA}},
		{"prepare_deployment", map[string]any{"site_id": siteA, "size_bytes": 10, "sha256": strings.Repeat("a", 64)}},
		{"list_media", map[string]any{"site_id": siteA}},
		{"prepare_media_upload", map[string]any{"site_id": siteA, "mime": "image/png", "size_bytes": 10, "sha256": strings.Repeat("a", 64)}},
	}
	for _, call := range foreignCalls {
		envelope := callToolError(t, otherSession, call.tool, call.args)
		code, _ := envelope["code"].(string)
		if code != "not_found" {
			t.Fatalf("%s leaked cross-tenant state: %q (%+v)", call.tool, code, envelope)
		}
		// The message must not reveal that the site exists.
		message, _ := envelope["message"].(string)
		if strings.Contains(message, "Owner A") || strings.Contains(message, siteA) {
			t.Fatalf("%s leaked identifiers: %q", call.tool, message)
		}
	}

	// Owner A data is intact.
	check := callToolOK(t, adminSession, "list_records", map[string]any{"site_id": siteA, "collection": "products"})
	records, _ := check["items"].([]any)
	if len(records) != 1 {
		t.Fatalf("owner A records changed: %+v", records)
	}
	_ = siteB

	// Management HTTP agrees: the foreign site is 404.
	httpRead := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteA, nil, withToken(otherToken))
	if httpRead.Status != http.StatusNotFound {
		t.Fatalf("http foreign site status = %d", httpRead.Status)
	}
}
