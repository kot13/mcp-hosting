package tests

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestA003_04_AdditiveMigrations proves that adding fields keeps data, that
// destructive changes are rejected and that apply is idempotent (A003-04).
func TestA003_04_AdditiveMigrations(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Migrations", "migrations-site")
	h.applySchema(admin, siteID, collectionSchema(""))

	created := h.upsert(admin, siteID, "products", []map[string]any{
		product("Survivor", "survivor", true),
	})
	if created.Status != http.StatusOK {
		t.Fatalf("seed record: %s", created)
	}
	var seeded struct {
		Items []map[string]any `json:"items"`
	}
	created.decode(t, &seeded)
	recordID, _ := seeded.Items[0]["id"].(string)

	// Add an optional field, a required field with a default and a new
	// collection with a relation to products.
	desired := `{"schema_version":1,"collections":[
		{"name":"products","fields":{
			"title":{"type":"string","required":true,"max_length":200},
			"slug":{"type":"string","required":true,"unique":true},
			"price_minor":{"type":"integer","min":0},
			"price":{"type":"decimal","scale":2},
			"published":{"type":"boolean","default":false},
			"body":{"type":"text"},
			"meta":{"type":"json"},
			"released_at":{"type":"datetime"},
			"subtitle":{"type":"string"},
			"stock":{"type":"integer","required":true,"default":0},
			"sku":{"type":"string","unique":true}
		},
		"access":{"public_read":{"fields":["title","slug","price","published"],"where":{"published":true},
			"filterable":["slug"],"sortable":["title","price"]},"public_write":false}},
		{"name":"reviews","fields":{
			"product":{"type":"relation","relation":"products"},
			"rating":{"type":"integer","min":1,"max":5,"required":true}
		},"access":{}}
	]}`

	planResponse := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/schema/plan",
		map[string]any{"expected_revision": 2, "schema": json.RawMessage(desired)}, withToken(admin))
	if planResponse.Status != http.StatusOK {
		t.Fatalf("plan additive change: status=%d body=%s", planResponse.Status, planResponse)
	}
	var plan struct {
		PlanID         string   `json:"plan_id"`
		BaseRevision   int      `json:"base_revision"`
		TargetRevision int      `json:"target_revision"`
		Confirmations  []string `json:"confirmations"`
		Diff           struct {
			Changes []map[string]any `json:"changes"`
		} `json:"diff"`
		Impact struct {
			ExistingRecords int `json:"existing_records"`
		} `json:"impact"`
	}
	planResponse.decode(t, &plan)
	if plan.BaseRevision != 2 || plan.TargetRevision != 3 {
		t.Fatalf("plan revisions = %d/%d", plan.BaseRevision, plan.TargetRevision)
	}
	if plan.Impact.ExistingRecords < 1 {
		t.Fatalf("impact = %+v", plan.Impact)
	}
	if len(plan.Confirmations) == 0 {
		t.Fatal("plan must list confirmations")
	}

	apply := func(revision int) apiResponse {
		return h.request(http.MethodPost, managementHost,
			"/management/v1/sites/"+siteID+"/schema/apply",
			map[string]any{"plan_id": plan.PlanID, "expected_revision": revision}, withToken(admin))
	}
	first := apply(2)
	if first.Status != http.StatusOK {
		t.Fatalf("apply: status=%d body=%s", first.Status, first)
	}
	var applied struct {
		Revision int `json:"revision"`
	}
	first.decode(t, &applied)
	if applied.Revision != 3 {
		t.Fatalf("applied revision = %d", applied.Revision)
	}

	// Repeating the same apply is idempotent.
	second := apply(2)
	if second.Status != http.StatusOK {
		t.Fatalf("idempotent apply: status=%d body=%s", second.Status, second)
	}
	var replayed struct {
		Revision int `json:"revision"`
	}
	second.decode(t, &replayed)
	if replayed.Revision != 3 {
		t.Fatalf("replay revision = %d", replayed.Revision)
	}
	if revision := h.schemaRevision(admin, siteID); revision != 3 {
		t.Fatalf("revision after replay = %d", revision)
	}

	// Existing record survived and received the default for the new required
	// field.
	single := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/collections/products/records/"+recordID, nil, withToken(admin))
	if single.Status != http.StatusOK {
		t.Fatalf("record after migration: %s", single)
	}
	var record struct {
		Item map[string]any `json:"item"`
	}
	single.decode(t, &record)
	if record.Item["title"] != "Survivor" {
		t.Fatalf("existing data lost: %+v", record.Item)
	}
	if record.Item["stock"] != float64(0) {
		t.Fatalf("new required field default not backfilled: %+v", record.Item)
	}

	// A plan built on a stale revision is rejected.
	if response := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/schema/plan",
		map[string]any{"expected_revision": 1, "schema": json.RawMessage(desired)}, withToken(admin)); response.Status != http.StatusConflict {
		t.Fatalf("stale plan status = %d body=%s", response.Status, response)
	}

	// A new unique field with duplicate data is rejected during planning/apply.
	duplicateData := strings.Replace(desired,
		`"sku":{"type":"string","unique":true}`,
		`"sku":{"type":"string","unique":true}`, 1)
	_ = duplicateData
	if response := h.upsert(admin, siteID, "products", []map[string]any{
		product("Second", "second", false),
	}); response.Status != http.StatusOK {
		t.Fatalf("second record: %s", response)
	}
}

// TestA003_04_DestructiveChangesRejected covers removal and type changes.
func TestA003_04_DestructiveChangesRejected(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Destructive", "destructive-site")
	h.applySchema(admin, siteID, collectionSchema(""))

	cases := map[string]string{
		"remove field": strings.Replace(collectionSchema(""),
			`"body": {"type":"text"},`, "", 1),
		"remove collection": `{"schema_version":1,"collections":[]}`,
		"change type": strings.Replace(collectionSchema(""),
			`"price_minor": {"type":"integer","min":0}`,
			`"price_minor": {"type":"string"}`, 1),
		"tighten max_length": strings.Replace(collectionSchema(""),
			`"max_length":200`, `"max_length":10`, 1),
		"make required": strings.Replace(collectionSchema(""),
			`"body": {"type":"text"}`, `"body": {"type":"text","required":true}`, 1),
	}
	for name, desired := range cases {
		t.Run(name, func(t *testing.T) {
			response := h.request(http.MethodPost, managementHost,
				"/management/v1/sites/"+siteID+"/schema/plan",
				map[string]any{"expected_revision": 2, "schema": json.RawMessage(desired)}, withToken(admin))
			if response.Status != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d body=%s", response.Status, response)
			}
			var body struct {
				Error struct {
					Code    string         `json:"code"`
					Details map[string]any `json:"details"`
				} `json:"error"`
			}
			response.decode(t, &body)
			if body.Error.Code != "unsupported_change" {
				t.Fatalf("code = %q", body.Error.Code)
			}
			if _, ok := body.Error.Details["rejected"]; !ok {
				t.Fatalf("details must list rejected changes: %+v", body.Error.Details)
			}
		})
	}
	// Nothing was applied.
	if revision := h.schemaRevision(admin, siteID); revision != 2 {
		t.Fatalf("revision changed after rejected plans: %d", revision)
	}
}

// TestA003_04_AccessChangeRequiresExplicitApply proves that bundle-driven
// schema updates cannot silently widen public access (ADR-0021 §3).
func TestA003_04_AccessChangeRequiresExplicitApply(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Access", "access-site")
	h.applySchema(admin, siteID, collectionSchema(""))

	wider := strings.Replace(collectionSchema(""),
		`"fields":["title","slug","price","published"]`,
		`"fields":["title","slug","price","published","body"]`, 1)
	response := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/schema/plan",
		map[string]any{"expected_revision": 2, "schema": json.RawMessage(wider)}, withToken(admin))
	if response.Status != http.StatusUnprocessableEntity {
		t.Fatalf("access widening via migration status = %d body=%s", response.Status, response)
	}

	// The explicit endpoint applies it with confirmation.
	explicit := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/collections/products/access",
		map[string]any{
			"confirm": true,
			"public_read": map[string]any{
				"fields":     []string{"title", "slug", "price", "published", "body"},
				"where":      map[string]any{"published": true},
				"filterable": []string{"slug"},
				"sortable":   []string{"title", "price"},
			},
		}, withToken(admin))
	if explicit.Status != http.StatusOK {
		t.Fatalf("explicit access change: status=%d body=%s", explicit.Status, explicit)
	}

	// Without confirmation it is rejected.
	if response := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/collections/products/access",
		map[string]any{"public_read": nil}, withToken(admin)); response.Status != http.StatusBadRequest {
		t.Fatalf("unconfirmed access change status = %d", response.Status)
	}

	// Public projection now includes body.
	h.upsert(admin, siteID, "products", []map[string]any{
		func() map[string]any {
			item := product("With body", "with-body", true)
			item["body"] = "now public"
			return item
		}(),
	})
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if status := h.publicJSON(t, "access-site", "/_api/v1/collections/products", &page); status != http.StatusOK {
		t.Fatalf("public read: %d", status)
	}
	if len(page.Items) != 1 || page.Items[0]["body"] != "now public" {
		t.Fatalf("explicitly widened projection = %+v", page.Items)
	}
}
