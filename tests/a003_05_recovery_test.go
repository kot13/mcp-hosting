package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"mcp-hosting/internal/platform/app"
)

// TestA003_05_CrashBetweenSchemaAndPublish proves that a crash after schema
// application but before release activation neither loses data nor widens
// public access (A003-05, ADR-0018 §8).
func TestA003_05_CrashBetweenSchemaAndPublish(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Crash Data", "crash-data")
	h.deployBundle(admin, siteID, zipFixture(t, "plain"))

	// Stage the schema and a record through the management API: this is the
	// normal path and must become visible immediately.
	h.applySchema(admin, siteID, collectionSchema(""))
	if response := h.upsert(admin, siteID, "products", []map[string]any{
		product("Before crash", "before-crash", true),
	}); response.Status != http.StatusOK {
		t.Fatalf("seed: %s", response)
	}
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if status := h.publicJSON(t, "crash-data", "/_api/v1/collections/products", &page); status != http.StatusOK {
		t.Fatalf("baseline public read: %d", status)
	}

	// Simulate a bundle that applied schema but never activated: a pending
	// journal row with the previous snapshot must hide the new collection.
	handle, err := h.app.SiteDB.Acquire(context.Background(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	baseSchema := `{"schema_version":1,"collections":[]}`
	steps, _ := json.Marshal(map[string]any{
		"base_schema":     json.RawMessage(baseSchema),
		"target_schema":   json.RawMessage(collectionSchema("")),
		"base_revision":   1,
		"target_revision": 2,
	})
	if _, err := handle.DB.ExecContext(context.Background(),
		`INSERT INTO _journal (id, release_id, base_revision, target_revision, state, steps, updated_at)
		 VALUES ('jnl_crash', 'dep_crash', 1, 2, 'schema_applied', ?, ?)`,
		string(steps), "2026-11-25T00:00:00.000Z"); err != nil {
		t.Fatal(err)
	}
	handle.Release()

	// The public API must serve the pre-transition snapshot: the collection is
	// invisible while the transition is unfinished.
	if hidden := h.publicGet("crash-data", "/_api/v1/collections/products"); hidden.Status != http.StatusNotFound {
		t.Fatalf("pending transition widened access: %d %s", hidden.Status, hidden)
	}

	// Restart: recovery keeps the data and does not publish the incomplete
	// transition.
	beforeRevision := h.schemaRevision(admin, siteID)
	h.restart()
	if hidden := h.publicGet("crash-data", "/_api/v1/collections/products"); hidden.Status != http.StatusNotFound {
		t.Fatalf("after restart the incomplete transition is public: %d", hidden.Status)
	}
	// Management still sees the data: nothing was deleted.
	if list := h.listRecords(admin, siteID, "products", ""); list.Status != http.StatusOK {
		t.Fatalf("data lost after crash: %s", list)
	}
	if afterRevision := h.schemaRevision(admin, siteID); afterRevision != beforeRevision {
		t.Fatalf("revision changed by recovery: %d -> %d", beforeRevision, afterRevision)
	}
}

// TestA003_05_AbandonRestoresPublicView proves that abandoning a transition
// returns the effective schema to the previous snapshot without losing rows.
func TestA003_05_AbandonRestoresPublicView(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Abandon", "abandon-site")

	before := collectionSchema("")
	h.applySchema(admin, siteID, before)
	if response := h.upsert(admin, siteID, "products", []map[string]any{
		product("Kept", "kept", true),
	}); response.Status != http.StatusOK {
		t.Fatalf("seed: %s", response)
	}

	if err := h.app.Content.ApplyBundleSchema(context.Background(), siteID, "dep_interrupted",
		[]byte(collectionSchema(`,
			{"name":"reviews","fields":{"rating":{"type":"integer","required":true}},"access":{
				"public_read":{"fields":["rating"],"sortable":["rating"]}}}`))); err != nil {
		t.Fatalf("apply bundle schema: %v", err)
	}
	// New collection is hidden until release activation.
	if status := h.publicGet("abandon-site", "/_api/v1/collections/reviews").Status; status != http.StatusNotFound {
		t.Fatalf("unactivated collection visible: %d", status)
	}

	if err := h.app.Content.AbandonSchemaTransition(context.Background(), siteID, "dep_interrupted"); err != nil {
		t.Fatalf("abandon: %v", err)
	}
	var schema struct {
		Revision    int `json:"revision"`
		Collections []struct {
			Name string `json:"name"`
		} `json:"collections"`
	}
	if response := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteID+"/schema", nil, withToken(admin)); response.Status != http.StatusOK {
		t.Fatalf("read schema: %s", response)
	} else {
		response.decode(t, &schema)
	}
	// A rollback is a new revision, never a rewind: reusing the old number made
	// stale plans look current (review P1).
	if schema.Revision <= 3 {
		t.Fatalf("abandon must move the revision forward, got %d", schema.Revision)
	}
	for _, collection := range schema.Collections {
		if collection.Name == "reviews" {
			t.Fatal("abandoned collection is still effective")
		}
	}
	// Original data intact.
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if status := h.publicJSON(t, "abandon-site", "/_api/v1/collections/products", &page); status != http.StatusOK || len(page.Items) != 1 {
		t.Fatalf("data after abandon: status=%d items=%+v", status, page.Items)
	}
}

// TestA003_05_RollbackKeepsDataAndAccess proves that a frontend rollback does
// not delete records or change the access policy (FR-047).
func TestA003_05_RollbackKeepsDataAndAccess(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Rollback Data", "rollback-data")
	firstDeployment, _ := h.deployBundle(admin, siteID, zipFixture(t, "plain"))
	secondDeployment, _ := h.deployBundle(admin, siteID, zipFixture(t, "vite"))
	first := firstDeployment.ID
	second := secondDeployment.ID
	h.applySchema(admin, siteID, collectionSchema(""))
	if response := h.upsert(admin, siteID, "products", []map[string]any{
		product("Survives rollback", "survives", true),
	}); response.Status != http.StatusOK {
		t.Fatalf("seed: %s", response)
	}
	revisionBefore := h.schemaRevision(admin, siteID)

	rollback := h.rollbackDeployment(admin, siteID, first, second)
	if rollback.Status != http.StatusOK {
		t.Fatalf("rollback release: %s", rollback)
	}
	if revision := h.schemaRevision(admin, siteID); revision != revisionBefore {
		t.Fatalf("rollback changed the schema revision: %d -> %d", revisionBefore, revision)
	}
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if status := h.publicJSON(t, "rollback-data", "/_api/v1/collections/products", &page); status != http.StatusOK || len(page.Items) != 1 {
		t.Fatalf("data after release rollback: status=%d items=%+v", status, page.Items)
	}
}

// TestA003_05_BundleSchemaConflictRejectsPublication proves the validate step
// refuses an incompatible declaration (ADR-0021 §2).
func TestA003_05_BundleSchemaConflictRejectsPublication(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Conflict", "conflict-site")
	h.applySchema(admin, siteID, collectionSchema(""))

	// A bundle whose declaration drops a field is destructive.
	conflicting := bundleWithSchema(t, collectionSchema(""), `{"schema_version":1,"collections":[
		{"name":"products","fields":{"title":{"type":"string","required":true}},"access":{}}
	]}`)
	prepared := h.prepareAndUpload(admin, siteID, conflicting)
	validated := h.validateDeployment(admin, siteID, prepared)
	if validated.Status == http.StatusOK {
		var body struct {
			Validation struct {
				Valid bool `json:"valid"`
			} `json:"validation"`
		}
		validated.decode(t, &body)
		if body.Validation.Valid {
			t.Fatalf("conflicting bundle validated: %s", validated)
		}
	}
	if state := h.getDeployment(admin, siteID, prepared).State; state == "ready" || state == "active" {
		t.Fatalf("conflicting deployment state = %s (validate=%s)", state, validated)
	}
}

// TestA003_05_SiteDBOpenFailureKeepsSiteServing proves a data-plane outage does
// not break static serving.
func TestA003_05_SiteDBOpenFailureKeepsSiteServing(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Data Outage", "data-outage")
	h.deployBundle(admin, siteID, zipFixture(t, "plain"))
	h.applySchema(admin, siteID, collectionSchema(""))

	// Point the manager at a directory that cannot be created.
	h.app.SiteDB.Close()
	if status := h.publicGet("data-outage", "/_api/v1/collections/products").Status; status == http.StatusOK {
		t.Fatal("data API served after the site database manager was closed")
	}
	// Static serving is unaffected.
	if response := h.publicGet("data-outage", "/"); response.Status != http.StatusOK {
		t.Fatalf("static site broke with the data plane down: %d", response.Status)
	}
}

// TestA003_05_CLIStartupDoesNotTouchSiteData proves offline commands skip data
// recovery as well.
func TestA003_05_CLIStartupDoesNotTouchSiteData(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "CLI Data", "cli-data")
	h.applySchema(admin, siteID, collectionSchema(""))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cliApp, err := app.Open(ctx, h.cfg, app.Options{SkipRecovery: true, Now: time.Now, Logger: discardLogger()})
	if err != nil {
		t.Fatalf("open CLI app: %v", err)
	}
	if err := cliApp.Close(); err != nil {
		t.Fatalf("close CLI app: %v", err)
	}
	if revision := h.schemaRevision(admin, siteID); revision != 2 {
		t.Fatalf("offline start changed the revision: %d", revision)
	}
}

// TestA003_05_BundleCarriesSchema proves the normal bundle path: a declaration
// travels in the archive, is applied on validate and becomes public on publish.
func TestA003_05_BundleCarriesSchema(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Bundle Schema", "bundle-schema")
	data := bundleWithSchema(t, "", collectionSchema(""))

	if response := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/collections/products/records", nil, withToken(admin)); response.Status != http.StatusNotFound {
		t.Fatalf("collection exists before any bundle: %d", response.Status)
	}
	deploymentID := h.prepareAndUpload(admin, siteID, data)
	validated := h.validateDeployment(admin, siteID, deploymentID)
	if validated.Status != http.StatusOK {
		t.Fatalf("validate bundle with schema: %s", validated)
	}
	// Schema is applied but hidden until the release is active.
	if status := h.publicGet("bundle-schema", "/_api/v1/collections/products").Status; status != http.StatusNotFound {
		t.Fatalf("schema became public before publish: %d", status)
	}

	published := h.publishDeployment(admin, siteID, deploymentID, "")
	if published.Status != http.StatusOK {
		t.Fatalf("publish: %s", published)
	}
	if status := h.publicGet("bundle-schema", "/_api/v1/collections/products").Status; status != http.StatusOK {
		t.Fatalf("published schema not public: %d", status)
	}
	if response := h.upsert(admin, siteID, "products", []map[string]any{
		product("From bundle", "from-bundle", true),
	}); response.Status != http.StatusOK {
		t.Fatalf("write to bundle collection: %s", response)
	}

	// A later bundle without backend keeps the schema and the data.
	plain := bundleWithSchema(t, "", `{"schema_version":1,"collections":[]}`)
	_ = plain
	second, _ := h.deployBundle(admin, siteID, zipFixture(t, "vite"))
	_ = second
	if revision := h.schemaRevision(admin, siteID); revision == 0 {
		t.Fatal("schema revision lost")
	}
	if list := h.listRecords(admin, siteID, "products", ""); list.Status != http.StatusOK {
		t.Fatalf("records lost: %s", list)
	}
}

// Review P1: an access change committed while a schema journal is open must
// survive aborting that publish. Abandon wrote the journal's base schema
// wholesale, silently reverting a SetAccess that the operator had already
// committed (and that the read path already honoured).
func TestA003_05_AbandonKeepsLaterAccessChange(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	const slug = "abandon-access"
	siteID := h.newSite(admin, "Abandon Access", slug)
	h.applySchema(admin, siteID, collectionSchema(""))
	if response := h.upsert(admin, siteID, "products", []map[string]any{
		product("Visible", "visible", true),
	}); response.Status != http.StatusOK {
		t.Fatalf("seed: %s", response)
	}

	// A publish opens a schema journal and leaves it unfinished.
	if err := h.app.Content.ApplyBundleSchema(context.Background(), siteID, "dep_interrupted",
		[]byte(collectionSchema(`,
			{"name":"reviews","fields":{"rating":{"type":"integer","required":true}},"access":{
				"public_read":{"fields":["rating"],"sortable":["rating"]}}}`))); err != nil {
		t.Fatalf("apply bundle schema: %v", err)
	}
	// The operator withdraws public access for products while it is open.
	response := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/collections/products/access",
		map[string]any{"confirm": true, "public_read": nil}, withToken(admin))
	if response.Status != http.StatusOK {
		t.Fatalf("set access: %s", response)
	}
	if status := h.publicGet(slug, "/_api/v1/collections/products").Status; status != http.StatusNotFound {
		t.Fatalf("products must be private after the revocation: %d", status)
	}

	// The publish fails and is abandoned.
	if err := h.app.Content.AbandonSchemaTransition(context.Background(), siteID, "dep_interrupted"); err != nil {
		t.Fatalf("abandon: %v", err)
	}

	// The revocation must survive: abandoning a schema change is not a way to
	// resurrect a policy the operator withdrew.
	if status := h.publicGet(slug, "/_api/v1/collections/products").Status; status != http.StatusNotFound {
		t.Fatalf("abandon restored a revoked access policy: %d", status)
	}
}

// Review P1: a plan built before an aborted publish must not re-apply a
// withdrawn access policy. Abandon restores the pre-transition revision number,
// so a plan's base revision matched again and applying it wrote the plan's
// declaration — including the ACL as it was when the plan was made.
func TestA003_05_StalePlanCannotRestoreRevokedAccess(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	const slug = "stale-plan"
	siteID := h.newSite(admin, "Stale Plan", slug)
	h.applySchema(admin, siteID, collectionSchema(""))
	if response := h.upsert(admin, siteID, "products", []map[string]any{
		product("Visible", "visible", true),
	}); response.Status != http.StatusOK {
		t.Fatalf("seed: %s", response)
	}

	// A plan built on the current revision, made while products are public.
	planning := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/schema/plan",
		map[string]any{"schema": json.RawMessage(collectionSchema(`,
			{"name":"reviews","fields":{"rating":{"type":"integer","required":true}},"access":{}}`))},
		withToken(admin))
	if planning.Status != http.StatusOK {
		t.Fatalf("plan: %s", planning)
	}
	var planned struct {
		PlanID       string `json:"plan_id"`
		BaseRevision int    `json:"base_revision"`
	}
	planning.decode(t, &planned)
	if planned.PlanID == "" {
		t.Fatalf("no plan id: %s", planning)
	}

	// A publish opens a journal, then fails and is abandoned: the revision
	// number returns to the plan's base revision.
	if err := h.app.Content.ApplyBundleSchema(context.Background(), siteID, "dep_failed",
		[]byte(collectionSchema(`,
			{"name":"reviews","fields":{"rating":{"type":"integer","required":true}},"access":{
				"public_read":{"fields":["rating"],"sortable":["rating"]}}}`))); err != nil {
		t.Fatalf("apply bundle schema: %v", err)
	}
	revoke := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/collections/products/access",
		map[string]any{"confirm": true, "public_read": nil}, withToken(admin))
	if revoke.Status != http.StatusOK {
		t.Fatalf("revoke: %s", revoke)
	}
	if err := h.app.Content.AbandonSchemaTransition(context.Background(), siteID, "dep_failed"); err != nil {
		t.Fatalf("abandon: %v", err)
	}
	if status := h.publicGet(slug, "/_api/v1/collections/products").Status; status != http.StatusNotFound {
		t.Fatalf("revocation must hold after abandon: %d", status)
	}

	// Applying the stale plan must not quietly restore public access.
	applied := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/schema/apply",
		map[string]any{"plan_id": planned.PlanID, "expected_revision": planned.BaseRevision}, withToken(admin))
	if applied.Status == http.StatusOK {
		if status := h.publicGet(slug, "/_api/v1/collections/products").Status; status != http.StatusNotFound {
			t.Fatalf("a stale plan restored revoked access: %d", status)
		}
	}
	// Either it is rejected as stale or it applies without touching access; both
	// keep the revocation. Only silent restoration is a defect.
	if applied.Status >= http.StatusInternalServerError {
		t.Fatalf("stale plan produced a server error: %s", applied)
	}
}

// Review P1: a schema change must not be applied while a publish owns the
// schema. Abort restores the pre-publish structure, so a change committed in
// the meantime would be erased — and an access policy referencing a column
// from it would be left dangling.
func TestA003_05_SchemaApplyIsRefusedWhilePublishIsOpen(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	const slug = "concurrent-schema"
	siteID := h.newSite(admin, "Concurrent Schema", slug)
	h.applySchema(admin, siteID, collectionSchema(""))
	if response := h.upsert(admin, siteID, []string{"products"}[0], []map[string]any{
		product("Kept", "kept", true),
	}); response.Status != http.StatusOK {
		t.Fatalf("seed: %s", response)
	}

	// A publish opens a schema journal and does not finish.
	if err := h.app.Content.ApplyBundleSchema(context.Background(), siteID, "dep_aborted",
		[]byte(collectionSchema(`,
			{"name":"reviews","fields":{"rating":{"type":"integer","required":true}},"access":{}}`))); err != nil {
		t.Fatalf("open journal: %v", err)
	}

	// The operator plans an additive change of their own on top of what is live.
	desired := liveSchemaWithField(t, h, siteID, "products", "subtitle",
		map[string]any{"type": "string", "max_length": 120})
	var planned struct {
		PlanID       string `json:"plan_id"`
		BaseRevision int    `json:"base_revision"`
	}
	planning := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/schema/plan",
		map[string]any{"schema": json.RawMessage(desired)}, withToken(admin))
	if planning.Status != http.StatusOK {
		t.Fatalf("plan: %s", planning)
	}
	planning.decode(t, &planned)

	// Applying it now would be undone by the pending rollback: refuse it.
	applied := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/schema/apply",
		map[string]any{"plan_id": planned.PlanID, "expected_revision": planned.BaseRevision}, withToken(admin))
	if applied.Status != http.StatusConflict {
		t.Fatalf("apply during an open publish: want 409, got %s", applied)
	}

	// After the publish is abandoned the change can be applied and sticks.
	if err := h.app.Content.AbandonSchemaTransition(context.Background(), siteID, "dep_aborted"); err != nil {
		t.Fatalf("abandon: %v", err)
	}
	var replanned struct {
		PlanID       string `json:"plan_id"`
		BaseRevision int    `json:"base_revision"`
	}
	retry := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/schema/plan",
		map[string]any{"schema": json.RawMessage(liveSchemaWithField(t, h, siteID, "products", "subtitle",
			map[string]any{"type": "string", "max_length": 120}))}, withToken(admin))
	if retry.Status != http.StatusOK {
		t.Fatalf("re-plan: %s", retry)
	}
	retry.decode(t, &replanned)
	if applied = h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/schema/apply",
		map[string]any{"plan_id": replanned.PlanID, "expected_revision": replanned.BaseRevision}, withToken(admin)); applied.Status != http.StatusOK {
		t.Fatalf("apply after abandon: %s", applied)
	}
	if !liveSchemaHasField(t, h, siteID, "products", "subtitle") {
		t.Fatal("the confirmed change did not survive")
	}
}

// liveSchemaWithField returns the live schema with one field added.
func liveSchemaWithField(t *testing.T, h *harness, siteID, collection, field string, declaration map[string]any) string {
	t.Helper()
	handle, err := h.app.SiteDB.Acquire(context.Background(), siteID)
	if err != nil {
		t.Fatalf("acquire site db: %v", err)
	}
	defer handle.Release()
	var stored string
	if err := handle.DB.QueryRowContext(context.Background(),
		`SELECT collections_json FROM _schema WHERE id = 1`).Scan(&stored); err != nil {
		t.Fatalf("read schema: %v", err)
	}
	var doc struct {
		Collections []map[string]any `json:"collections"`
	}
	if err := json.Unmarshal([]byte(stored), &doc); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	for _, entry := range doc.Collections {
		if entry["name"] != collection {
			continue
		}
		entry["fields"].(map[string]any)[field] = declaration
	}
	encoded, err := json.Marshal(map[string]any{"schema_version": 1, "collections": doc.Collections})
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// liveSchemaHasField reports whether the live schema declares a field.
func liveSchemaHasField(t *testing.T, h *harness, siteID, collection, field string) bool {
	t.Helper()
	handle, err := h.app.SiteDB.Acquire(context.Background(), siteID)
	if err != nil {
		t.Fatalf("acquire site db: %v", err)
	}
	defer handle.Release()
	var stored string
	if err := handle.DB.QueryRowContext(context.Background(),
		`SELECT collections_json FROM _schema WHERE id = 1`).Scan(&stored); err != nil {
		t.Fatalf("read schema: %v", err)
	}
	var doc struct {
		Collections []struct {
			Name   string                     `json:"name"`
			Fields map[string]json.RawMessage `json:"fields"`
		} `json:"collections"`
	}
	if err := json.Unmarshal([]byte(stored), &doc); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	for _, entry := range doc.Collections {
		if entry.Name == collection {
			_, ok := entry.Fields[field]
			return ok
		}
	}
	return false
}

// Review P1: an ACL confirmed while a publish's journal is open must be valid
// against the schema that survives abandonment. Validation looked only at the
// temporary schema, so a predicate on a field introduced by that publish was
// accepted; the abort then removed the field and kept the predicate, leaving
// the collection answering 404 for good.
func TestA003_05_AccessCannotReferenceAnAbortedPublishField(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	const slug = "acl-abort"
	siteID := h.newSite(admin, "ACL Abort", slug)
	h.applySchema(admin, siteID, collectionSchema(""))
	if response := h.upsert(admin, siteID, "products", []map[string]any{
		product("Visible", "visible", true),
	}); response.Status != http.StatusOK {
		t.Fatalf("seed: %s", response)
	}

	// The publish in flight adds `featured` to products and is never activated.
	desired := liveSchemaWithField(t, h, siteID, "products", "featured",
		map[string]any{"type": "boolean", "default": false})
	if err := h.app.Content.ApplyBundleSchema(context.Background(), siteID, "dep_aborted", []byte(desired)); err != nil {
		t.Fatalf("open journal: %v", err)
	}

	// The operator restricts public reads to a predicate on that field.
	restricted := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/collections/products/access",
		map[string]any{"confirm": true, "public_read": map[string]any{
			"fields": []string{"title", "slug"}, "where": map[string]any{"featured": true},
		}}, withToken(admin))
	if restricted.Status == http.StatusOK {
		t.Fatalf("an access policy on a pending-publish field was accepted: %s", restricted)
	}

	// The publish is abandoned; the collection must still be readable.
	if err := h.app.Content.AbandonSchemaTransition(context.Background(), siteID, "dep_aborted"); err != nil {
		t.Fatalf("abandon: %v", err)
	}
	if status := h.publicGet(slug, "/_api/v1/collections/products").Status; status == http.StatusNotFound {
		t.Fatal("the public collection answers 404 after the abort")
	}
}

// Review P1: a journal left open by a FAILED deployment must not block schema
// changes forever. Recovery skips failed deployments, so nothing completed it.
func TestA003_05_OrphanJournalIsSweptOnStartup(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Orphan Journal", "orphan-journal")
	h.applySchema(admin, siteID, collectionSchema(""))

	// A publish opened its journal and then failed: the deployment is terminal.
	if err := h.app.Content.ApplyBundleSchema(context.Background(), siteID, "dep_orphan",
		[]byte(collectionSchema(`,
			{"name":"reviews","fields":{"rating":{"type":"integer","required":true}},"access":{}}`))); err != nil {
		t.Fatalf("open journal: %v", err)
	}
	if _, err := h.cfgStore().ExecContext(context.Background(),
		`INSERT INTO deployments (id, site_id, state, requested_size_bytes, requested_sha256,
		    uploaded_size_bytes, uploaded_sha256, upload_max_bytes, bundle_path, created_at, updated_at,
		    manifest_name, last_step, error_code)
		 VALUES ('dep_orphan', ?, 'failed', 10, 'x', 10, 'x', 1048576, '', '2026-11-25T00:00:00.000Z',
		    '2026-11-25T00:00:00.000Z', 'manifest.json', 'failed', 'interrupted')`, siteID); err != nil {
		t.Fatal(err)
	}

	// A restart sweeps it, and schema changes work again.
	h.restart()
	var planned struct {
		PlanID       string `json:"plan_id"`
		BaseRevision int    `json:"base_revision"`
	}
	planning := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/schema/plan",
		map[string]any{"schema": json.RawMessage(liveSchemaWithField(t, h, siteID, "products", "subtitle",
			map[string]any{"type": "string", "max_length": 120}))}, withToken(admin))
	if planning.Status != http.StatusOK {
		t.Fatalf("plan: %s", planning)
	}
	planning.decode(t, &planned)
	if applied := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/schema/apply",
		map[string]any{"plan_id": planned.PlanID, "expected_revision": planned.BaseRevision}, withToken(admin)); applied.Status != http.StatusOK {
		t.Fatalf("schema change still blocked after recovery swept the failed deployment's journal: %s", applied)
	}
}

// Review P1: the journal sweep must not depend on how many deployments a site
// has. It used to look only at the 200 newest rows, so a journal whose
// deployment fell outside that window was never visited and schema/apply kept
// answering 409.
func TestA003_05_SweepFindsJournalOutsideDeploymentWindow(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Deep Journal", "deep-journal")
	h.applySchema(admin, siteID, collectionSchema(""))

	// An old failed deployment with an open journal.
	if err := h.app.Content.ApplyBundleSchema(context.Background(), siteID, "dep_deep",
		[]byte(collectionSchema(`,
			{"name":"reviews","fields":{"rating":{"type":"integer","required":true}},"access":{}}`))); err != nil {
		t.Fatalf("open journal: %v", err)
	}
	if _, err := h.cfgStore().ExecContext(context.Background(),
		`INSERT INTO deployments (id, site_id, state, requested_size_bytes, requested_sha256,
		    uploaded_size_bytes, uploaded_sha256, upload_max_bytes, bundle_path, created_at, updated_at,
		    manifest_name, last_step, error_code)
		 VALUES ('dep_deep', ?, 'failed', 10, 'x', 10, 'x', 1048576, '', '2020-01-01T00:00:00.000Z',
		    '2020-01-01T00:00:00.000Z', 'manifest.json', 'failed', 'interrupted')`, siteID); err != nil {
		t.Fatal(err)
	}
	// Push it out of any recent page of deployments.
	for i := 0; i < 250; i++ {
		if _, err := h.cfgStore().ExecContext(context.Background(),
			`INSERT INTO deployments (id, site_id, state, requested_size_bytes, requested_sha256,
			    uploaded_size_bytes, uploaded_sha256, upload_max_bytes, bundle_path, created_at, updated_at,
			    manifest_name, last_step, error_code)
			 VALUES (?, ?, 'failed', 10, 'x', 10, 'x', 1048576, '', '2026-01-02T00:00:00.000Z',
			    '2026-01-02T00:00:00.000Z', 'manifest.json', 'failed', 'test')`,
			"dep_filler_"+strconv.Itoa(i), siteID); err != nil {
			t.Fatal(err)
		}
	}

	h.restart()

	var planned struct {
		PlanID       string `json:"plan_id"`
		BaseRevision int    `json:"base_revision"`
	}
	planning := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/schema/plan",
		map[string]any{"schema": json.RawMessage(liveSchemaWithField(t, h, siteID, "products", "subtitle",
			map[string]any{"type": "string", "max_length": 120}))}, withToken(admin))
	if planning.Status != http.StatusOK {
		t.Fatalf("plan: %s", planning)
	}
	planning.decode(t, &planned)
	if applied := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/schema/apply",
		map[string]any{"plan_id": planned.PlanID, "expected_revision": planned.BaseRevision}, withToken(admin)); applied.Status != http.StatusOK {
		t.Fatalf("schema change blocked by a journal outside the deployment window: %s", applied)
	}
}

// Review P1: only one schema transition may be open per site. ApplyBundleSchema
// accepted a second one on top of an unfinished first, and a later abort of the
// FIRST transition restored its base schema — wiping the changes of a release
// that had already been activated in between.
func TestA003_05_SecondTransitionIsRefusedWhileOneIsOpen(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "One Transition", "one-transition")
	h.applySchema(admin, siteID, collectionSchema(""))

	// First publish opens its journal.
	first := liveSchemaWithField(t, h, siteID, "products", "featured",
		map[string]any{"type": "boolean", "default": false})
	if err := h.app.Content.ApplyBundleSchema(context.Background(), siteID, "dep_first", []byte(first)); err != nil {
		t.Fatalf("first transition: %v", err)
	}
	// A second publish must not stack another migration on top of it.
	second := liveSchemaWithField(t, h, siteID, "products", "weight",
		map[string]any{"type": "integer", "min": 0})
	if err := h.app.Content.ApplyBundleSchema(context.Background(), siteID, "dep_second", []byte(second)); err == nil {
		t.Fatal("a second schema transition was accepted while the first is open")
	}
}

// Review P1: when the switch DID commit before the crash, the restart must
// complete the journal rather than abandon it.
func TestA003_05_RestartCompletesJournalOfSwitchedRelease(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Switched", "switched-release")
	h.applySchema(admin, siteID, collectionSchema(""))

	if err := h.app.Content.ApplyBundleSchema(context.Background(), siteID, "dep_switched",
		[]byte(collectionSchema(`,
			{"name":"reviews","fields":{"rating":{"type":"integer","required":true}},"access":{"public_read":{"fields":["rating"]}}}`))); err != nil {
		t.Fatalf("open journal: %v", err)
	}
	// The crash happened after the switch: the site points at this release.
	if _, err := h.cfgStore().ExecContext(context.Background(),
		`INSERT INTO deployments (id, site_id, state, requested_size_bytes, requested_sha256,
		    uploaded_size_bytes, uploaded_sha256, upload_max_bytes, bundle_path, created_at, updated_at,
		    manifest_name, last_step)
		 VALUES ('dep_switched', ?, 'active', 10, 'x', 10, 'x', 1048576, '', '2026-01-02T00:00:00.000Z',
		    '2026-01-02T00:00:00.000Z', 'manifest.json', 'active')`, siteID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.cfgStore().ExecContext(context.Background(),
		`UPDATE sites SET active_deployment_id = 'dep_switched' WHERE id = ?`, siteID); err != nil {
		t.Fatal(err)
	}
	if got := h.publicGet("switched-release", "/_api/v1/collections/reviews"); got.Status != http.StatusOK {
		t.Fatalf("committed release still sees pre-publish schema: %s", got)
	}

	h.restart()

	open, err := h.app.Content.OpenSchemaJournals(context.Background(), siteID)
	if err != nil {
		t.Fatalf("list journals: %v", err)
	}
	if len(open) != 0 {
		t.Fatalf("the journal was not completed after the committed switch: %v", open)
	}
	// The activated schema, including its collection, is effective.
	if !liveSchemaHasField(t, h, siteID, "reviews", "rating") {
		t.Fatal("the switched release's schema was not applied after restart")
	}
}

// Review P1: public forms must follow the active release. Forms were stored as
// one row written BEFORE the release switch, so a rollback rejected with 409
// still replaced them with the target release's declaration while the active
// release stayed in place.
func TestA003_05_RejectedRollbackDoesNotChangeForms(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	const slug = "forms-pointer"
	siteID := h.newSite(admin, "Forms Pointer", slug)

	// First release: form v1.
	first, _ := h.deployBundle(admin, siteID, demoBundle(t, demoForms))
	// Second release: form v2.
	second, _ := h.deployBundle(admin, siteID, demoBundle(t, strings.Replace(demoForms, `"name": "demo_request"`, `"name": "demo_request_v2"`, 1)))

	active := h.activeDeployment(admin, siteID)
	if active == "" {
		t.Fatal("no active deployment")
	}
	// A rollback of the FIRST release with a stale expected_active is rejected.
	if response := h.rollbackDeployment(admin, siteID, first.ID, "dep_stale_pointer"); response.Status != http.StatusConflict {
		t.Fatalf("rollback with a stale expected active: want 409, got %s", response)
	}
	// The active release did not change...
	if current := h.activeDeployment(admin, siteID); current != second.ID {
		t.Fatalf("active deployment changed: %s -> %s", second.ID, current)
	}
	// ...so the public forms must not have changed either.
	response := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteID+"/forms", nil, withToken(admin))
	if response.Status != http.StatusOK {
		t.Fatalf("read forms: %s", response)
	}
	if !strings.Contains(string(response.Body), "demo_request_v2") {
		t.Fatalf("a rejected rollback changed the public forms: %s", response.Body)
	}
}
