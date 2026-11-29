package tests

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/capabilities"
)

// enableDynamicPages makes the dependency of a test on the switch explicit.
// The capability ships available from 0.2.0, so this is a no-op in practice; it
// stays so a test states what it needs and keeps working if the feature is ever
// held again.
func enableDynamicPages(t *testing.T) {
	t.Helper()
	previous := capabilities.DynamicPagesStatus
	capabilities.DynamicPagesStatus = capabilities.StatusAvailable
	t.Cleanup(func() { capabilities.DynamicPagesStatus = previous })
}

// holdDynamicPages closes the switch for one test, proving the hold still works
// now that the feature ships available.
func holdDynamicPages(t *testing.T) {
	t.Helper()
	previous := capabilities.DynamicPagesStatus
	capabilities.DynamicPagesStatus = capabilities.StatusPlanned
	t.Cleanup(func() { capabilities.DynamicPagesStatus = previous })
}

// Review R1: publishing a dynamic bundle must fail in the running app while
// the feature is held, not only in the capability catalog. The capability ships
// available, so the hold is applied explicitly here: the switch must still work
// in both directions after 0.2.0.
func TestDynamicPublishIsRefusedWhileOnHold(t *testing.T) {
	holdDynamicPages(t)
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

// Review P1: startup recovery must not select a dynamic previous release while
// the capability is held. It chose by state and integrity only, so a site could
// be pointed at a release whose pages answer 503, with no static fallback.
func TestRecoveryDoesNotSelectDynamicReleaseUnderHold(t *testing.T) {
	enableDynamicPages(t)
	h := newHarnessWithOptions(t, app.Options{})
	admin := h.bootstrapAdmin()
	const slug = "recovery-hold"
	siteID := h.newSite(admin, "Recovery Hold", slug)

	// First release: dynamic. Second: static (so it becomes active and the
	// dynamic one becomes "previous").
	dynamicID := h.prepareAndUpload(admin, siteID, dynamicHelperBundle(t, false))
	if validated := h.validateDeployment(admin, siteID, dynamicID); validated.Status != http.StatusOK {
		t.Fatalf("validate dynamic: %s", validated)
	}
	if published := h.publishDeployment(admin, siteID, dynamicID, ""); published.Status != http.StatusOK {
		t.Fatalf("publish dynamic: %s", published)
	}
	// A static release cannot be published to a site whose manifest carries a
	// backend declaration; use a plain fixture instead.
	h.deployBundle(admin, siteID, zipFixture(t, "plain"))

	var active, previous string
	if err := h.cfgStore().QueryRowContext(t.Context(),
		`SELECT COALESCE(active_deployment_id,''), COALESCE(previous_deployment_id,'') FROM sites WHERE id = ?`, siteID).
		Scan(&active, &previous); err != nil {
		t.Fatal(err)
	}
	if previous != dynamicID {
		t.Skipf("fixture did not produce a dynamic previous release (previous=%q dynamic=%q)", previous, dynamicID)
	}

	// Break the active release on disk so recovery repairs it.
	var publicPath string
	if err := h.cfgStore().QueryRowContext(t.Context(),
		`SELECT public_path FROM deployments WHERE id = ?`, active).Scan(&publicPath); err != nil {
		t.Fatal(err)
	}
	indexPath := filepath.Join(h.cfg.DataDir, "sites", siteID, filepath.Dir(filepath.FromSlash(publicPath)), "files.json")
	if err := os.WriteFile(indexPath, []byte(`{"version":1,"files":{}}`), 0o640); err != nil {
		t.Fatalf("break index: %v", err)
	}

	// With the capability held, recovery must not fall back to the dynamic
	// release.
	capabilities.DynamicPagesStatus = capabilities.StatusPlanned
	h.restart()

	var repaired string
	if err := h.cfgStore().QueryRowContext(t.Context(),
		`SELECT COALESCE(active_deployment_id,'') FROM sites WHERE id = ?`, siteID).Scan(&repaired); err != nil {
		t.Fatal(err)
	}
	if repaired == dynamicID {
		t.Fatal("recovery activated a dynamic release while the capability is held")
	}
}
