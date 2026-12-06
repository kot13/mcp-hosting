package httpapi

import (
	"context"
	"encoding/xml"
	"testing"

	"mcp-hosting/internal/platform/dynamic/routes"
)

type sitemapDoc struct {
	XMLName xml.Name `xml:"urlset"`
	URLs    []struct {
		Loc string `xml:"loc"`
	} `xml:"url"`
}

func parseSitemap(t *testing.T, body []byte) sitemapDoc {
	t.Helper()
	var doc sitemapDoc
	if err := xml.Unmarshal(body, &doc); err != nil {
		t.Fatalf("sitemap is not valid XML: %v\n%s", err, body)
	}
	return doc
}

// F8: the dynamic sitemap must contain the release's static pages and the
// literal routes declared with sitemap: true, not only the parameterized
// enumerations.
func TestDynamicSitemapKeepsStaticAndLiteralRoutes(t *testing.T) {
	static := `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <url><loc>https://shop.example/</loc></url>
  <url><loc>https://shop.example/about/</loc></url>
</urlset>
`
	dynamic := []string{"https://shop.example/products/bike/"}
	literal := []string{"https://shop.example/catalog/"}

	staticURLs, err := sitemapLocations([]string{static})
	if err != nil {
		t.Fatalf("static sitemap: %v", err)
	}
	body, err := mergeSitemap(context.Background(), "https://shop.example", staticURLs, dynamic, literal, sitemapOutput{maxBytes: 10 << 20, maxURLs: 10000})
	if err != nil {
		t.Fatalf("mergeSitemap: %v", err)
	}
	doc := parseSitemap(t, body)
	got := map[string]bool{}
	for _, u := range doc.URLs {
		got[u.Loc] = true
	}
	for _, want := range []string{
		"https://shop.example/",
		"https://shop.example/about/",
		"https://shop.example/catalog/",
		"https://shop.example/products/bike/",
	} {
		if !got[want] {
			t.Fatalf("sitemap is missing %s: %v", want, got)
		}
	}
	if len(got) != 4 {
		t.Fatalf("unexpected urls: %v", got)
	}
}

// F8: merging is a set operation: duplicates from static and dynamic sources
// collapse, and the output is stably ordered.
func TestMergeSitemapDeduplicates(t *testing.T) {
	static := `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <url><loc>https://shop.example/catalog/</loc></url>
</urlset>
`
	staticURLs, err := sitemapLocations([]string{static})
	if err != nil {
		t.Fatal(err)
	}
	body, err := mergeSitemap(context.Background(), "https://shop.example", staticURLs,
		[]string{"https://shop.example/catalog/", "https://shop.example/a/"},
		[]string{"https://shop.example/catalog/"}, sitemapOutput{maxBytes: 10 << 20, maxURLs: 10000})
	if err != nil {
		t.Fatal(err)
	}
	doc := parseSitemap(t, body)
	if len(doc.URLs) != 2 {
		t.Fatalf("want 2 unique urls, got %d: %+v", len(doc.URLs), doc.URLs)
	}
	if doc.URLs[0].Loc != "https://shop.example/a/" || doc.URLs[1].Loc != "https://shop.example/catalog/" {
		t.Fatalf("unstable order: %+v", doc.URLs)
	}
}

// F8: a malformed static sitemap must not be silently dropped from the merge.
func TestMergeSitemapRejectsMalformedStatic(t *testing.T) {
	if _, err := sitemapLocations([]string{"<urlset><url>"}); err == nil {
		t.Fatal("malformed static sitemap must be reported")
	}
}

// F8: literal routes flagged for the sitemap are enumerated without a query.
func TestLiteralSitemapURLs(t *testing.T) {
	doc := &routes.Doc{Routes: []routes.Route{
		{Name: "catalog", Path: "/catalog/", Template: "pages/c.html", Sitemap: &routes.Sitemap{Enabled: true}},
		{Name: "hidden", Path: "/hidden/", Template: "pages/c.html", Sitemap: &routes.Sitemap{Enabled: false}},
		{Name: "off", Path: "/off/", Template: "pages/c.html"},
	}}
	got := literalSitemapURLs("https://shop.example", doc)
	if len(got) != 1 || got[0] != "https://shop.example/catalog/" {
		t.Fatalf("literal sitemap urls = %v", got)
	}
	// A parameterized route is enumerated from data, never as a literal.
	doc.Routes = append(doc.Routes, routes.Route{Name: "p", Path: "/p/{slug}/", Template: "pages/c.html",
		Sitemap: &routes.Sitemap{Enabled: true}})
	if got := literalSitemapURLs("https://shop.example", doc); len(got) != 1 {
		t.Fatalf("parameterized route leaked into literals: %v", got)
	}
}
