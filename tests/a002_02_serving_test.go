package tests

import (
	"net/http"
	"strings"
	"testing"
)

// A002-02: clean URLs, CSS/JS, configured 404, HEAD, conditional GET and
// reserved paths behave as documented.
func TestA002_02_ServingContract(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Serving Site", "serving")
	host := "serving.localhost"
	h.deployBundle(admin, siteID, zipFixture(t, "plain"))

	// Clean URL: directory index without trailing slash redirects, with slash
	// serves the file.
	redirect := h.getNoRedirect(host, "/catalog")
	if redirect.Status != http.StatusMovedPermanently {
		t.Fatalf("clean URL redirect: status=%d body=%s", redirect.Status, redirect)
	}
	if location := redirect.Header.Get("Location"); location != "/catalog/" {
		t.Fatalf("redirect location = %q", location)
	}
	catalog := h.request(http.MethodGet, host, "/catalog/", nil)
	if catalog.Status != http.StatusOK || !contains(catalog.Body, `data-fixture="plain-catalog"`) {
		t.Fatalf("catalog: status=%d body=%s", catalog.Status, catalog)
	}
	if contentType := catalog.Header.Get("Content-Type"); contentType != "text/html; charset=utf-8" {
		t.Fatalf("catalog content type = %q", contentType)
	}

	// CSS/JS are served with correct MIME types.
	css := h.request(http.MethodGet, host, "/assets/style.css", nil)
	if css.Status != http.StatusOK || !strings.HasPrefix(css.Header.Get("Content-Type"), "text/css") {
		t.Fatalf("css: status=%d type=%q", css.Status, css.Header.Get("Content-Type"))
	}
	js := h.request(http.MethodGet, host, "/assets/app.js", nil)
	if js.Status != http.StatusOK || !strings.HasPrefix(js.Header.Get("Content-Type"), "text/javascript") {
		t.Fatalf("js: status=%d type=%q", js.Status, js.Header.Get("Content-Type"))
	}

	// Configured 404 page with the correct status code.
	missing := h.request(http.MethodGet, host, "/does-not-exist", nil)
	if missing.Status != http.StatusNotFound {
		t.Fatalf("404 status = %d", missing.Status)
	}
	if !contains(missing.Body, `data-fixture="plain-404"`) {
		t.Fatalf("configured 404 page was not served: %s", missing)
	}
	if contentType := missing.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "text/html") {
		t.Fatalf("404 content type = %q", contentType)
	}

	// HEAD returns headers without a body.
	head := h.request(http.MethodHead, host, "/", nil)
	if head.Status != http.StatusOK {
		t.Fatalf("HEAD status = %d", head.Status)
	}
	if len(head.Body) != 0 {
		t.Fatalf("HEAD body = %d bytes", len(head.Body))
	}
	if head.Header.Get("ETag") == "" || head.Header.Get("Content-Length") == "" {
		t.Fatalf("HEAD headers: %v", head.Header)
	}

	// Conditional GET by ETag and by Last-Modified.
	index := h.request(http.MethodGet, host, "/", nil)
	etag := index.Header.Get("ETag")
	if etag == "" {
		t.Fatal("index has no ETag")
	}
	notModified := h.request(http.MethodGet, host, "/", nil, withHeader("If-None-Match", etag))
	if notModified.Status != http.StatusNotModified {
		t.Fatalf("If-None-Match status = %d", notModified.Status)
	}
	if len(notModified.Body) != 0 {
		t.Fatal("304 response has a body")
	}
	lastModified := index.Header.Get("Last-Modified")
	if lastModified == "" {
		t.Fatal("index has no Last-Modified")
	}
	cached := h.request(http.MethodGet, host, "/", nil, withHeader("If-Modified-Since", lastModified))
	if cached.Status != http.StatusNotModified {
		t.Fatalf("If-Modified-Since status = %d", cached.Status)
	}

	// Cache policy: HTML is revalidated, non-hashed assets are short-lived.
	if cc := index.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("HTML Cache-Control = %q", cc)
	}
	if cc := css.Header.Get("Cache-Control"); !strings.Contains(cc, "max-age=3600") {
		t.Fatalf("CSS Cache-Control = %q", cc)
	}

	// Reserved platform paths never serve site files.
	for _, reserved := range []string{
		"/_api/sites", "/_forms/contact", "/_media/logo.png", "/_analytics/collect", "/_platform/other",
	} {
		response := h.request(http.MethodGet, host, reserved, nil)
		if response.Status != http.StatusNotFound {
			t.Fatalf("reserved path %s status=%d", reserved, response.Status)
		}
		if contains(response.Body, "Plain HTML Site") {
			t.Fatalf("reserved path %s served site content", reserved)
		}
	}

	// Path traversal, including encoded variants, is rejected.
	for _, traversal := range []string{
		"/assets/%2e%2e/manifest.json",
		"/assets/%2e%2e/%2e%2e/platform.sqlite",
		"/..%2fmanifest.json",
	} {
		response := h.request(http.MethodGet, host, traversal, nil)
		if response.Status != http.StatusNotFound {
			t.Fatalf("traversal %s status=%d body=%s", traversal, response.Status, response)
		}
	}

	// No SPA fallback: unknown paths return the 404 page, not index.html.
	if contains(missing.Body, `data-fixture="plain"`) && !contains(missing.Body, `data-fixture="plain-404"`) {
		t.Fatal("unknown path fell back to index.html")
	}
}

// TestA002_02_HashedAssetsAreImmutable checks the stronger cache policy for
// content-hashed build assets (Astro/Vite output).
func TestA002_02_HashedAssetsAreImmutable(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Immutable Site", "immutable")
	h.deployBundle(admin, siteID, zipFixture(t, "vite"))

	asset := h.request(http.MethodGet, "immutable.localhost", "/assets/index-2f3a4b5c.js", nil)
	if asset.Status != http.StatusOK {
		t.Fatalf("asset status = %d", asset.Status)
	}
	if cc := asset.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("hashed asset Cache-Control = %q", cc)
	}
	if etag := asset.Header.Get("ETag"); !strings.HasPrefix(etag, `"sha256-`) {
		t.Fatalf("asset ETag = %q", etag)
	}
}
