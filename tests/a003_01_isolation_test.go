package tests

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestA003_01_SiteIsolation proves that two sites with identical collection
// names, slugs and record IDs never see each other's data (A003-01).
func TestA003_01_SiteIsolation(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	first := h.newSite(admin, "Alpha Shop", "alpha-shop")
	second := h.newSite(admin, "Beta Shop", "beta-shop")
	h.applySchema(admin, first, collectionSchema(""))
	h.applySchema(admin, second, collectionSchema(""))

	created := h.upsert(admin, first, "products", []map[string]any{product("Alpha Bike", "bike", true)})
	if created.Status != http.StatusOK {
		t.Fatalf("create first record: %s", created)
	}
	var firstBody struct {
		Items []map[string]any `json:"items"`
	}
	created.decode(t, &firstBody)
	recordID, _ := firstBody.Items[0]["id"].(string)
	if recordID == "" {
		t.Fatal("record has no id")
	}

	// Same record ID does not exist in the other site.
	other := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+second+"/collections/products/records/"+recordID, nil, withToken(admin))
	if other.Status != http.StatusNotFound {
		t.Fatalf("cross-site record read: status=%d body=%s", other.Status, other)
	}
	// ...and cannot be written with that ID either: it is a different database.
	sneaky := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+second+"/collections/products/records:upsert",
		map[string]any{"records": []map[string]any{{"id": recordID, "title": "Hijacked", "slug": "hijack", "published": true}}},
		withToken(admin))
	if sneaky.Status != http.StatusOK {
		t.Fatalf("write to second site: %s", sneaky)
	}

	// Databases are separate files.
	firstPath := filepath.Join(h.cfg.DataDir, "sites", first, "data.sqlite")
	secondPath := filepath.Join(h.cfg.DataDir, "sites", second, "data.sqlite")
	if firstPath == secondPath {
		t.Fatal("sites share a database path")
	}
	for _, path := range []string{firstPath, secondPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("site database %s: %v", path, err)
		}
	}

	// Public API resolves the site only from the verified Host.
	var alphaPage struct {
		Items []map[string]any `json:"items"`
	}
	if status := h.publicJSON(t, "alpha-shop", "/_api/v1/collections/products", &alphaPage); status != http.StatusOK {
		t.Fatalf("alpha public read: %d", status)
	}
	if len(alphaPage.Items) != 1 || alphaPage.Items[0]["slug"] != "bike" {
		t.Fatalf("alpha items = %+v", alphaPage.Items)
	}
	var betaPage struct {
		Items []map[string]any `json:"items"`
	}
	if status := h.publicJSON(t, "beta-shop", "/_api/v1/collections/products", &betaPage); status != http.StatusOK {
		t.Fatalf("beta public read: %d", status)
	}
	if len(betaPage.Items) != 1 || betaPage.Items[0]["slug"] != "hijack" {
		t.Fatalf("beta items = %+v", betaPage.Items)
	}

	// A third site without the collection returns 404, indistinguishable from a
	// missing collection name.
	third := h.newSite(admin, "Gamma", "gamma-shop")
	_ = third
	missing := h.publicGet("gamma-shop", "/_api/v1/collections/products")
	if missing.Status != http.StatusNotFound || missing.errorCode() != "not_found" {
		t.Fatalf("unknown collection: status=%d code=%s", missing.Status, missing.errorCode())
	}

	// Media is isolated too.
	alphaMedia, _ := h.mediaUpload(admin, first, "image/png", []byte("alpha-image-bytes"))
	if alphaMedia == "" {
		t.Fatal("media upload failed")
	}
	published := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+first+"/media/"+alphaMedia+"/publish",
		map[string]any{"public": true}, withToken(admin))
	if published.Status != http.StatusOK {
		t.Fatalf("publish media: %s", published)
	}
	if status := h.publicGet("alpha-shop", "/_media/"+alphaMedia).Status; status != http.StatusOK {
		t.Fatalf("own media read: %d", status)
	}
	if status := h.publicGet("beta-shop", "/_media/"+alphaMedia).Status; status != http.StatusNotFound {
		t.Fatalf("cross-site media read: %d", status)
	}
}

// TestA003_01_LazyDatabaseInitialization proves that a site created before
// stage 003 gets its database on first use, once, under concurrency.
func TestA003_01_LazyDatabaseInitialization(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Lazy", "lazy-site")

	path := filepath.Join(h.cfg.DataDir, "sites", siteID, "data.sqlite")
	if _, err := os.Stat(path); err == nil {
		t.Fatal("site database must not exist before first data access")
	}

	done := make(chan int, 8)
	for i := 0; i < 8; i++ {
		go func() {
			status, _, _, err := h.rawRequest(http.MethodGet, managementHost,
				"/management/v1/sites/"+siteID+"/schema", nil, withToken(admin))
			if err != nil {
				done <- 0
				return
			}
			done <- status
		}()
	}
	for i := 0; i < 8; i++ {
		if status := <-done; status != http.StatusOK {
			t.Fatalf("concurrent schema read status = %d", status)
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database was not created: %v", err)
	}
	if revision := h.schemaRevision(admin, siteID); revision != 1 {
		t.Fatalf("initial revision = %d", revision)
	}

	// The same handle is reused: opening twice must not reset the revision.
	h.applySchema(admin, siteID, collectionSchema(""))
	handle, err := h.app.SiteDB.Acquire(context.Background(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	handle.Release()
	if revision := h.schemaRevision(admin, siteID); revision != 2 {
		t.Fatalf("revision after schema apply = %d", revision)
	}
}

// TestA003_01_ReservedNamesAreRejected keeps platform tables unreachable.
func TestA003_01_ReservedNamesAreRejected(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Reserved", "reserved-site")

	for _, name := range []string{"schema", "media", "journal", "sqlite_sequence", "Media"} {
		body := strings.Replace(collectionSchema(""), `"name": "products"`, `"name": "`+name+`"`, 1)
		response := h.request(http.MethodPost, managementHost,
			"/management/v1/sites/"+siteID+"/schema/plan",
			map[string]any{"expected_revision": 1, "schema": body}, withToken(admin))
		if response.Status != http.StatusBadRequest {
			t.Fatalf("reserved name %q accepted: status=%d body=%s", name, response.Status, response)
		}
	}
}
