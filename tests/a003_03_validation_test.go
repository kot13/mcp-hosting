package tests

import (
	"net/http"
	"strings"
	"testing"
)

// TestA003_03_FieldValidation covers types, decimal scale, required, unique,
// limits and batch atomicity (A003-03).
func TestA003_03_FieldValidation(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Validation", "validation-site")
	h.applySchema(admin, siteID, collectionSchema(""))

	cases := []struct {
		name    string
		record  map[string]any
		wantKey string
	}{
		{"missing required", map[string]any{"slug": "a"}, "field_required"},
		{"wrong type", map[string]any{"title": 42, "slug": "b"}, "invalid_type"},
		{"too long", map[string]any{"title": strings.Repeat("x", 201), "slug": "c"}, "max_length_exceeded"},
		{"negative integer", map[string]any{"title": "t", "slug": "d", "price_minor": -5}, "min_violation"},
		{"decimal scale", map[string]any{"title": "t", "slug": "e", "price": "1.234"}, "invalid_decimal_scale"},
		{"decimal garbage", map[string]any{"title": "t", "slug": "f", "price": "abc"}, "invalid_type"},
		{"bad datetime", map[string]any{"title": "t", "slug": "g", "released_at": "yesterday"}, "invalid_datetime"},
		{"json depth", map[string]any{"title": "t", "slug": "h", "meta": deepJSON(12)}, "json_too_deep"},
		{"unknown field", map[string]any{"title": "t", "slug": "i", "unknown": "x"}, "unknown_field"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			response := h.upsert(admin, siteID, "products", []map[string]any{testCase.record})
			if response.Status != http.StatusBadRequest {
				t.Fatalf("status = %d body=%s", response.Status, response)
			}
			if !errorDetailsMention(response, testCase.wantKey) {
				t.Fatalf("expected %q, got %s", testCase.wantKey, response)
			}
		})
	}

	// Decimal is canonicalised at the declared scale and returned as a string.
	created := h.upsert(admin, siteID, "products", []map[string]any{
		{"title": "Canonical", "slug": "canonical", "price": "7"},
	})
	if created.Status != http.StatusOK {
		t.Fatalf("create: %s", created)
	}
	var createdBody struct {
		Items []map[string]any `json:"items"`
	}
	created.decode(t, &createdBody)
	if createdBody.Items[0]["price"] != "7.00" {
		t.Fatalf("decimal canonicalisation = %v", createdBody.Items[0]["price"])
	}

	// Unique constraint.
	if duplicate := h.upsert(admin, siteID, "products", []map[string]any{
		product("Other title", "canonical", false),
	}); duplicate.Status != http.StatusConflict {
		t.Fatalf("duplicate slug status = %d body=%s", duplicate.Status, duplicate)
	}

	// Batch atomicity: one invalid record rolls the whole batch back.
	batch := h.upsert(admin, siteID, "products", []map[string]any{
		product("Batch One", "batch-one", false),
		{"title": "Broken", "slug": "batch-two", "price_minor": -1},
	})
	if batch.Status != http.StatusBadRequest {
		t.Fatalf("atomic batch status = %d body=%s", batch.Status, batch)
	}
	if list := h.listRecords(admin, siteID, "products", "?slug=batch-one"); list.Status != http.StatusOK {
		t.Fatalf("list: %s", list)
	} else {
		var body struct {
			Items []map[string]any `json:"items"`
		}
		list.decode(t, &body)
		if len(body.Items) != 0 {
			t.Fatalf("partial batch was committed: %+v", body.Items)
		}
	}

	// Batch limit.
	tooMany := make([]map[string]any, 101)
	for index := range tooMany {
		tooMany[index] = product("T", "slug-"+string(rune('a'+index%26))+strings.Repeat("x", index%3), false)
	}
	if response := h.upsert(admin, siteID, "products", tooMany); response.Status != http.StatusBadRequest {
		t.Fatalf("oversized batch status = %d", response.Status)
	}
}

// TestA003_03_RelationsAndReferentialIntegrity covers relation fields.
func TestA003_03_RelationsAndReferentialIntegrity(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Relations", "relations-site")

	schema := `{"schema_version":1,"collections":[
		{"name":"categories","fields":{"name":{"type":"string","required":true}},"access":{}},
		{"name":"items","fields":{
			"name":{"type":"string","required":true},
			"category":{"type":"relation","relation":"categories"}
		},"access":{}}
	]}`
	h.applySchema(admin, siteID, schema)

	created := h.upsert(admin, siteID, "categories", []map[string]any{{"name": "Bikes"}})
	if created.Status != http.StatusOK {
		t.Fatalf("create category: %s", created)
	}
	var body struct {
		Items []map[string]any `json:"items"`
	}
	created.decode(t, &body)
	categoryID, _ := body.Items[0]["id"].(string)

	if response := h.upsert(admin, siteID, "items", []map[string]any{
		{"name": "Valid", "category": categoryID},
	}); response.Status != http.StatusOK {
		t.Fatalf("valid relation rejected: %s", response)
	}
	invalid := h.upsert(admin, siteID, "items", []map[string]any{
		{"name": "Dangling", "category": "rec_missing"},
	})
	if invalid.Status < 400 {
		t.Fatalf("dangling relation accepted: %s", invalid)
	}

	// Deleting a referenced record is RESTRICTed.
	deletion := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/collections/categories/records:delete",
		map[string]any{"ids": []string{categoryID}, "confirm": true}, withToken(admin))
	if deletion.Status != http.StatusConflict {
		t.Fatalf("referenced delete status = %d body=%s", deletion.Status, deletion)
	}
}

// TestA003_03_SQLInjectionIsImpossible proves values never reach SQL text.
func TestA003_03_SQLInjectionIsImpossible(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Injection", "injection-site")
	h.applySchema(admin, siteID, collectionSchema(""))

	payloads := []string{
		`'; DROP TABLE c_products; --`,
		`" OR 1=1 --`,
		`%' OR published = 1 --`,
	}
	for _, payload := range payloads {
		if response := h.upsert(admin, siteID, "products", []map[string]any{
			product(payload, "slug-"+strings.ReplaceAll(payload[:3], "'", "x"), true),
		}); response.Status != http.StatusOK {
			t.Fatalf("payload %q rejected as a value: %s", payload, response)
		}
	}
	// The table still exists and filters with injection-looking values are just
	// values.
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if status := h.publicJSON(t, "injection-site", "/_api/v1/collections/products?slug=%27%20OR%201=1%20--", &page); status != http.StatusOK {
		t.Fatalf("injected filter status = %d", status)
	}
	if len(page.Items) != 0 {
		t.Fatalf("injection filter matched records: %+v", page.Items)
	}
	if list := h.listRecords(admin, siteID, "products", ""); list.Status != http.StatusOK {
		t.Fatalf("table missing after injection attempts: %s", list)
	}
}

// errorDetailsMention reports whether the error envelope mentions a code. The
// record-level codes live in details while the public code stays
// validation_failed.
func errorDetailsMention(response apiResponse, needle string) bool {
	if strings.Contains(string(response.Body), needle) {
		return true
	}
	return strings.Contains(response.errorCode(), needle)
}

func deepJSON(depth int) any {
	var value any = "leaf"
	for i := 0; i < depth; i++ {
		value = map[string]any{"n": value}
	}
	return value
}
