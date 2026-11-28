package tests

import (
	"net/http"
	"strings"
	"testing"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/capabilities"
)

// The integration harness must opt in explicitly: the default build refuses
// dynamic bundles (see the hold test in the bundle package).
func enableDynamicPages(t *testing.T) {
	t.Helper()
	previous := capabilities.DynamicPagesStatus
	capabilities.DynamicPagesStatus = capabilities.StatusAvailable
	t.Cleanup(func() { capabilities.DynamicPagesStatus = previous })
}

// Review R1: publishing a dynamic bundle must fail in the running app while
// the feature is held, not only in the capability catalog.
func TestDynamicPublishIsRefusedWhileOnHold(t *testing.T) {
	h := newHarnessWithOptions(t, app.Options{})
	admin := h.bootstrapAdmin()
	const slug = "held"
	siteID := h.newSite(admin, "Held", slug)
	depID := h.prepareAndUpload(admin, siteID, dynamicHelperBundle(t, false))

	// The API reports a failed deployment in the body; the point is that the
	// bundle was refused with the catalog's own code before any template work.
	validated := h.validateDeployment(admin, siteID, depID)
	if !strings.Contains(string(validated.Body), "capability_unavailable") {
		t.Fatalf("expected capability_unavailable, got: %s", validated.Body)
	}
	if !strings.Contains(string(validated.Body), `"state":"failed"`) {
		t.Fatalf("the held bundle must fail validation: %s", validated.Body)
	}
	if published := h.publishDeployment(admin, siteID, depID, ""); published.Status == http.StatusOK {
		t.Fatalf("a held dynamic release was published: %s", published)
	}
}

// Review P1: a dynamic release prepared before the switch closed must not be
// activated after it. Validation is not the only entry point: publish and
// rollback act on releases that already exist.
func TestPreparedDynamicReleaseIsNotPublishedWhileOnHold(t *testing.T) {
	enableDynamicPages(t)
	h := newHarnessWithOptions(t, app.Options{})
	admin := h.bootstrapAdmin()
	const slug = "prepared"
	siteID := h.newSite(admin, "Prepared", slug)
	deploymentID := h.prepareAndUpload(admin, siteID, dynamicHelperBundle(t, false))
	if validated := h.validateDeployment(admin, siteID, deploymentID); validated.Status != http.StatusOK ||
		!strings.Contains(string(validated.Body), `"valid":true`) {
		t.Fatalf("prepare: %s", validated)
	}

	// The feature is held from now on.
	capabilities.DynamicPagesStatus = capabilities.StatusPlanned

	published := h.publishDeployment(admin, siteID, deploymentID, "")
	if published.Status == http.StatusOK {
		t.Fatalf("a prepared dynamic release was published while the feature is held: %s", published)
	}
	if !strings.Contains(string(published.Body), "capability_unavailable") {
		t.Fatalf("expected capability_unavailable, got: %s", published.Body)
	}
	// The release stays ready rather than being blamed for corruption.
	var state string
	if err := h.cfgStore().QueryRowContext(t.Context(),
		`SELECT state FROM deployments WHERE id = ?`, deploymentID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "ready" {
		t.Fatalf("deployment state = %q, want ready", state)
	}
}

// Review P1: the serving path honours the switch as well. A dynamic release
// that is already active (for example published before the switch was closed)
// must answer a capability error, not fall through to template compilation.
func TestActiveDynamicReleaseIsNotServedWhileOnHold(t *testing.T) {
	setup := setupDynamicSite(t, false)
	if response := setup.h.publicGet(setup.slug, "/products/bike/"); response.Status != http.StatusOK {
		t.Fatalf("baseline: %d", response.Status)
	}
	capabilities.DynamicPagesStatus = capabilities.StatusPlanned
	response := setup.h.publicGet(setup.slug, "/products/bike/")
	if response.Status == http.StatusOK {
		t.Fatalf("a dynamic page was rendered while the capability is held: %s", response.Body)
	}
	if response.Status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", response.Status)
	}
	// Static content of the same release keeps working.
	if static := setup.h.publicGet(setup.slug, "/about/"); static.Status != http.StatusOK {
		t.Fatalf("static page after hold: %d", static.Status)
	}
}
