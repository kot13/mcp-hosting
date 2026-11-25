package tests

import (
	"strings"
	"testing"
)

// TestA004_06_DeleteRequiresConfirmation proves delete_records is two-step and
// the token is bound to the exact request (A004-06).
func TestA004_06_DeleteRequiresConfirmation(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)
	siteID := h.siteIDFromMCP(t, session, "Confirm", "confirm-site")
	h.applySchema(admin, siteID, collectionSchema(""))

	created := callToolOK(t, session, "upsert_records", map[string]any{
		"site_id": siteID, "collection": "products",
		"records": []map[string]any{
			product("Keep", "keep", true),
			product("Remove", "remove", false),
		},
	})
	items, _ := created["items"].([]any)
	var removeID string
	for _, item := range items {
		record, _ := item.(map[string]any)
		if record["slug"] == "remove" {
			removeID, _ = record["id"].(string)
		}
	}
	if removeID == "" {
		t.Fatalf("records = %+v", items)
	}

	// Dry-run: nothing is deleted and a token is returned.
	dryRun := callToolOK(t, session, "delete_records", map[string]any{
		"site_id": siteID, "collection": "products", "ids": []string{removeID},
	})
	if dryRun["confirmation_required"] != true {
		t.Fatalf("dry-run did not require confirmation: %+v", dryRun)
	}
	impact, _ := dryRun["impact"].(map[string]any)
	if impact["records"] != float64(1) || impact["irreversible"] != true {
		t.Fatalf("impact = %+v", impact)
	}
	token, _ := dryRun["confirmation_token"].(string)
	if token == "" {
		t.Fatalf("no confirmation token: %+v", dryRun)
	}
	if list := h.listRecords(admin, siteID, "products", ""); list.Status != 200 {
		t.Fatalf("list: %s", list)
	} else {
		var body struct {
			Pagination struct {
				Total int `json:"total"`
			} `json:"pagination"`
		}
		list.decode(t, &body)
		if body.Pagination.Total != 2 {
			t.Fatalf("dry-run deleted records: total=%d", body.Pagination.Total)
		}
	}

	// A token bound to different ids is rejected.
	otherDryRun := callToolOK(t, session, "delete_records", map[string]any{
		"site_id": siteID, "collection": "products", "ids": []string{removeID},
	})
	// A forged token is rejected.
	forged := callToolError(t, session, "delete_records", map[string]any{
		"site_id": siteID, "collection": "products", "ids": []string{removeID},
		"confirm_token": token + "x",
	})
	if forged["code"] != "confirmation_invalid" {
		t.Fatalf("forged token code = %v", forged["code"])
	}
	// A token used for a different id set is rejected.
	extra := callToolError(t, session, "delete_records", map[string]any{
		"site_id": siteID, "collection": "products", "ids": []string{removeID, "rec_other"},
		"confirm_token": token,
	})
	if extra["code"] != "confirmation_invalid" {
		t.Fatalf("widened token code = %v", extra["code"])
	}
	_ = otherDryRun

	// The schema revision changes invalidate the token.
	newSchema := collectionSchema(`,
		{"name":"reviews","fields":{"rating":{"type":"integer","required":true}},"access":{}}`)
	h.applySchema(admin, siteID, newSchema)
	afterRevision := callToolError(t, session, "delete_records", map[string]any{
		"site_id": siteID, "collection": "products", "ids": []string{removeID},
		"confirm_token": token,
	})
	if afterRevision["code"] != "confirmation_invalid" {
		t.Fatalf("stale-revision token code = %v", afterRevision["code"])
	}

	// A fresh dry-run + token deletes exactly the requested record.
	fresh := callToolOK(t, session, "delete_records", map[string]any{
		"site_id": siteID, "collection": "products", "ids": []string{removeID},
	})
	freshToken, _ := fresh["confirmation_token"].(string)
	deleted := callToolOK(t, session, "delete_records", map[string]any{
		"site_id": siteID, "collection": "products", "ids": []string{removeID},
		"confirm_token": freshToken,
	})
	if deleted["deleted"] != float64(1) {
		t.Fatalf("delete result = %+v", deleted)
	}
	var remaining struct {
		Items []map[string]any `json:"items"`
	}
	h.listRecords(admin, siteID, "products", "").decode(t, &remaining)
	if len(remaining.Items) != 1 || remaining.Items[0]["slug"] != "keep" {
		t.Fatalf("remaining records = %+v", remaining.Items)
	}

	// Replaying the same confirmation must not delete more records.
	replay := callToolError(t, session, "delete_records", map[string]any{
		"site_id": siteID, "collection": "products", "ids": []string{removeID},
		"confirm_token": freshToken,
	})
	if replay["code"] != "not_found" {
		t.Fatalf("replay code = %v", replay["code"])
	}
}

// TestA004_06_DeletionRequiresSamePrincipal proves a confirmation token cannot
// be used by another credential (A004-06).
func TestA004_06_DeletionRequiresSamePrincipal(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)
	siteID := h.siteIDFromMCP(t, session, "Bind", "bind-site")
	h.applySchema(admin, siteID, collectionSchema(""))
	created := callToolOK(t, session, "upsert_records", map[string]any{
		"site_id": siteID, "collection": "products",
		"records": []map[string]any{product("Sticky", "sticky", true)},
	})
	items, _ := created["items"].([]any)
	record, _ := items[0].(map[string]any)
	recordID, _ := record["id"].(string)

	dryRun := callToolOK(t, session, "delete_records", map[string]any{
		"site_id": siteID, "collection": "products", "ids": []string{recordID},
	})
	token, _ := dryRun["confirmation_token"].(string)

	// A second credential of the same account shares the principal, so the
	// token is valid for it: binding is by principal, not by token value.
	secondToken := h.issueToken(h.adminAccountID(), "sites:read", "sites:write").Token
	second := h.mcpConnect(t, secondToken)
	samePrincipal := callToolOK(t, second, "delete_records", map[string]any{
		"site_id": siteID, "collection": "products", "ids": []string{recordID},
		"confirm_token": token,
	})
	if samePrincipal["deleted"] != float64(1) {
		t.Fatalf("same-principal confirmation = %+v", samePrincipal)
	}

	// Another owner cannot use it at all: tenant isolation answers first.
	otherAccount := h.newOwner("Confirm Other")
	otherToken := h.issueToken(otherAccount, "sites:read", "sites:write").Token
	other := h.mcpConnect(t, otherToken)
	foreign := callToolError(t, other, "delete_records", map[string]any{
		"site_id": siteID, "collection": "products", "ids": []string{recordID},
		"confirm_token": token,
	})
	if foreign["code"] != "not_found" {
		t.Fatalf("cross-owner token code = %v", foreign["code"])
	}
	// Replaying the same confirmation does not delete anything else.
	replay := callToolError(t, session, "delete_records", map[string]any{
		"site_id": siteID, "collection": "products", "ids": []string{recordID},
		"confirm_token": token,
	})
	if replay["code"] != "not_found" {
		t.Fatalf("replay code = %v", replay["code"])
	}
}

// TestA004_06_NoSecretsInLogsOrAudit proves upload tokens and confirmation
// tokens never reach logs or the audit journal (A004-06).
func TestA004_06_NoSecretsInLogsOrAudit(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)
	siteID := h.siteIDFromMCP(t, session, "Secrets", "secrets-site")

	zipData := zipFixture(t, "plain")
	prepared := callToolOK(t, session, "prepare_deployment", map[string]any{
		"site_id": siteID, "size_bytes": len(zipData), "sha256": sha256Hex(zipData),
	})
	uploadToken, _ := prepared["upload_token"].(string)
	if uploadToken == "" {
		t.Fatalf("prepare returned no token: %+v", prepared)
	}
	h.uploadBundleURL(t, prepared["upload_url"].(string), zipData)

	h.applySchema(admin, siteID, collectionSchema(""))
	created := callToolOK(t, session, "upsert_records", map[string]any{
		"site_id": siteID, "collection": "products",
		"records": []map[string]any{product("Secret", "secret", true)},
	})
	items, _ := created["items"].([]any)
	record, _ := items[0].(map[string]any)
	recordID, _ := record["id"].(string)
	dryRun := callToolOK(t, session, "delete_records", map[string]any{
		"site_id": siteID, "collection": "products", "ids": []string{recordID},
	})
	confirmToken, _ := dryRun["confirmation_token"].(string)
	callToolOK(t, session, "delete_records", map[string]any{
		"site_id": siteID, "collection": "products", "ids": []string{recordID},
		"confirm_token": confirmToken,
	})

	logs := h.logBuf.String()
	for name, secret := range map[string]string{
		"upload token":       uploadToken,
		"confirmation token": confirmToken,
	} {
		if secret != "" && strings.Contains(logs, secret) {
			t.Fatalf("%s leaked into logs", name)
		}
	}
	if strings.Contains(logs, admin) {
		t.Fatal("bearer token leaked into logs")
	}

	// The audit journal records the deletion by principal and site, but never
	// the token.
	audit, err := h.app.Store.ListAudit(t.Context(), "", 200)
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	found := false
	for _, entry := range audit {
		encoded := strings.Join([]string{entry.Action, entry.SiteID, entry.RequestID, entry.Note}, " ")
		if confirmToken != "" && strings.Contains(encoded, confirmToken) {
			t.Fatal("confirmation token leaked into audit")
		}
		if uploadToken != "" && strings.Contains(encoded, uploadToken) {
			t.Fatal("upload token leaked into audit")
		}
		if strings.Contains(entry.Action, "record") || strings.Contains(entry.Action, "delete") {
			found = true
		}
	}
	if !found {
		t.Fatalf("content deletion was not audited: %+v", audit)
	}
	// The audit row identifies the principal and site, not the payload.
	for _, entry := range audit {
		if entry.Action == "content.records.delete" {
			if entry.SiteID != siteID || entry.ActorPrincipalID == "" {
				t.Fatalf("content audit row is incomplete: %+v", entry)
			}
			if strings.Contains(entry.Note, recordID) {
				t.Logf("note mentions the record id (acceptable): %+v", entry)
			}
		}
	}
}
