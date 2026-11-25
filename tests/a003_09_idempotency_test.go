package tests

import (
	"net/http"
	"testing"
)

// TestReview_RecordUpsertIsIdempotent proves a retried create with the same key
// and payload does not duplicate records, while a different payload is a
// conflict (ADR-0023 §5).
func TestReview_RecordUpsertIsIdempotent(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Idem Records", "idem-records")
	h.applySchema(admin, siteID, collectionSchema(""))

	body := map[string]any{"records": []map[string]any{
		{"title": "Retried", "slug": "retried", "published": true},
	}}
	first := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/collections/products/records:upsert",
		body, withToken(admin), withHeader("Idempotency-Key", "upsert-1"))
	if first.Status != http.StatusOK {
		t.Fatalf("first upsert: %s", first)
	}
	second := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/collections/products/records:upsert",
		body, withToken(admin), withHeader("Idempotency-Key", "upsert-1"))
	if second.Status != http.StatusOK {
		t.Fatalf("replayed upsert: %s", second)
	}
	var replay struct {
		Items []map[string]any `json:"items"`
	}
	second.decode(t, &replay)
	var list struct {
		Pagination struct {
			Total int `json:"total"`
		} `json:"pagination"`
	}
	h.listRecords(admin, siteID, "products", "").decode(t, &list)
	if list.Pagination.Total != 1 {
		t.Fatalf("retry created duplicates: total=%d", list.Pagination.Total)
	}
	if len(replay.Items) != 1 {
		t.Fatalf("replayed response = %+v", replay)
	}

	// The same key with different content is rejected, not silently accepted.
	conflict := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/collections/products/records:upsert",
		map[string]any{"records": []map[string]any{{"title": "Other", "slug": "other"}}},
		withToken(admin), withHeader("Idempotency-Key", "upsert-1"))
	if conflict.Status != http.StatusConflict {
		t.Fatalf("reused key with a different payload: %d %s", conflict.Status, conflict)
	}
	if listAfter := h.listRecords(admin, siteID, "products", ""); listAfter.Status != http.StatusOK {
		t.Fatalf("list: %s", listAfter)
	} else {
		var after struct {
			Pagination struct {
				Total int `json:"total"`
			} `json:"pagination"`
		}
		listAfter.decode(t, &after)
		if after.Pagination.Total != 1 {
			t.Fatalf("conflicting retry wrote data: total=%d", after.Pagination.Total)
		}
	}
}

// TestReview_MCPUpsertIsIdempotent proves the MCP tool honours the same key.
func TestReview_MCPUpsertIsIdempotent(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)
	siteID := h.siteIDFromMCP(t, session, "MCP Idem", "mcp-idem")
	h.applySchema(admin, siteID, collectionSchema(""))

	args := map[string]any{
		"site_id": siteID, "collection": "products", "idempotency_key": "mcp-upsert-1",
		"records": []map[string]any{{"title": "MCP Retried", "slug": "mcp-retried", "published": true}},
	}
	callToolOK(t, session, "upsert_records", args)
	callToolOK(t, session, "upsert_records", args)

	var list struct {
		Pagination struct {
			Total int `json:"total"`
		} `json:"pagination"`
	}
	h.listRecords(admin, siteID, "products", "").decode(t, &list)
	if list.Pagination.Total != 1 {
		t.Fatalf("MCP retry created duplicates: total=%d", list.Pagination.Total)
	}

	changed := map[string]any{
		"site_id": siteID, "collection": "products", "idempotency_key": "mcp-upsert-1",
		"records": []map[string]any{{"title": "Different", "slug": "different"}},
	}
	if envelope := callToolError(t, session, "upsert_records", changed); envelope["code"] != "conflict" {
		t.Fatalf("MCP reused key with different payload: %+v", envelope)
	}
}
