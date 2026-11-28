package bundle

import (
	"testing"

	"mcp-hosting/internal/platform/capabilities"
)

// enableDynamicPages opens the runtime feature switch for the duration of one
// test. Dynamic bundles are refused by default while stage 010 is on hold.
func enableDynamicPages(t *testing.T) {
	t.Helper()
	previous := capabilities.DynamicPagesStatus
	capabilities.DynamicPagesStatus = capabilities.StatusAvailable
	t.Cleanup(func() { capabilities.DynamicPagesStatus = previous })
}

// TestDynamicBundlesAreRefusedWhileOnHold proves the hold is enforced in the
// deploy path, not only reported by the catalog: a bundle that declares
// backend.routes is refused with the same capability_unavailable code.
func TestDynamicBundlesAreRefusedWhileOnHold(t *testing.T) {
	if capabilities.DynamicPagesAvailable() {
		t.Fatal("the default build must keep dynamic pages on hold")
	}
	entries := []zipEntry{
		{Name: "manifest.json", Body: []byte(`{"schema_version":1,"name":"Hold","backend":{"routes":"backend/routes.json"}}`)},
		{Name: "public/index.html", Body: []byte("<!doctype html><h1>x</h1>")},
		{Name: "backend/routes.json", Body: []byte(`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"a","path":"/a/","template":"pages/a.html"}]}`)},
		{Name: "templates/pages/a.html", Body: []byte(`<h1>a</h1>`)},
	}
	report, _, err := ValidateArchive(writeArchive(t, archiveBytes(t, entries)), defaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if !containsIssue(report, "capability_unavailable") {
		t.Fatalf("expected capability_unavailable, got %v", issueCodes(report))
	}
}
