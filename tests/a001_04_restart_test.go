package tests

import (
	"net/http"
	"testing"
)

// A001-04: Перезапуск Core сохраняет аккаунты, scopes и сайты; повторный create
// с прежним idempotency key возвращает прежний результат.
func TestA001_04_RestartAndIdempotency(t *testing.T) {
	h := newHarness(t)
	adminToken := h.bootstrapAdmin()
	owner := h.newOwner("Persisted Owner")
	ownerToken := h.issueToken(owner, "sites:read", "sites:write").Token

	createBody := map[string]string{"name": "Restart Site", "slug": "restart-site"}
	first := h.request(http.MethodPost, managementHost, "/management/v1/sites", createBody,
		withToken(ownerToken), withHeader("Idempotency-Key", "create-1"))
	if first.Status != http.StatusCreated {
		t.Fatalf("create: status=%d body=%s", first.Status, first)
	}
	var created siteEnvelope
	first.decode(t, &created)

	siteScoped := h.issueSiteToken(owner, created.Site.ID, "sites:read")
	scopedToken := siteScoped.Token

	h.restart()

	// Accounts, credentials, scopes and sites survive a restart.
	afterRestart := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(ownerToken))
	if afterRestart.Status != http.StatusOK {
		t.Fatalf("owner token invalid after restart: status=%d body=%s", afterRestart.Status, afterRestart)
	}
	var list sitesEnvelope
	afterRestart.decode(t, &list)
	if len(list.Sites) != 1 || list.Sites[0].ID != created.Site.ID || list.Sites[0].Slug != "restart-site" {
		t.Fatalf("sites after restart = %+v", list.Sites)
	}
	scopedAfter := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+created.Site.ID, nil, withToken(scopedToken))
	if scopedAfter.Status != http.StatusOK {
		t.Fatalf("site-scoped credential lost its scope after restart: %s", scopedAfter)
	}
	adminAfter := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil, withToken(adminToken))
	if adminAfter.Status != http.StatusOK {
		t.Fatalf("admin token invalid after restart: %s", adminAfter)
	}

	// Replaying the same create with the same key returns the same site.
	replay := h.request(http.MethodPost, managementHost, "/management/v1/sites", createBody,
		withToken(ownerToken), withHeader("Idempotency-Key", "create-1"))
	if replay.Status != http.StatusCreated {
		t.Fatalf("replay: status=%d body=%s", replay.Status, replay)
	}
	var replayed siteEnvelope
	replay.decode(t, &replayed)
	if replayed.Site.ID != created.Site.ID {
		t.Fatalf("idempotent replay created a new site: %s != %s", replayed.Site.ID, created.Site.ID)
	}
	if got := h.queryInt("SELECT COUNT(*) FROM sites"); got != 1 {
		t.Fatalf("sites after replay = %d, want 1", got)
	}

	// The same key with a different payload is a conflict.
	conflict := h.request(http.MethodPost, managementHost, "/management/v1/sites",
		map[string]string{"name": "Different", "slug": "different"},
		withToken(ownerToken), withHeader("Idempotency-Key", "create-1"))
	if conflict.Status != http.StatusConflict || conflict.errorCode() != "conflict" {
		t.Fatalf("conflict: status=%d body=%s", conflict.Status, conflict)
	}
	var conflictBody errorBody
	conflict.decode(t, &conflictBody)
	if conflictBody.Error.Details["reason"] != "idempotency_key_reused" {
		t.Fatalf("conflict details = %v", conflictBody.Error.Details)
	}

	// A new key creates a new site.
	second := h.request(http.MethodPost, managementHost, "/management/v1/sites",
		map[string]string{"name": "Second Site", "slug": "second-site"},
		withToken(ownerToken), withHeader("Idempotency-Key", "create-2"))
	if second.Status != http.StatusCreated {
		t.Fatalf("second create: status=%d body=%s", second.Status, second)
	}

	// PATCH idempotency survives a restart as well.
	patchBody := map[string]any{"name": "Renamed"}
	patch := h.request(http.MethodPatch, managementHost, "/management/v1/sites/"+created.Site.ID, patchBody,
		withToken(ownerToken), withHeader("Idempotency-Key", "patch-1"))
	if patch.Status != http.StatusOK {
		t.Fatalf("patch: status=%d body=%s", patch.Status, patch)
	}
	h.restart()
	patchReplay := h.request(http.MethodPatch, managementHost, "/management/v1/sites/"+created.Site.ID, patchBody,
		withToken(ownerToken), withHeader("Idempotency-Key", "patch-1"))
	if patchReplay.Status != http.StatusOK {
		t.Fatalf("patch replay: status=%d body=%s", patchReplay.Status, patchReplay)
	}
	var patched siteEnvelope
	patchReplay.decode(t, &patched)
	if patched.Site.Name != "Renamed" || patched.Site.ID != created.Site.ID {
		t.Fatalf("unexpected patched site: %+v", patched.Site)
	}
	if patched.Site.UpdatedAt == "" || patched.Site.CreatedAt == "" {
		t.Fatal("timestamps must be present")
	}

	// Keys are scoped to the principal: another owner may reuse "create-1".
	otherOwner := h.newOwner("Other Owner")
	otherToken := h.issueToken(otherOwner, "sites:read", "sites:write").Token
	other := h.request(http.MethodPost, managementHost, "/management/v1/sites",
		map[string]string{"name": "Other", "slug": "other-site"},
		withToken(otherToken), withHeader("Idempotency-Key", "create-1"))
	if other.Status != http.StatusCreated {
		t.Fatalf("idempotency key must be principal-scoped: status=%d body=%s", other.Status, other)
	}
}
