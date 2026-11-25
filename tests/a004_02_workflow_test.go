package tests

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
)

// TestA004_02_AgentPublishesFixture walks the normative workflow: contract →
// create site → local ZIP → prepare → HTTP upload → validate → publish → real
// GET of the URL (A004-02).
func TestA004_02_AgentPublishesFixture(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)

	contract := callToolOK(t, session, "get_development_contract", map[string]any{})
	if contract["workflow"] == nil || contract["bundle"] == nil || contract["errors"] == nil {
		t.Fatalf("contract payload = %+v", contract)
	}
	bundleSection, _ := contract["bundle"].(map[string]any)
	if bundleSection["schema_version"] != float64(1) {
		t.Fatalf("bundle schema version = %v", bundleSection["schema_version"])
	}

	siteID := h.siteIDFromMCP(t, session, "Agent Shop", "agent-shop")
	zipData := zipFixture(t, "plain")
	digest := sha256Hex(zipData)

	prepared := callToolOK(t, session, "prepare_deployment", map[string]any{
		"site_id": siteID, "size_bytes": len(zipData), "sha256": digest,
	})
	deployment, _ := prepared["deployment"].(map[string]any)
	deploymentID, _ := deployment["id"].(string)
	uploadURL, _ := prepared["upload_url"].(string)
	if deploymentID == "" || uploadURL == "" {
		t.Fatalf("prepare payload = %+v", prepared)
	}
	if deployment["state"] != "pending_upload" {
		t.Fatalf("deployment state = %v", deployment["state"])
	}

	// The agent uploads the bytes over HTTP with the scoped capability.
	status, body := h.uploadBundleURL(t, uploadURL, zipData)
	if status != http.StatusOK {
		t.Fatalf("upload: %d %s", status, body)
	}

	validated := callToolOK(t, session, "validate_deployment", map[string]any{
		"site_id": siteID, "deployment_id": deploymentID,
	})
	if validated["valid"] != true {
		t.Fatalf("validation = %+v", validated)
	}
	report, _ := validated["validation"].(map[string]any)
	if report["errors"] == nil {
		t.Fatalf("validation report = %+v", report)
	}

	published := callToolOK(t, session, "publish_deployment", map[string]any{
		"site_id": siteID, "deployment_id": deploymentID, "idempotency_key": "publish-once",
	})
	url, _ := published["url"].(string)
	if !strings.Contains(url, "agent-shop.localhost") {
		t.Fatalf("published url = %q", url)
	}

	// A real HTTP GET of the published site proves the release is live.
	served := h.publicGet("agent-shop", "/")
	if served.Status != http.StatusOK || !strings.Contains(string(served.Body), "plain") {
		t.Fatalf("published site: status=%d body=%s", served.Status, served.Body)
	}

	// get_site confirms the active deployment and published status.
	sitePayload := callToolOK(t, session, "get_site", map[string]any{"site_id": siteID})
	site, _ := sitePayload["site"].(map[string]any)
	if site["active_deployment_id"] != deploymentID || site["status"] != "published" {
		t.Fatalf("site after publish = %+v", site)
	}

	// list_deployments shows the history.
	list := callToolOK(t, session, "list_deployments", map[string]any{"site_id": siteID})
	items, _ := list["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("deployments = %+v", items)
	}
}

// TestA004_02_DataFlowThroughMCP adds schema and data through MCP so the fixture
// is a real catalogue, then verifies the public API (A004-02/A004-03).
func TestA004_02_DataFlowThroughMCP(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)
	siteID := h.siteIDFromMCP(t, session, "MCP Catalogue", "mcp-catalogue")
	h.deployBundle(admin, siteID, zipFixture(t, "plain"))

	declaration := map[string]any{
		"schema_version": 1,
		"collections": []map[string]any{{
			"name": "products",
			"fields": map[string]any{
				"title":     map[string]any{"type": "string", "required": true, "max_length": 200},
				"slug":      map[string]any{"type": "string", "required": true, "unique": true},
				"published": map[string]any{"type": "boolean", "default": false},
			},
			"access": map[string]any{
				"public_read": map[string]any{
					"fields": []string{"title", "slug"}, "where": map[string]any{"published": true},
					"filterable": []string{"slug"}, "sortable": []string{"title"},
				},
				"public_write": false,
			},
		}},
	}

	planned := callToolOK(t, session, "plan_schema_change", map[string]any{
		"site_id": siteID, "expected_revision": 1, "schema": declaration,
	})
	planID, _ := planned["plan_id"].(string)
	if planID == "" {
		t.Fatalf("plan payload = %+v", planned)
	}
	applied := callToolOK(t, session, "apply_schema_change", map[string]any{
		"site_id": siteID, "plan_id": planID, "expected_revision": 1,
	})
	if applied["revision"] != float64(2) {
		t.Fatalf("applied revision = %v", applied["revision"])
	}

	collections := callToolOK(t, session, "list_collections", map[string]any{"site_id": siteID})
	items, _ := collections["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("collections = %+v", items)
	}
	schema := callToolOK(t, session, "get_collection_schema", map[string]any{"site_id": siteID, "collection": "products"})
	if schema["collection"] == nil {
		t.Fatalf("collection schema = %+v", schema)
	}

	written := callToolOK(t, session, "upsert_records", map[string]any{
		"site_id": siteID, "collection": "products",
		"records": []map[string]any{
			{"title": "City Bike", "slug": "city-bike", "published": true},
			{"title": "Hidden Bike", "slug": "hidden-bike", "published": false},
		},
	})
	if written["count"] != float64(2) {
		t.Fatalf("upsert = %+v", written)
	}

	listed := callToolOK(t, session, "list_records", map[string]any{
		"site_id": siteID, "collection": "products", "filter": map[string]string{"slug": "city-bike"},
	})
	records, _ := listed["items"].([]any)
	if len(records) != 1 {
		t.Fatalf("list_records = %+v", listed)
	}
	record, _ := records[0].(map[string]any)
	recordID, _ := record["id"].(string)
	single := callToolOK(t, session, "get_record", map[string]any{
		"site_id": siteID, "collection": "products", "record_id": recordID,
	})
	if single["record"] == nil {
		t.Fatalf("get_record = %+v", single)
	}

	// Public API is dynamic and hides the unpublished record.
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if status := h.publicJSON(t, "mcp-catalogue", "/_api/v1/collections/products", &page); status != http.StatusOK {
		t.Fatalf("public read: %d", status)
	}
	if len(page.Items) != 1 || page.Items[0]["slug"] != "city-bike" {
		t.Fatalf("public items = %+v", page.Items)
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
