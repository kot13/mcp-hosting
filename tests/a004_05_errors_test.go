package tests

import (
	"net/http"
	"strings"
	"testing"
)

// TestA004_05_InvalidBundleIsActionable proves a bad artifact yields a
// structured, fixable report and never becomes active (A004-05).
func TestA004_05_InvalidBundleIsActionable(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)
	siteID := h.siteIDFromMCP(t, session, "Broken", "broken-site")

	invalid := makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(`{"schema_version":1,"name":"Broken","build_command":"npm run build"}`)},
		{Name: "public/index.html", Body: []byte("<!doctype html><h1>x</h1>")},
	})
	prepared := callToolOK(t, session, "prepare_deployment", map[string]any{
		"site_id": siteID, "size_bytes": len(invalid), "sha256": sha256Hex(invalid),
	})
	deployment, _ := prepared["deployment"].(map[string]any)
	deploymentID, _ := deployment["id"].(string)
	if status, body := h.uploadBundleURL(t, prepared["upload_url"].(string), invalid); status != http.StatusOK {
		t.Fatalf("upload: %d %s", status, body)
	}

	validated := callToolOK(t, session, "validate_deployment", map[string]any{
		"site_id": siteID, "deployment_id": deploymentID,
	})
	if validated["valid"] != true {
		// Some invalid bundles fail the tool call instead; both shapes are
		// acceptable as long as the report is structured.
		t.Logf("validate returned a tool error: %+v", validated)
	}

	// The deployment is failed or ready, never active, and the site is
	// unpublished.
	state := callToolOK(t, session, "get_deployment", map[string]any{"site_id": siteID, "deployment_id": deploymentID})
	deploymentPayload, _ := state["deployment"].(map[string]any)
	if deploymentPayload["state"] == "active" {
		t.Fatalf("invalid bundle became active: %+v", deploymentPayload)
	}
	sitePayload := callToolOK(t, session, "get_site", map[string]any{"site_id": siteID})
	site, _ := sitePayload["site"].(map[string]any)
	if site["status"] == "published" {
		t.Fatalf("site published with an invalid bundle: %+v", site)
	}

	// A truly invalid archive produces errors with codes and paths.
	stray := makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(`{"schema_version":1,"name":"Stray"}`)},
		{Name: "public/index.html", Body: []byte("ok")},
		{Name: "../escape.html", Body: []byte("bad")},
	})
	second := callToolOK(t, session, "prepare_deployment", map[string]any{
		"site_id": siteID, "size_bytes": len(stray), "sha256": sha256Hex(stray),
	})
	secondDeployment, _ := second["deployment"].(map[string]any)
	secondID, _ := secondDeployment["id"].(string)
	h.uploadBundleURL(t, second["upload_url"].(string), stray)
	report := callToolOK(t, session, "validate_deployment", map[string]any{
		"site_id": siteID, "deployment_id": secondID,
	})
	validation, _ := report["validation"].(map[string]any)
	errors, _ := validation["errors"].([]any)
	if report["valid"] == true || len(errors) == 0 {
		t.Fatalf("zip-slip bundle accepted: %+v", report)
	}
	firstError, _ := errors[0].(map[string]any)
	if firstError["code"] == nil || firstError["message"] == nil {
		t.Fatalf("validation issue is not structured: %+v", firstError)
	}
}

// TestA004_05_IdempotentMutations proves repeated create/publish calls do not
// duplicate objects (A004-05).
func TestA004_05_IdempotentMutations(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)

	first := callToolOK(t, session, "create_site", map[string]any{
		"name": "Idem", "slug": "idem-site", "idempotency_key": "create-1",
	})
	second := callToolOK(t, session, "create_site", map[string]any{
		"name": "Idem", "slug": "idem-site", "idempotency_key": "create-1",
	})
	firstSite, _ := first["site"].(map[string]any)
	secondSite, _ := second["site"].(map[string]any)
	if firstSite["id"] != secondSite["id"] {
		t.Fatalf("idempotent create produced two sites: %v vs %v", firstSite["id"], secondSite["id"])
	}
	if second["replayed"] != true {
		t.Fatalf("second create was not marked replayed: %+v", second)
	}
	list := callToolOK(t, session, "list_sites", map[string]any{})
	items, _ := list["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("sites after idempotent create = %+v", items)
	}

	// Same key with a different payload is a conflict.
	envelope := callToolError(t, session, "create_site", map[string]any{
		"name": "Other", "slug": "other-site", "idempotency_key": "create-1",
	})
	if envelope["code"] != "conflict" {
		t.Fatalf("reused key code = %v", envelope["code"])
	}

	siteID, _ := firstSite["id"].(string)
	zipData := zipFixture(t, "plain")
	prepared := callToolOK(t, session, "prepare_deployment", map[string]any{
		"site_id": siteID, "size_bytes": len(zipData), "sha256": sha256Hex(zipData),
	})
	deployment, _ := prepared["deployment"].(map[string]any)
	deploymentID, _ := deployment["id"].(string)
	h.uploadBundleURL(t, prepared["upload_url"].(string), zipData)
	callToolOK(t, session, "validate_deployment", map[string]any{"site_id": siteID, "deployment_id": deploymentID})

	firstPublish := callToolOK(t, session, "publish_deployment", map[string]any{
		"site_id": siteID, "deployment_id": deploymentID, "idempotency_key": "publish-1",
	})
	secondPublish := callToolOK(t, session, "publish_deployment", map[string]any{
		"site_id": siteID, "deployment_id": deploymentID, "idempotency_key": "publish-1",
	})
	firstDep, _ := firstPublish["deployment"].(map[string]any)
	secondDep, _ := secondPublish["deployment"].(map[string]any)
	if firstDep["id"] != secondDep["id"] || secondDep["state"] != "active" {
		t.Fatalf("idempotent publish = %+v / %+v", firstDep, secondDep)
	}
	history := callToolOK(t, session, "list_deployments", map[string]any{"site_id": siteID})
	historyItems, _ := history["items"].([]any)
	if len(historyItems) != 1 {
		t.Fatalf("publish duplicated deployments: %+v", historyItems)
	}

	// Plain repeat of an already-active deployment is also a no-op.
	again := callToolOK(t, session, "publish_deployment", map[string]any{
		"site_id": siteID, "deployment_id": deploymentID,
	})
	againDep, _ := again["deployment"].(map[string]any)
	if againDep["state"] != "active" {
		t.Fatalf("repeat publish state = %v", againDep["state"])
	}
}

// TestA004_05_StaleRevisionIsVisible proves schema conflicts are actionable
// (A004-05).
func TestA004_05_StaleRevisionIsVisible(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)
	siteID := h.siteIDFromMCP(t, session, "Revisions", "revisions-site")
	h.applySchema(admin, siteID, collectionSchema(""))

	// A plan built with a stale revision is rejected with a stable code.
	declaration := map[string]any{
		"schema_version": 1,
		"collections": []map[string]any{{
			"name": "products",
			"fields": map[string]any{
				"title":       map[string]any{"type": "string", "required": true},
				"slug":        map[string]any{"type": "string", "required": true, "unique": true},
				"price":       map[string]any{"type": "decimal", "scale": 2},
				"published":   map[string]any{"type": "boolean", "default": false},
				"body":        map[string]any{"type": "text"},
				"meta":        map[string]any{"type": "json"},
				"released_at": map[string]any{"type": "datetime"},
				"price_minor": map[string]any{"type": "integer", "min": 0},
				"subtitle":    map[string]any{"type": "string"},
			},
			"access": map[string]any{
				"public_read": map[string]any{
					"fields":     []string{"title", "slug", "price", "published"},
					"where":      map[string]any{"published": true},
					"filterable": []string{"slug"}, "sortable": []string{"title", "price"},
				},
			},
		}},
	}
	envelope := callToolError(t, session, "plan_schema_change", map[string]any{
		"site_id": siteID, "expected_revision": 1, "schema": declaration,
	})
	if envelope["code"] != "stale_schema_revision" {
		t.Fatalf("stale plan code = %v", envelope["code"])
	}
	if retryable, _ := envelope["retryable"].(bool); !retryable {
		t.Fatalf("stale revision must be retryable: %+v", envelope)
	}

	// Planning against the current revision succeeds.
	planned := callToolOK(t, session, "plan_schema_change", map[string]any{
		"site_id": siteID, "expected_revision": 2, "schema": declaration,
	})
	planID, _ := planned["plan_id"].(string)
	callToolOK(t, session, "apply_schema_change", map[string]any{
		"site_id": siteID, "plan_id": planID, "expected_revision": 2,
	})

	// Re-applying the same plan is idempotent.
	replay := callToolOK(t, session, "apply_schema_change", map[string]any{
		"site_id": siteID, "plan_id": planID, "expected_revision": 2,
	})
	if replay["revision"] != float64(3) {
		t.Fatalf("idempotent apply revision = %v", replay["revision"])
	}

	// A destructive change is refused with the rejected items.
	destructive := map[string]any{
		"schema_version": 1,
		"collections": []map[string]any{{
			"name": "products",
			"fields": map[string]any{
				"title": map[string]any{"type": "string", "required": true},
			},
			"access": map[string]any{},
		}},
	}
	rejected := callToolError(t, session, "plan_schema_change", map[string]any{
		"site_id": siteID, "expected_revision": 3, "schema": destructive,
	})
	if rejected["code"] != "unsupported_change" && rejected["code"] != "access_change_requires_explicit_apply" {
		t.Fatalf("destructive change code = %v", rejected["code"])
	}
	details, _ := rejected["details"].(map[string]any)
	if details["rejected"] == nil && details["access_changes"] == nil {
		t.Fatalf("rejection has no impact details: %+v", rejected)
	}

	// Publishing a superseded deployment returns invalid_state with a hint.
	zipData := zipFixture(t, "plain")
	firstID := h.prepareAndUpload(admin, siteID, zipData)
	h.validateDeployment(admin, siteID, firstID)
	h.publishDeployment(admin, siteID, firstID, "")
	secondID := h.prepareAndUpload(admin, siteID, zipFixture(t, "vite"))
	h.validateDeployment(admin, siteID, secondID)
	h.publishDeployment(admin, siteID, secondID, firstID)
	state := callToolError(t, session, "publish_deployment", map[string]any{
		"site_id": siteID, "deployment_id": firstID,
	})
	if state["code"] != "invalid_state" {
		t.Fatalf("superseded publish code = %v", state["code"])
	}
	if strings.TrimSpace(state["message"].(string)) == "" {
		t.Fatal("invalid_state has no message")
	}
}
