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
