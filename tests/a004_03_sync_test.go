package tests

import (
	"net/http"
	"testing"
)

// TestA004_03_MCPMutationVisibleInPublicAPI proves a change made through MCP is
// visible without a release and matches the same change through HTTP (A004-03).
func TestA004_03_MCPMutationVisibleInPublicAPI(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)
	siteID := h.siteIDFromMCP(t, session, "Sync Shop", "sync-shop")
	h.deployBundle(admin, siteID, zipFixture(t, "plain"))
	h.applySchema(admin, siteID, collectionSchema(""))

	written := callToolOK(t, session, "upsert_records", map[string]any{
		"site_id": siteID, "collection": "products",
		"records": []map[string]any{
			{"title": "Initial", "slug": "initial", "published": true, "price": "10.00"},
		},
	})
	items, _ := written["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("upsert items = %+v", items)
	}
	created, _ := items[0].(map[string]any)
	recordID, _ := created["id"].(string)

	// Public API sees it without a release.
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if status := h.publicJSON(t, "sync-shop", "/_api/v1/collections/products", &page); status != http.StatusOK {
		t.Fatalf("public read: %d", status)
	}
	if len(page.Items) != 1 || page.Items[0]["price"] != "10.00" {
		t.Fatalf("public items = %+v", page.Items)
	}

	// Change the price through MCP.
	callToolOK(t, session, "upsert_records", map[string]any{
		"site_id": siteID, "collection": "products",
		"records": []map[string]any{{"id": recordID, "price": "42.50"}},
		"partial": true,
	})
	if status := h.publicJSON(t, "sync-shop", "/_api/v1/collections/products", &page); status != http.StatusOK {
		t.Fatalf("public read after update: %d", status)
	}
	if page.Items[0]["price"] != "42.50" {
		t.Fatalf("MCP update not visible: %+v", page.Items[0])
	}

	// The same change through the management HTTP API yields the same state.
	httpUpdate := h.upsert(admin, siteID, "products", []map[string]any{
		{"id": recordID, "price": "43.00"},
	})
	if httpUpdate.Status != http.StatusOK {
		t.Fatalf("http update: %s", httpUpdate)
	}
	if status := h.publicJSON(t, "sync-shop", "/_api/v1/collections/products", &page); status != http.StatusOK {
		t.Fatalf("public read after http update: %d", status)
	}
	if page.Items[0]["price"] != "43.00" {
		t.Fatalf("HTTP update not visible: %+v", page.Items[0])
	}

	// And MCP reads back the HTTP-written value.
	single := callToolOK(t, session, "get_record", map[string]any{
		"site_id": siteID, "collection": "products", "record_id": recordID,
	})
	record, _ := single["record"].(map[string]any)
	if record["price"] != "43.00" {
		t.Fatalf("MCP read after HTTP write = %+v", record)
	}
}

// TestA004_03_DeploymentAndSiteParity proves MCP deployment operations match the
// HTTP pipeline and both see the same active release (A004-03).
func TestA004_03_DeploymentAndSiteParity(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)
	siteID := h.siteIDFromMCP(t, session, "Parity", "parity-site")

	zipData := zipFixture(t, "vite")
	prepared := callToolOK(t, session, "prepare_deployment", map[string]any{
		"site_id": siteID, "size_bytes": len(zipData), "sha256": sha256Hex(zipData),
	})
	deployment, _ := prepared["deployment"].(map[string]any)
	deploymentID, _ := deployment["id"].(string)
	if status, body := h.uploadBundleURL(t, prepared["upload_url"].(string), zipData); status != http.StatusOK {
		t.Fatalf("upload: %d %s", status, body)
	}
	callToolOK(t, session, "validate_deployment", map[string]any{"site_id": siteID, "deployment_id": deploymentID})
	callToolOK(t, session, "publish_deployment", map[string]any{"site_id": siteID, "deployment_id": deploymentID})

	// The management HTTP API reports the same active deployment.
	siteResponse := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID, nil, withToken(admin))
	if siteResponse.Status != http.StatusOK {
		t.Fatalf("http get site: %s", siteResponse)
	}
	var body struct {
		Site struct {
			ActiveDeploymentID string `json:"active_deployment_id"`
			Status             string `json:"status"`
		} `json:"site"`
	}
	siteResponse.decode(t, &body)
	if body.Site.ActiveDeploymentID != deploymentID || body.Site.Status != "published" {
		t.Fatalf("http site = %+v", body.Site)
	}

	// MCP list_deployments and HTTP list agree on the state.
	list := callToolOK(t, session, "list_deployments", map[string]any{"site_id": siteID})
	items, _ := list["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("deployments = %+v", items)
	}
	first, _ := items[0].(map[string]any)
	if first["state"] != "active" {
		t.Fatalf("deployment state = %v", first["state"])
	}

	httpList := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/deployments", nil, withToken(admin))
	if httpList.Status != http.StatusOK {
		t.Fatalf("http list deployments: %s", httpList)
	}
	var envelope struct {
		Deployments []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"deployments"`
	}
	httpList.decode(t, &envelope)
	if len(envelope.Deployments) != 1 || envelope.Deployments[0].ID != deploymentID || envelope.Deployments[0].State != "active" {
		t.Fatalf("http deployments = %+v", envelope.Deployments)
	}
}
