package httpapi

import (
	"encoding/xml"
	"strings"
	"testing"
)

type urlset struct {
	XMLName xml.Name `xml:"urlset"`
	URLs    []struct {
		Loc string `xml:"loc"`
	} `xml:"url"`
}

func TestBuildSitemapXML(t *testing.T) {
	body, err := buildSitemapXML([]string{
		"https://s.example/catalog/",
		"https://s.example/products/bike/",
		"https://s.example/a?b=1&c=2", // must be XML-escaped
	})
	if err != nil {
		t.Fatal(err)
	}
	// The document must be well-formed XML and parse into the urlset.
	var parsed urlset
	if err := xml.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("sitemap is not well-formed XML: %v\n%s", err, body)
	}
	if len(parsed.URLs) != 3 {
		t.Fatalf("urls = %d", len(parsed.URLs))
	}
	if parsed.URLs[2].Loc != "https://s.example/a?b=1&c=2" {
		t.Fatalf("escaping roundtrip failed: %q", parsed.URLs[2].Loc)
	}
	if !strings.HasPrefix(string(body), `<?xml version="1.0" encoding="UTF-8"?>`) {
		t.Fatalf("xml declaration must be first: %s", body[:40])
	}
}

func TestBuildSitemapXMLSkipsNUL(t *testing.T) {
	body, err := buildSitemapXML([]string{"https://s.example/ok/", "https://s.example/bad\x00/"})
	if err != nil {
		t.Fatal(err)
	}
	var parsed urlset
	if err := xml.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.URLs) != 1 {
		t.Fatalf("urls = %d, want 1 (NUL skipped)", len(parsed.URLs))
	}
}
