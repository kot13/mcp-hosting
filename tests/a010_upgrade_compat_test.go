package tests

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/bundle"
)

// Review P0 (upgrade blocker): a release materialized by v0.1.8 predates
// integrity.json — that file did not exist. Startup recovery verifies the
// active release; requiring the new manifest there marked every pre-upgrade
// release "release_corrupted" and cleared the site pointers, so a working site
// answered 404 after the upgrade. Legacy releases must be verified by the
// checksum v0.1.8 recorded.
//
// The fixture reproduces the on-disk shape of the earlier release: files.json
// with its own checksum in the deployment row, public/, and no private
// artefacts at all.
func TestLegacyStaticReleaseSurvivesUpgrade(t *testing.T) {
	h := newHarnessWithOptions(t, app.Options{})
	admin := h.bootstrapAdmin()
	const slug = "legacy"
	siteID := h.newSite(admin, "Legacy", slug)
	h.deployBundle(admin, siteID, zipFixture(t, "plain"))

	if response := h.publicGet(slug, "/"); response.Status != http.StatusOK {
		t.Fatalf("before upgrade: %d", response.Status)
	}

	legacy := makeReleaseLegacy(t, h, siteID)
	if _, err := os.Stat(filepath.Join(legacy.releaseDir, "integrity.json")); err == nil {
		t.Fatal("fixture still has integrity.json")
	}

	// Restarting runs startup recovery, which verifies the active release.
	h.restart()

	if response := h.publicGet(slug, "/"); response.Status != http.StatusOK {
		t.Fatalf("a v0.1.8 release stopped being served after the upgrade: %d %s", response.Status, response)
	}
}

type legacyRelease struct{ releaseDir string }

// makeReleaseLegacy rewrites one release to the v0.1.8 layout: the private
// artefacts are removed and FilesChecksum holds the bare files.json checksum,
// exactly as that release recorded it.
func makeReleaseLegacy(t *testing.T, h *harness, siteID string) legacyRelease {
	t.Helper()
	var publicPath string
	if err := h.cfgStore().QueryRowContext(context.Background(),
		`SELECT public_path FROM deployments WHERE site_id = ? AND state = 'active'`, siteID).Scan(&publicPath); err != nil {
		t.Fatalf("read active deployment: %v", err)
	}
	// The layout is <data>/sites/<site_id>/deployments/<dep_id>/public.
	releaseDir := filepath.Dir(filepath.Join(h.cfg.DataDir, "sites", siteID, filepath.FromSlash(publicPath)))
	for _, name := range []string{"integrity.json", "templates.json", "routes.json", "templates"} {
		_ = os.RemoveAll(filepath.Join(releaseDir, name))
	}
	_, checksum, err := bundle.ReadFileIndex(releaseDir)
	if err != nil {
		t.Fatalf("read file index: %v", err)
	}
	if _, err := h.cfgStore().ExecContext(context.Background(),
		`UPDATE deployments SET files_checksum = ? WHERE site_id = ? AND state = 'active'`, checksum, siteID); err != nil {
		t.Fatalf("rewrite checksum: %v", err)
	}
	return legacyRelease{releaseDir: releaseDir}
}
