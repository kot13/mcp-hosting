package tests

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// seoBundle builds a site with good, incomplete, JS-only and broken pages.
func seoBundle(t *testing.T) []byte {
	t.Helper()
	manifest := `{"schema_version":1,"name":"SEO Site","public_dir":"public",
	  "site":{"language":"ru","title":"SEO Site","description":"Описание из манифеста","business_type":"local_business"}}`
	return makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(manifest)},
		{Name: "public/index.html", Body: []byte(`<!doctype html><html><head></head><body><h1>Главная</h1><nav><a href="/about.html">О нас</a><a href="/missing">Битая</a></nav></body></html>`)},
		{Name: "public/about.html", Body: []byte(`<!doctype html><html lang="ru"><head><title>Своё название</title><link rel="canonical" href="https://user.example/about"></head><body>О нас</body></html>`)},
		{Name: "public/app.html", Body: []byte(`<!doctype html><html><head><title>App</title></head><body><div id="app"></div><script src="/app.js"></script></body></html>`)},
		{Name: "public/404.html", Body: []byte(`<!doctype html><html><head><title>Не найдено</title></head><body>404</body></html>`)},
		{Name: "public/noindex.html", Body: []byte(`<!doctype html><html><head><title>Скрыто</title><meta name="robots" content="noindex"></head><body>hidden</body></html>`)},
	})
}

func publishSite(t *testing.T, h *harness, admin, slug string, data []byte) string {
	t.Helper()
	siteID := h.newSite(admin, "SEO Site", slug)
	depID := h.prepareAndUpload(admin, siteID, data)
	if response := h.validateDeployment(admin, siteID, depID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, depID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}
	return siteID
}

// TestA006_06_SEOProcessing proves conservative metadata completion, justified
// JSON-LD, sitemap/robots generation and preservation of valid user tags.
func TestA006_06_SEOProcessing(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := publishSite(t, h, admin, "seo-site", seoBundle(t))

	index := h.request(http.MethodGet, "seo-site.localhost", "/", nil)
	if index.Status != http.StatusOK {
		t.Fatalf("index: %d", index.Status)
	}
	page := string(index.Body)
	if !strings.Contains(page, `name="description"`) || !strings.Contains(page, `content="Описание из манифеста"`) {
		t.Fatalf("description was not added: %s", page)
	}
	if !strings.Contains(page, `application/ld+json`) || !strings.Contains(page, `"@type":"LocalBusiness"`) {
		t.Fatalf("justified JSON-LD is missing: %s", page)
	}
	if !strings.Contains(page, `rel="canonical"`) {
		t.Fatal("canonical was not added")
	}
	// A valid user-provided title and canonical are never overwritten.
	about := h.request(http.MethodGet, "seo-site.localhost", "/about.html", nil)
	if !strings.Contains(string(about.Body), "<title>Своё название</title>") {
		t.Fatalf("user title was overwritten: %s", about.Body)
	}
	if !strings.Contains(string(about.Body), "https://user.example/about") {
		t.Fatalf("user canonical was overwritten: %s", about.Body)
	}

	sitemap := h.request(http.MethodGet, "seo-site.localhost", "/sitemap.xml", nil)
	if sitemap.Status != http.StatusOK {
		t.Fatalf("sitemap: %d", sitemap.Status)
	}
	if ct := sitemap.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/xml") {
		t.Fatalf("sitemap content type = %q", ct)
	}
	body := string(sitemap.Body)
	// The XML declaration must be the first bytes: an XML comment before it
	// makes the document unparseable (already-fixed production bug).
	if !strings.HasPrefix(body, "<?xml") {
		preview := body
		if len(preview) > 80 {
			preview = preview[:80]
		}
		t.Fatalf("sitemap does not start with the XML declaration: %q", preview)
	}
	for _, want := range []string{"<loc>http://seo-site.localhost:8080/</loc>", "<loc>http://seo-site.localhost:8080/about.html</loc>"} {
		if !strings.Contains(body, want) {
			t.Fatalf("sitemap misses %s: %s", want, body)
		}
	}
	for _, unwanted := range []string{"/404", "/noindex"} {
		if strings.Contains(body, unwanted) {
			t.Fatalf("sitemap contains %s: %s", unwanted, body)
		}
	}
	robots := h.request(http.MethodGet, "seo-site.localhost", "/robots.txt", nil)
	if robots.Status != http.StatusOK || strings.HasPrefix(string(robots.Body), "<!--") || !strings.Contains(string(robots.Body), "Sitemap: http://seo-site.localhost:8080/sitemap.xml") {
		t.Fatalf("robots: %d %s", robots.Status, robots.Body)
	}

	report := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteID+"/seo", nil, withToken(admin))
	if report.Status != http.StatusOK {
		t.Fatalf("seo report: %s", report)
	}
	if !strings.Contains(string(report.Body), "broken internal link") || !strings.Contains(string(report.Body), "JavaScript-only") {
		t.Fatalf("report missed issues: %s", report.Body)
	}

	session := h.mcpConnect(t, admin)
	audit := callToolOK(t, session, "audit_seo", map[string]any{"site_id": siteID})
	auditReport, _ := audit["report"].(map[string]any)
	if auditReport["valid"] != false {
		t.Fatalf("audit_seo did not report the broken link: %+v", auditReport)
	}
}

// TestA006_07_PrimaryDomainUpdatesCanonical proves canonical/sitemap follow the
// single public domain of the site and that preview stays out of the index.
func TestA006_07_PrimaryDomainUpdatesCanonical(t *testing.T) {
	h, resolver, probe := newDomainHarness(t)
	admin := h.bootstrapAdmin()
	siteID := publishSite(t, h, admin, "seo-domain", seoBundle(t))

	add := h.request(http.MethodPost, managementHost, "/management/v1/sites/"+siteID+"/domains",
		map[string]string{"hostname": "shop.example.com"}, withToken(admin))
	if add.Status != http.StatusCreated {
		t.Fatalf("add domain: %s", add)
	}
	var added struct {
		DNS struct {
			TXTValue string `json:"txt_value"`
		} `json:"dns"`
	}
	add.decode(t, &added)
	resolver.set("_mch.shop.example.com", added.DNS.TXTValue)
	probe.enable("shop.example.com")
	verified := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/domains/shop.example.com/verify", nil, withToken(admin))
	if verified.Status != http.StatusOK {
		t.Fatalf("verify: %s", verified)
	}
	if !strings.Contains(string(verified.Body), `"status":"active"`) {
		t.Fatalf("domain is not active: %s", verified)
	}

	robots := h.request(http.MethodGet, "shop.example.com", "/robots.txt", nil)
	if robots.Status != http.StatusOK || !strings.Contains(string(robots.Body), "Sitemap: http://shop.example.com:8080/sitemap.xml") {
		t.Fatalf("robots after domain verification: %s", robots)
	}

	sitemap := h.request(http.MethodGet, "shop.example.com", "/sitemap.xml", nil)
	if sitemap.Status != http.StatusOK {
		t.Fatalf("sitemap on custom domain: %d", sitemap.Status)
	}
	if !strings.Contains(string(sitemap.Body), "http://shop.example.com:8080/about.html") {
		t.Fatalf("sitemap does not name the single public domain: %s", sitemap.Body)
	}
	index := h.request(http.MethodGet, "shop.example.com", "/", nil)
	if !strings.Contains(string(index.Body), `http://shop.example.com:8080/`) {
		t.Fatalf("canonical does not name the single public domain: %s", index.Body)
	}
	// The slug host is retired: one site is reachable under one domain only,
	// and its sitemap no longer mentions the old host.
	if page := h.getNoRedirect("seo-domain.localhost", "/"); page.Status != http.StatusMovedPermanently {
		t.Fatalf("retired slug host = %d, want 301", page.Status)
	}
	if strings.Contains(string(sitemap.Body), "seo-domain.localhost") {
		t.Fatalf("sitemap still mentions the retired slug host: %s", sitemap.Body)
	}

	// A persisted overlay from before activation must also use the verified host.
	release, err := h.app.Deployments.ResolveActive(context.Background(), "seo-domain")
	if err != nil {
		t.Fatal(err)
	}
	stale := strings.ReplaceAll(string(sitemap.Body), "shop.example.com", "seo-domain.localhost")
	if err := os.WriteFile(filepath.Join(release.OverlayDir, "sitemap.xml"), []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	sitemap = h.request(http.MethodGet, "shop.example.com", "/sitemap.xml", nil)
	if sitemap.Status != http.StatusOK || !strings.Contains(string(sitemap.Body), "http://shop.example.com:8080/about.html") ||
		strings.Contains(string(sitemap.Body), "seo-domain.localhost") {
		t.Fatalf("persisted sitemap did not follow the verified host: %s", sitemap)
	}

	// Preview is explicitly excluded from indexing.
	active := h.activeDeployment(admin, siteID)
	if active == "" {
		t.Fatal("site has no active deployment")
	}
	preview := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/deployments/"+active+"/preview", nil, withToken(admin))
	if preview.Status != http.StatusOK {
		t.Fatalf("preview issue: %s", preview)
	}
	var link previewEnvelope
	preview.decode(t, &link)
	if !strings.Contains(link.PreviewURL, "/_platform/preview/") {
		t.Fatalf("preview link is empty: %s", preview)
	}
	parsed, err := url.Parse(link.PreviewURL)
	if err != nil {
		t.Fatal(err)
	}
	// Preview follows the public domain of the site.
	if parsed.Host != "shop.example.com:8080" {
		t.Fatalf("preview host = %q, want the site's public domain", parsed.Host)
	}
	previewPage := h.request(http.MethodGet, "shop.example.com", parsed.Path, nil)
	if previewPage.Status != http.StatusOK {
		t.Fatalf("preview page: %d", previewPage.Status)
	}
	if robots := previewPage.Header.Get("X-Robots-Tag"); !strings.Contains(robots, "noindex") {
		t.Fatalf("preview X-Robots-Tag = %q", robots)
	}
}
