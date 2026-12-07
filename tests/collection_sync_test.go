package tests

import (
	"context"
	"net/http"
	"testing"
)

func TestCollectionSyncTokenUpsertsByUniqueField(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	user, account, _, _ := h.oauthSetup()
	owner, _, err := h.app.Identity.IssueToken(ctx, user.ID, account.ID, "personal",
		[]string{"sites:read", "sites:write"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	siteID := publishSite(t, h, owner, "sync-catalog", zipFixture(t, "plain"))
	otherID := h.newSite(owner, "Other catalog", "other-catalog")
	h.applySchema(owner, siteID, `{"schema_version":1,"collections":[{
		"name":"products","fields":{
			"source_id":{"type":"string","unique":true},
			"url_key":{"type":"string","required":true},
			"title":{"type":"string","required":true},
			"active":{"type":"boolean","required":true},
			"sort_order":{"type":"integer","required":true},
			"price":{"type":"decimal","scale":2},
			"meta":{"type":"json"}
		},"access":{"public_read":{
			"where":{"active":true},"fields":["url_key","title","sort_order"],
			"filterable":["url_key"],"sortable":["sort_order"]
		}}
	}]}`)
	token, issued, err := h.app.Identity.IssueCollectionToken(ctx, user.ID, account.ID, siteID)
	if err != nil {
		t.Fatal(err)
	}
	if issued.SiteID != siteID {
		t.Fatalf("token bound to %q, want %q", issued.SiteID, siteID)
	}
	path := "/management/v1/sites/" + siteID + "/collections/products/records"
	upsert := func(records ...map[string]any) apiResponse {
		return h.request(http.MethodPost, managementHost, path+":upsert",
			map[string]any{"match_field": "source_id", "partial": true, "records": records}, withToken(token))
	}
	seed := upsert(
		map[string]any{"source_id": "trout-42", "url_key": "fish", "title": "Fish", "active": true, "sort_order": 2, "price": "12.50", "meta": map[string]any{"quantity": 3}},
		map[string]any{"source_id": "trout-11", "url_key": "second", "title": "Second", "active": true, "sort_order": 1})
	if seed.Status != http.StatusOK {
		t.Fatalf("seed batch: %s", seed)
	}
	var written struct {
		Items []map[string]any `json:"items"`
	}
	seed.decode(t, &written)
	initialID := written.Items[0]["id"]
	const publicPath = "/_api/v1/collections/products"
	var projection struct {
		Items []map[string]any `json:"items"`
	}
	status := h.publicJSON(t, "sync-catalog", publicPath+"?limit=1&offset=1&sort=sort_order&fields=url_key,title", &projection)
	if status != http.StatusOK || len(projection.Items) != 1 || len(projection.Items[0]) != 2 || projection.Items[0]["url_key"] != "fish" {
		t.Fatalf("unexpected public projection and sort, HTTP %d: %+v", status, projection.Items)
	}
	for query, field := range map[string]string{
		"?fields=source_id": "fields", "?bad_filter=1": "bad_filter", "?sort=title": "sort", "?offset=10001": "offset",
	} {
		result := h.publicGet("sync-catalog", publicPath+query)
		var failure errorBody
		result.decode(t, &failure)
		if result.Status != http.StatusBadRequest || failure.Error.Details["field"] != field {
			t.Errorf("%s rejected without naming %s: %s", query, field, result)
		}
	}
	change := map[string]any{"source_id": "trout-42", "active": false}
	for range 2 {
		saved := upsert(change)
		if saved.Status != http.StatusOK {
			t.Fatalf("repeat upsert: %s", saved)
		}
		saved.decode(t, &written)
		row := written.Items[0]
		meta, _ := row["meta"].(map[string]any)
		if row["id"] != initialID || row["title"] != "Fish" || row["active"] != false ||
			row["price"] != "12.50" || meta["quantity"] != float64(3) {
			t.Fatalf("unexpected saved record: %+v", row)
		}
	}
	duplicate := upsert(map[string]any{"source_id": "trout-42", "title": "Changed"}, change)
	if duplicate.Status != http.StatusBadRequest {
		t.Fatalf("duplicate match in batch: %s", duplicate)
	}
	list := h.listRecords(token, siteID, "products", "?source_id=trout-42")
	list.decode(t, &written)
	if list.Status != http.StatusOK || len(written.Items) != 1 || written.Items[0]["title"] != "Fish" {
		t.Fatalf("failed batch changed rows or replay added duplicates: %s", list)
	}
	projection.Items = nil
	status = h.publicJSON(t, "sync-catalog", publicPath+"?url_key=fish", &projection)
	if status != http.StatusOK || len(projection.Items) != 0 {
		t.Fatalf("hidden product is publicly visible: %d %+v", status, projection)
	}
	if other := h.listRecords(token, otherID, "products", ""); other.Status != http.StatusNotFound {
		t.Fatalf("service token accessed another site: %s", other)
	}
	for _, endpoint := range []string{"/management/v1/sites/" + siteID, path + ":delete", "/mcp"} {
		method := http.MethodGet
		if endpoint == path+":delete" || endpoint == "/mcp" {
			method = http.MethodPost
		}
		denied := h.request(method, managementHost, endpoint, map[string]any{}, withToken(token))
		if denied.Status != http.StatusForbidden && denied.Status != http.StatusUnauthorized {
			t.Errorf("service token could access %s: %s", endpoint, denied)
		}
	}
	if err := h.app.Identity.RevokeToken(ctx, user.ID, account.ID, issued.ID); err != nil {
		t.Fatal(err)
	}
	if revoked := h.listRecords(token, siteID, "products", ""); revoked.Status != http.StatusUnauthorized {
		t.Fatalf("revoked credential still works: %s", revoked)
	}
}
