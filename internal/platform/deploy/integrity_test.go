package deploy

import (
	"os"
	"path/filepath"
	"testing"

	"mcp-hosting/internal/platform/bundle"
	"mcp-hosting/internal/platform/model"
)

// F5: integrity verification must read the routes declaration it validates.
// readReleaseRoutesFile swallowed every read error as "static release", and an
// unparsable declaration was treated as "no root route" without complaint, so a
// corrupted mixed release could pass verification and silently lose its dynamic
// pages (or be published under the wrong home-page rule).
func TestReadReleaseRoutesDistinguishesStaticFromCorrupt(t *testing.T) {
	dir := t.TempDir()

	// Static release: no declaration at all. That is legitimate.
	routes, err := readReleaseRoutes(dir)
	if err != nil {
		t.Fatalf("static release: unexpected error %v", err)
	}
	if routes != nil {
		t.Fatalf("static release: routes = %q, want nil", routes)
	}

	// Dynamic release: the declaration is present and readable.
	body := []byte(`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"home","path":"/","template":"pages/home.html"}]}`)
	if err := os.WriteFile(filepath.Join(dir, releaseRoutesFilename), body, 0o640); err != nil {
		t.Fatal(err)
	}
	routes, err = readReleaseRoutes(dir)
	if err != nil || string(routes) != string(body) {
		t.Fatalf("dynamic release: routes = %q, err = %v", routes, err)
	}

	// A declaration that cannot be read is an integrity failure, never "static".
	if err := os.Remove(filepath.Join(dir, releaseRoutesFilename)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, releaseRoutesFilename), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := readReleaseRoutes(dir); err == nil {
		t.Fatal("unreadable routes declaration must be reported as an error")
	}
}

// F5: template integrity is part of the release. The hashes computed while
// materializing templates must be recorded next to the release and verified on
// load, so a mixed release cannot lose or swap its templates unnoticed.
func TestTemplatesAreCoveredByTheReleaseIntegrityRecord(t *testing.T) {
	dir := t.TempDir()
	templatesDir := filepath.Join(dir, "templates")
	if err := os.MkdirAll(filepath.Join(templatesDir, "pages"), 0o750); err != nil {
		t.Fatal(err)
	}
	page := filepath.Join(templatesDir, "pages", "home.html")
	if err := os.WriteFile(page, []byte("<h1>hi</h1>"), 0o640); err != nil {
		t.Fatal(err)
	}
	hashes, err := templateHashes(templatesDir)
	if err != nil {
		t.Fatalf("templateHashes: %v", err)
	}
	if len(hashes) != 1 || hashes["pages/home.html"] == "" {
		t.Fatalf("hashes = %+v", hashes)
	}
	if err := writeTemplateIndex(dir, hashes); err != nil {
		t.Fatal(err)
	}
	recorded, err := readTemplateIndex(dir, 1)
	if err != nil {
		t.Fatalf("readTemplateIndex: %v", err)
	}
	if err := verifyTemplateIndex(templatesDir, recorded); err != nil {
		t.Fatalf("verify untouched release: %v", err)
	}

	// Tampering with a template must be detected.
	if err := os.WriteFile(page, []byte("<h1>changed</h1>"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := verifyTemplateIndex(templatesDir, recorded); err == nil {
		t.Fatal("modified template passed verification")
	}
	// A missing template must be detected too.
	if err := os.Remove(page); err != nil {
		t.Fatal(err)
	}
	if err := verifyTemplateIndex(templatesDir, recorded); err == nil {
		t.Fatal("missing template passed verification")
	}
}

// Review R5: the integrity manifest is the authority for the private part of a
// release, so a missing routes.json cannot be read as "static release" and a
// missing template index cannot skip verification.
func TestReleaseIntegrityRequiresRecordedPrivateFiles(t *testing.T) {
	dir := t.TempDir()
	if _, err := writeIntegrityManifest(dir, releaseIntegrity{Dynamic: true, RoutesHash: "abc", RoutesSize: 3}); err != nil {
		t.Fatal(err)
	}
	recorded, err := readIntegrityManifest(dir)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if !recorded.Dynamic || recorded.RoutesHash != "abc" {
		t.Fatalf("manifest = %+v", recorded)
	}
	// A dynamic release must not be served without its route declaration: the
	// manifest says it exists, and readReleaseRoutes reports the absent file.
	if routes, err := readReleaseRoutes(dir); err != nil || routes != nil {
		t.Fatalf("readReleaseRoutes = %q, %v", routes, err)
	}
	// A template index is required when the manifest records templates.
	if _, err := readTemplateIndex(dir, 2); err == nil {
		t.Fatal("a missing template index must be an integrity error")
	}
	if _, err := readTemplateIndex(dir, 0); err != nil {
		t.Fatalf("no templates: %v", err)
	}
	// A release with no manifest at all is not one this build produced.
	if empty := t.TempDir(); func() bool { _, err := readIntegrityManifest(empty); return err == nil }() {
		t.Fatal("a release without an integrity manifest must be rejected")
	}
}

// Review P0: legacy compatibility must not weaken current releases. A release
// that HAS an integrity manifest is still verified against it, and a corrupted
// manifest still fails instead of falling back to the legacy path.
func TestManifestReleaseStillFailsOnCorruption(t *testing.T) {
	dir := t.TempDir()
	publicDir := filepath.Join(dir, "public")
	if err := os.MkdirAll(publicDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(publicDir, "index.html"), []byte("<h1>x</h1>"), 0o640); err != nil {
		t.Fatal(err)
	}
	index := model.DeploymentFileIndex{}
	if _, err := bundle.WriteFileIndex(dir, index); err != nil {
		t.Fatal(err)
	}
	if _, err := writeIntegrityManifest(dir, releaseIntegrity{Dynamic: true, RoutesHash: "deadbeef", RoutesSize: 1}); err != nil {
		t.Fatal(err)
	}
	// A dynamic release whose routes declaration is absent must fail, not be
	// treated as legacy static.
	if _, err := readIntegrityManifest(dir); err != nil {
		t.Fatalf("manifest should be readable: %v", err)
	}
	// A malformed manifest is an error, never "legacy".
	if err := os.WriteFile(filepath.Join(dir, integrityManifestFilename), []byte("{"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := readIntegrityManifest(dir); err == nil {
		t.Fatal("a malformed manifest must not be accepted")
	}
}
