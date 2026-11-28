package tests

import (
	"net/http"
	"testing"
)

func TestPublicDataAppliesIDPolicyToAllReads(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	const slug = "id-policy"
	siteID := h.newSite(admin, "Catalog", slug)
	h.applySchema(admin, siteID, collectionSchema(""))
	response := h.upsert(admin, siteID, "products", []map[string]any{
		product("Featured", "featured", true), product("Other", "other", true),
	})
	if response.Status != http.StatusOK {
		t.Fatalf("create products: %s", response)
	}
	var created struct {
		Items []struct{ ID string } `json:"items"`
	}
	response.decode(t, &created)
	if len(created.Items) != 2 || created.Items[0].ID == "" || created.Items[1].ID == "" {
		t.Fatalf("missing record ids: %+v", created)
	}
	featured, other := created.Items[0].ID, created.Items[1].ID
	response = h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/collections/products/access", map[string]any{
			"confirm": true,
			"public_read": map[string]any{
				"fields": []string{"id", "title"}, "where": map[string]any{"id": featured, "published": true},
				"filterable": []string{"id"},
			},
		}, withToken(admin))
	if response.Status != http.StatusOK {
		t.Fatalf("set policy: %s", response)
	}

	const path = "/_api/v1/collections/products"
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if status := h.publicJSON(t, slug, path+"?limit=1", &page); status != http.StatusOK ||
		len(page.Items) != 1 || page.Items[0]["id"] != featured || page.Items[0]["title"] != "Featured" || len(page.Items[0]) != 2 {
		t.Fatalf("public list: %d %+v", status, page)
	}
	if status := h.publicJSON(t, slug, path+"?id="+other, &page); status != http.StatusOK || len(page.Items) != 0 {
		t.Fatalf("public list with visitor filter: %d %+v", status, page)
	}
	var single struct {
		Item map[string]any `json:"item"`
	}
	if status := h.publicJSON(t, slug, path+"/"+featured, &single); status != http.StatusOK ||
		single.Item["id"] != featured || len(single.Item) != 2 {
		t.Fatalf("public detail: %d %+v", status, single)
	}
	if response := h.publicGet(slug, path+"/"+other); response.Status != http.StatusNotFound {
		t.Fatalf("out-of-policy public detail: %s", response)
	}
}

// TestA003_02_PublicDataIsDynamic proves that records are visible without a new
// release and that hidden records and fields never leak (A003-02).
func TestA003_02_PublicDataIsDynamic(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Catalog", "catalog")
	h.deployBundle(admin, siteID, zipFixture(t, "plain"))
	h.applySchema(admin, siteID, collectionSchema(""))

	created := h.upsert(admin, siteID, "products", []map[string]any{
		product("City Bike", "city-bike", true),
		product("Hidden Bike", "hidden-bike", false),
		func() map[string]any {
			item := product("Trail Bike", "trail-bike", true)
			item["price"] = "999.00"
			item["body"] = "secret internal notes"
			return item
		}(),
	})
	if created.Status != http.StatusOK {
		t.Fatalf("create records: %s", created)
	}

	var page struct {
		Items      []map[string]any `json:"items"`
		Pagination struct {
			Limit   int  `json:"limit"`
			Offset  int  `json:"offset"`
			HasMore bool `json:"has_more"`
		} `json:"pagination"`
	}
	if status := h.publicJSON(t, "catalog", "/_api/v1/collections/products", &page); status != http.StatusOK {
		t.Fatalf("public list status = %d", status)
	}
	if len(page.Items) != 2 {
		t.Fatalf("hidden record leaked or published record missing: %+v", page.Items)
	}
	for _, item := range page.Items {
		if item["slug"] == "hidden-bike" {
			t.Fatalf("unpublished record returned: %+v", item)
		}
		for _, forbidden := range []string{"body", "price_minor", "created_at", "updated_at"} {
			if _, present := item[forbidden]; present {
				t.Fatalf("field %q leaked in public projection: %+v", forbidden, item)
			}
		}
		if item["title"] == nil || item["price"] == nil {
			t.Fatalf("allowlisted field missing: %+v", item)
		}
		if _, ok := item["price"].(string); !ok {
			t.Fatalf("decimal must be a canonical string, got %T", item["price"])
		}
	}

	// Stable pagination with tie-breaker.
	var firstPage struct {
		Items      []map[string]any `json:"items"`
		Pagination struct {
			HasMore bool `json:"has_more"`
		} `json:"pagination"`
	}
	if status := h.publicJSON(t, "catalog", "/_api/v1/collections/products?limit=1&sort=title", &firstPage); status != http.StatusOK {
		t.Fatalf("paged list: %d", status)
	}
	if len(firstPage.Items) != 1 || !firstPage.Pagination.HasMore {
		t.Fatalf("pagination = %+v", firstPage)
	}
	if firstPage.Items[0]["slug"] != "city-bike" {
		t.Fatalf("sort order = %+v", firstPage.Items[0])
	}

	// Update is visible immediately, without a deployment.
	var existing struct {
		Items []map[string]any `json:"items"`
	}
	h.listRecords(admin, siteID, "products", "?slug=city-bike").decode(t, &existing)
	recordID, _ := existing.Items[0]["id"].(string)
	updated := h.upsert(admin, siteID, "products", []map[string]any{
		{"id": recordID, "price": "77.00"},
	})
	if updated.Status != http.StatusOK {
		t.Fatalf("update record: %s", updated)
	}
	if body, _ := h.publicGet("catalog", "/_api/v1/collections/products/"+recordID).String(), ""; body == "" {
		_ = body
	}
	var single struct {
		Item map[string]any `json:"item"`
	}
	if status := h.publicJSON(t, "catalog", "/_api/v1/collections/products/"+recordID, &single); status != http.StatusOK {
		t.Fatalf("public get: %d", status)
	}
	if single.Item["price"] != "77.00" {
		t.Fatalf("update not visible without release: %+v", single.Item)
	}

	// Hidden record by ID is indistinguishable from a missing one.
	var hiddenID string
	if varList := h.listRecords(admin, siteID, "products", "?slug=hidden-bike"); varList.Status == http.StatusOK {
		var body struct {
			Items []map[string]any `json:"items"`
		}
		varList.decode(t, &body)
		if len(body.Items) > 0 {
			hiddenID, _ = body.Items[0]["id"].(string)
		}
	}
	if hiddenID == "" {
		t.Fatal("hidden record not found in management list")
	}
	hidden := h.publicGet("catalog", "/_api/v1/collections/products/"+hiddenID)
	if hidden.Status != http.StatusNotFound {
		t.Fatalf("hidden record status = %d body=%s", hidden.Status, hidden)
	}
	if h.publicGet("catalog", "/_api/v1/collections/products/rec_missing").Status != http.StatusNotFound {
		t.Fatal("missing record must be 404")
	}

	// Filters and sorts outside the allowlist are rejected, never silently
	// interpreted.
	for _, path := range []string{
		"/_api/v1/collections/products?body=secret",
		"/_api/v1/collections/products?published=false",
		"/_api/v1/collections/products?sort=body",
		"/_api/v1/collections/products?sort=price_minor",
		"/_api/v1/collections/products?slug=a&slug=b",
	} {
		response := h.publicGet("catalog", path)
		if response.Status != http.StatusBadRequest {
			t.Fatalf("%s accepted: %d %s", path, response.Status, response)
		}
	}

	// Allowed filter narrows the result and never bypasses the predicate.
	var filtered struct {
		Items []map[string]any `json:"items"`
	}
	if status := h.publicJSON(t, "catalog", "/_api/v1/collections/products?slug=trail-bike", &filtered); status != http.StatusOK {
		t.Fatalf("filtered read: %d", status)
	}
	if len(filtered.Items) != 1 || filtered.Items[0]["slug"] != "trail-bike" {
		t.Fatalf("filtered items = %+v", filtered.Items)
	}
	if filtered.Items[0]["body"] != nil {
		t.Fatal("private field leaked through filter")
	}
}

// TestA003_02_PrivateCollectionIsInvisible covers collections without access.
func TestA003_02_PrivateCollectionIsInvisible(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Private", "private-site")

	privateSchema := `{"schema_version":1,"collections":[{
		"name":"leads",
		"fields":{"email":{"type":"string","required":true}},
		"access":{"public_write":false}
	}]}`
	h.applySchema(admin, siteID, privateSchema)
	if response := h.upsert(admin, siteID, "leads", []map[string]any{{"email": "a@example.com"}}); response.Status != http.StatusOK {
		t.Fatalf("create lead: %s", response)
	}

	response := h.publicGet("private-site", "/_api/v1/collections/leads")
	if response.Status != http.StatusNotFound || response.errorCode() != "not_found" {
		t.Fatalf("private collection exposed: %d %s", response.Status, response)
	}
	// Management still sees it.
	if list := h.listRecords(admin, siteID, "leads", ""); list.Status != http.StatusOK {
		t.Fatalf("management list failed: %s", list)
	}
}

// F10: a stored public policy may still name filterable/sortable fields that
// are no longer in public_read.fields. Those must not be usable, otherwise a
// visitor can filter on a field whose publication was withdrawn: even with an
// empty result, a filterable-but-unpublished field confirms record existence.
func TestPublicPolicyCannotFilterOrSortWithdrawnFields(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	const slug = "withdrawn-fields"
	siteID := h.newSite(admin, "Catalog", slug)
	h.applySchema(admin, siteID, collectionSchema(""))
	response := h.upsert(admin, siteID, "products", []map[string]any{
		product("Featured", "featured", true),
	})
	if response.Status != http.StatusOK {
		t.Fatalf("create products: %s", response)
	}

	// public_read.fields no longer includes `price`, but the stored text keeps
	// it filterable/sortable: this is the "unfinished transition" state.
	policy := map[string]any{
		"confirm": true,
		"public_read": map[string]any{
			"fields":     []string{"id", "title", "published"},
			"where":      map[string]any{"published": true},
			"filterable": []string{"id", "price"},
			"sortable":   []string{"title", "price"},
		},
	}
	response = h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/collections/products/access", policy, withToken(admin))
	if response.Status != http.StatusOK {
		t.Fatalf("set policy: %s", response)
	}

	const path = "/_api/v1/collections/products"
	var page struct {
		Items []map[string]any `json:"items"`
	}
	// Sorting by the withdrawn field must be refused, not silently honoured.
	if status := h.publicJSON(t, slug, path+"?sort=price", &page); status != http.StatusBadRequest {
		t.Fatalf("sort by withdrawn field: status %d, want 400", status)
	}
	// Filtering by it must be refused as well.
	if status := h.publicJSON(t, slug, path+"?price=10", &page); status != http.StatusBadRequest {
		t.Fatalf("filter by withdrawn field: status %d, want 400", status)
	}
	// The still-public fields keep working.
	if status := h.publicJSON(t, slug, path+"?sort=title", &page); status != http.StatusOK || len(page.Items) != 1 {
		t.Fatalf("sort by public field: %d %+v", status, page)
	}
	for _, item := range page.Items {
		if _, leaked := item["price"]; leaked {
			t.Fatalf("withdrawn field leaked into the projection: %+v", item)
		}
	}
}
