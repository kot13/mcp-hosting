package httpapi

import (
	"net/http"
	"testing"

	"mcp-hosting/internal/platform/dynamic/planner"
	"mcp-hosting/internal/platform/dynamic/resolver"
	"mcp-hosting/internal/platform/dynamic/routes"
)

func int64Ptr(v int64) *int64 { return &v }
func intPtr(v int) *int       { return &v }

func TestParseQueryParameters(t *testing.T) {
	limits := DefaultDynamicPagesLimits()
	declared := map[string]routes.QueryParameter{
		"page": {Type: "integer", Min: int64Ptr(1), Default: func() *any { var v any = int64(1); return &v }()},
		"sort": {Type: "string", MaxLength: intPtr(16)},
		"new":  {Type: "boolean"},
	}

	t.Run("defaults applied", func(t *testing.T) {
		got, err := parseQueryParameters(declared, "", limits)
		if err != nil {
			t.Fatal(err)
		}
		if got["page"].Value != int64(1) || !got["page"].Present {
			t.Fatalf("page default = %+v", got["page"])
		}
		if got["sort"].Present {
			t.Fatal("sort should be absent")
		}
	})

	t.Run("typed values", func(t *testing.T) {
		got, err := parseQueryParameters(declared, "page=3&sort=title&new=true&utm_source=x", limits)
		if err != nil {
			t.Fatal(err)
		}
		if got["page"].Value != int64(3) {
			t.Fatalf("page = %+v", got["page"])
		}
		if got["sort"].Value != "title" {
			t.Fatalf("sort = %+v", got["sort"])
		}
		if got["new"].Value != true {
			t.Fatalf("new = %+v", got["new"])
		}
		if _, ok := got["utm_source"]; ok {
			t.Fatal("unknown key must not enter the context")
		}
	})

	t.Run("invalid values are 400", func(t *testing.T) {
		for _, raw := range []string{"page=0", "page=abc", "page=1&page=2", "new=yes", "sort=0123456789012345678"} {
			if _, err := parseQueryParameters(declared, raw, limits); err == nil {
				t.Fatalf("expected 400 for %q", raw)
			} else if err.status != 400 {
				t.Fatalf("status for %q = %d", raw, err.status)
			}
		}
	})

	t.Run("oversized query is 400", func(t *testing.T) {
		small := limits
		small.MaxQueryBytes = 8
		if _, err := parseQueryParameters(declared, "page=1&sort=title", small); err == nil {
			t.Fatal("expected rejection of oversized query")
		}
	})

	t.Run("too many params", func(t *testing.T) {
		small := limits
		small.MaxQueryParams = 1
		if _, err := parseQueryParameters(declared, "page=1&sort=x", small); err == nil {
			t.Fatal("expected rejection for too many params")
		}
	})

	t.Run("malformed escape", func(t *testing.T) {
		if _, err := parseQueryParameters(declared, "page=%zz", limits); err == nil {
			t.Fatal("expected malformed query rejection")
		}
	})
}

func TestCanonicalURL(t *testing.T) {
	doc, issues := routes.Parse([]byte(`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"catalog","path":"/catalog/","template":"pages/c.html","query_parameters":{"page":{"type":"integer","min":1,"default":1}},"queries":{"products":{"collection":"products","mode":"many","fields":["id"],"pagination":{"type":"page","page_size":2,"parameter":"page"}}}}]}`), 1<<20)
	for _, is := range issues {
		if is.Severity == "error" {
			t.Fatalf("parse: %+v", is)
		}
	}
	cr := &planner.CompiledRoute{Route: doc.Routes[0]}
	// page=1 (default) is omitted from the canonical URL.
	page1 := map[string]resolver.QueryValue{"page": {Type: "integer", Present: true, Value: int64(1)}}
	if got := canonicalURL("https://s.example", "/catalog/", cr, page1); got != "https://s.example/catalog/" {
		t.Fatalf("canonical page1 = %q", got)
	}
	// page=2 is included.
	page2 := map[string]resolver.QueryValue{"page": {Type: "integer", Present: true, Value: int64(2)}}
	if got := canonicalURL("https://s.example", "/catalog/", cr, page2); got != "https://s.example/catalog/?page=2" {
		t.Fatalf("canonical page2 = %q", got)
	}
}

func TestURLUnescape(t *testing.T) {
	if got, err := urlQueryUnescape("a+b%20c"); err != nil || got != "a b c" {
		t.Fatalf("unescape = %q, %v", got, err)
	}
	if _, err := urlUnescape("%zz"); err == nil {
		t.Fatal("expected invalid escape error")
	}
}

// F9: in preview every request-scoped URL the helpers build must stay inside
// the signed preview prefix, otherwise a reviewer of a new release silently
// navigates to the published version.
func TestPreviewPrefixReconstruction(t *testing.T) {
	token := "abcdefghijklmnop"
	cases := map[string]string{
		"/_platform/preview/" + token + "/products/bike/": "/_platform/preview/" + token,
		"/_platform/preview/" + token + "/":               "/_platform/preview/" + token,
		"/_platform/preview/" + token + "/a/b?x=1":        "/_platform/preview/" + token,
	}
	for path, want := range cases {
		r, err := http.NewRequest(http.MethodGet, "http://site.local"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := previewPrefix(true, r); got != want {
			t.Fatalf("previewPrefix(%q) = %q, want %q", path, got, want)
		}
	}
	r, _ := http.NewRequest(http.MethodGet, "http://site.local/products/bike/", nil)
	if got := previewPrefix(false, r); got != "" {
		t.Fatalf("production prefix = %q, want empty", got)
	}
}
