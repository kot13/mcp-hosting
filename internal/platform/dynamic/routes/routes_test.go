package routes

import (
	"strings"
	"testing"
)

const catalogDoc = `{
  "schema_version": 1,
  "template_engine": "go-html-v1",
  "routes": [
    {
      "name": "catalog",
      "path": "/catalog/",
      "template": "pages/catalog.html",
      "query_parameters": {"page": {"type": "integer", "min": 1, "default": 1}},
      "queries": {
        "products": {
          "collection": "products",
          "mode": "many",
          "fields": ["id", "slug", "title", "price_minor"],
          "sort": "title",
          "pagination": {"type": "page", "page_size": 24, "parameter": "page"}
        }
      },
      "sitemap": true
    },
    {
      "name": "product",
      "path": "/products/{slug}/",
      "template": "pages/product.html",
      "queries": {
        "product": {
          "collection": "products",
          "mode": "one",
          "fields": ["id", "slug", "title"],
          "filter": {"slug": {"from": "route.slug"}},
          "required": true
        }
      },
      "sitemap": {"query": "product", "params": {"slug": "slug"}}
    }
  ]
}`

func TestParseValidCatalog(t *testing.T) {
	doc, issues := Parse([]byte(catalogDoc), 1<<20)
	for _, is := range issues {
		if is.Severity == "error" {
			t.Fatalf("unexpected error: %+v", is)
		}
	}
	if len(doc.Routes) != 2 {
		t.Fatalf("routes = %d, want 2", len(doc.Routes))
	}
	if doc.Routes[0].Name != "catalog" || doc.Routes[1].Name != "product" {
		t.Fatalf("routes = %+v", doc.Routes)
	}
	// Sitemap object decoding.
	s := doc.Routes[1].Sitemap
	if s == nil || !s.IsObject || s.Query != "product" || s.Params["slug"] != "slug" {
		t.Fatalf("sitemap = %+v", s)
	}
	// Sitemap boolean decoding.
	if doc.Routes[0].Sitemap == nil || !doc.Routes[0].Sitemap.Enabled || doc.Routes[0].Sitemap.IsObject {
		t.Fatalf("catalog sitemap = %+v", doc.Routes[0].Sitemap)
	}
	// Filter binding decoding.
	pf := doc.Routes[1].Queries["product"].Filter["slug"]
	if !pf.IsBinding || pf.Binding.From != "route.slug" {
		t.Fatalf("product filter = %+v", pf)
	}
}

func TestParseNegative(t *testing.T) {
	cases := map[string]struct {
		body string
		want string
	}{
		"wrong version": {
			`{"schema_version":2,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/","template":"pages/x.html"}]}`,
			"unsupported_schema_version",
		},
		"unknown field": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/","template":"pages/x.html","evil":true}]}`,
			"unsupported_field",
		},
		"wrong engine": {
			`{"schema_version":1,"template_engine":"jinja","routes":[{"name":"r","path":"/x/","template":"pages/x.html"}]}`,
			"unsupported_template_engine",
		},
		"empty routes": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[]}`,
			"invalid_dynamic_route",
		},
		"bad name": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"BadName","path":"/x/","template":"pages/x.html"}]}`,
			"invalid_dynamic_route",
		},
		"duplicate name": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/","template":"pages/x.html"},{"name":"r","path":"/y/","template":"pages/y.html"}]}`,
			"invalid_dynamic_route",
		},
		"relative path": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"catalog/","template":"pages/x.html"}]}`,
			"invalid_dynamic_route",
		},
		"no trailing slash": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/catalog","template":"pages/x.html"}]}`,
			"invalid_dynamic_route",
		},
		"repeated param": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/{id}/{id}/","template":"pages/x.html"}]}`,
			"invalid_dynamic_route",
		},
		"nested template dir": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/","template":"templates/x.html"}]}`,
			"invalid_dynamic_route",
		},
		"star projection": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/","template":"pages/x.html","queries":{"q":{"collection":"products","mode":"many","fields":["*"]}}}]}`,
			"invalid_query_binding",
		},
		"empty projection": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/","template":"pages/x.html","queries":{"q":{"collection":"products","mode":"many","fields":[]}}}]}`,
			"invalid_query_binding",
		},
		"bad mode": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/","template":"pages/x.html","queries":{"q":{"collection":"products","mode":"all","fields":["id"]}}}]}`,
			"invalid_query_binding",
		},
		"limit and pagination": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/","template":"pages/x.html","queries":{"q":{"collection":"products","mode":"many","fields":["id"],"limit":10,"pagination":{"type":"page","page_size":5,"parameter":"page"}}}}]}`,
			"invalid_query_binding",
		},
		"reserved alias": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/","template":"pages/x.html","queries":{"query":{"collection":"products","mode":"many","fields":["id"]}}}]}`,
			"invalid_query_binding",
		},
		"undeclared route param binding": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/{slug}/","template":"pages/x.html","queries":{"q":{"collection":"products","mode":"one","fields":["id"],"filter":{"x":{"from":"route.nope"}}}}}]}`,
			"invalid_query_binding",
		},
		"cycle": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/","template":"pages/x.html","queries":{"a":{"collection":"products","mode":"one","fields":["category_id"],"filter":{"category_id":{"from":"queries.b.id"}}},"b":{"collection":"categories","mode":"one","fields":["id"],"filter":{"id":{"from":"queries.a.category_id"}}}}}]}`,
			"invalid_query_binding",
		},
		"many dependency": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/","template":"pages/x.html","queries":{"a":{"collection":"products","mode":"many","fields":["id"]},"b":{"collection":"products","mode":"one","fields":["id"],"filter":{"id":{"from":"queries.a.id"}}}}}]}`,
			"invalid_query_binding",
		},
		"param sitemap with boolean true": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/{slug}/","template":"pages/x.html","queries":{"p":{"collection":"products","mode":"one","fields":["id","slug"],"filter":{"slug":{"from":"route.slug"}}}},"sitemap":true}]}`,
			"invalid_sitemap_binding",
		},
		"sitemap unknown query": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/{slug}/","template":"pages/x.html","queries":{"p":{"collection":"products","mode":"one","fields":["id","slug"],"filter":{"slug":{"from":"route.slug"}}}},"sitemap":{"query":"missing","params":{"slug":"slug"}}}]}`,
			"invalid_sitemap_binding",
		},
		"sitemap uncovered param": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/{slug}/","template":"pages/x.html","queries":{"p":{"collection":"products","mode":"one","fields":["id","slug"],"filter":{"slug":{"from":"route.slug"}}}},"sitemap":{"query":"p","params":{"other":"id"}}}]}`,
			"invalid_sitemap_binding",
		},
		"bad query param type": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/","template":"pages/x.html","query_parameters":{"p":{"type":"float"}}}]}`,
			"invalid_query_parameter",
		},
		"min on string param": {
			`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/","template":"pages/x.html","query_parameters":{"p":{"type":"string","min":1}}}]}`,
			"invalid_query_parameter",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, issues := Parse([]byte(tc.body), 1<<20)
			if len(issues) == 0 {
				t.Fatalf("expected a validation error containing %q, got none", tc.want)
			}
			found := false
			for _, is := range issues {
				if is.Severity == "error" && is.Code == tc.want {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected code %q, got %+v", tc.want, issues)
			}
		})
	}
}

func TestParseRejectsTooLarge(t *testing.T) {
	_, issues := Parse([]byte(catalogDoc), 16)
	if len(issues) == 0 || issues[0].Code != "quota_exceeded" {
		t.Fatalf("expected quota_exceeded, got %+v", issues)
	}
}

func TestParseRejectsNonUTF8(t *testing.T) {
	_, issues := Parse([]byte{0xff, 0xfe, 0xfd}, 1<<20)
	if len(issues) == 0 || issues[0].Code != "invalid_routes" {
		t.Fatalf("expected invalid_routes, got %+v", issues)
	}
}

func TestParseRejectsTrailingGarbage(t *testing.T) {
	_, issues := Parse([]byte(`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/","template":"pages/x.html"}]} x`), 1<<20)
	if len(issues) == 0 || issues[0].Code != "invalid_routes" {
		t.Fatalf("expected invalid_routes, got %+v", issues)
	}
}

func TestParsePath(t *testing.T) {
	valid := []string{"/", "/catalog/", "/products/{slug}/", "/categories/{slug}/products/{pid}/"}
	for _, p := range valid {
		if _, _, ok := parsePath(p); !ok {
			t.Errorf("parsePath(%q) should be valid", p)
		}
	}
	invalid := []string{"", "catalog", "/catalog", "/a//b/", "/a/{slug}/{slug}/", "/a/{slug", "/a/slug}/", "/a b/", "/a/%2e/"}
	for _, p := range invalid {
		if _, _, ok := parsePath(p); ok {
			t.Errorf("parsePath(%q) should be invalid", p)
		}
	}
}

func TestTopoCheck(t *testing.T) {
	acyclic := map[string][]string{"a": {"b"}, "b": {"c"}, "c": {}}
	if cyc := topoCheck(acyclic); cyc != "" {
		t.Fatalf("expected acyclic, got cycle %q", cyc)
	}
	cyclic := map[string][]string{"a": {"b"}, "b": {"a"}}
	if cyc := topoCheck(cyclic); !strings.Contains(cyc, "->") {
		t.Fatalf("expected a cycle, got %q", cyc)
	}
}

// Review P1: the sitemap must enumerate exactly the pages SSR serves. Boolean
// sitemap:true on a literal route is emitted unconditionally, but a required one
// query gates the page: when it selects no record SSR answers 404 for a URL the
// sitemap advertises.
func TestSitemapRejectsLiteralRouteWithRequiredOne(t *testing.T) {
	doc := `{"schema_version":1,"template_engine":"go-html-v1","routes":[{
		"name":"home","path":"/","template":"pages/home.html","sitemap":true,
		"queries":{"featured":{"collection":"products","mode":"one","required":true,
			"filter":{"slug":"hero"},"fields":["title"]}}
	}]}`
	_, issues := Parse([]byte(doc), 1<<20)
	var codes []string
	for _, issue := range issues {
		if issue.Severity != "error" {
			continue
		}
		codes = append(codes, issue.Code)
	}
	if len(codes) == 0 {
		t.Fatal("sitemap:true with a required one query was accepted")
	}
	for _, code := range codes {
		if code == "invalid_sitemap_binding" {
			return
		}
	}
	t.Fatalf("expected invalid_sitemap_binding, got %v", codes)
}

// Review P1: SSR treats a one query with no required field as required, so the
// sitemap validator must too. Checking only an explicit true left the mismatch
// open: the route is listed while SSR answers 404 when the record is absent.
func TestSitemapRejectsImplicitlyRequiredOne(t *testing.T) {
	doc := `{"schema_version":1,"template_engine":"go-html-v1","routes":[{
		"name":"home","path":"/","template":"pages/home.html","sitemap":true,
		"queries":{"featured":{"collection":"products","mode":"one",
			"filter":{"slug":"hero"},"fields":["title"]}}
	}]}`
	_, issues := Parse([]byte(doc), 1<<20)
	for _, issue := range issues {
		if issue.Severity == "error" && issue.Code == "invalid_sitemap_binding" {
			return
		}
	}
	t.Fatalf("a one query without required was treated as optional, but SSR requires it: %+v", issues)
}

// An explicitly optional one does not gate the page, so the sitemap may list it.
func TestSitemapAcceptsOptionalOne(t *testing.T) {
	doc := `{"schema_version":1,"template_engine":"go-html-v1","routes":[{
		"name":"home","path":"/","template":"pages/home.html","sitemap":true,
		"queries":{"featured":{"collection":"products","mode":"one","required":false,
			"filter":{"slug":"hero"},"fields":["title"]}}
	}]}`
	for _, issue := range func() []struct{ Code, Severity string } {
		_, issues := Parse([]byte(doc), 1<<20)
		out := make([]struct{ Code, Severity string }, 0, len(issues))
		for _, i := range issues {
			out = append(out, struct{ Code, Severity string }{i.Code, i.Severity})
		}
		return out
	}() {
		if issue.Severity == "error" {
			t.Fatalf("an optional one query was rejected: %+v", issue)
		}
	}
}

// Review P1: the enumerator skips every filter binding except the route
// parameters it substitutes per record. A source query filtered by a query
// parameter therefore enumerates a different set than SSR serves, so the
// declaration must be rejected instead of producing 404 URLs.
func TestSitemapRejectsQueryBoundSourceFilter(t *testing.T) {
	doc := `{"schema_version":1,"template_engine":"go-html-v1","routes":[{
		"name":"product","path":"/products/{slug}/","template":"pages/product.html",
		"query_parameters":{"flag":{"type":"string"}},
		"queries":{"product":{"collection":"products","mode":"one","required":true,
			"filter":{"slug":{"from":"route.slug"},"published":{"from":"query.flag"}},"fields":["slug"]}},
		"sitemap":{"query":"product","params":{"slug":"slug"}}
	}]}`
	for _, issue := range issuesOrEmpty(t, doc) {
		if issue.Code == "invalid_sitemap_binding" {
			return
		}
	}
	t.Fatal("a query-bound sitemap source filter was accepted")
}

// The supported form — a route parameter mapped through sitemap.params — stays
// valid, which the canonical catalogue depends on.
func TestSitemapAcceptsRouteBoundSourceFilter(t *testing.T) {
	doc := `{"schema_version":1,"template_engine":"go-html-v1","routes":[{
		"name":"product","path":"/products/{slug}/","template":"pages/product.html",
		"queries":{"product":{"collection":"products","mode":"one","required":true,
			"filter":{"slug":{"from":"route.slug"}},"fields":["slug"]}},
		"sitemap":{"query":"product","params":{"slug":"slug"}}
	}]}`
	for _, issue := range issuesOrEmpty(t, doc) {
		if issue.Severity == "error" {
			t.Fatalf("the supported route-bound form was rejected: %s %s", issue.Code, issue.Message)
		}
	}
}

func issuesOrEmpty(t *testing.T, doc string) []struct2 {
	t.Helper()
	_, issues := Parse([]byte(doc), 1<<20)
	out := make([]struct2, 0, len(issues))
	for _, i := range issues {
		out = append(out, struct2{Code: i.Code, Severity: i.Severity, Message: i.Message})
	}
	return out
}

type struct2 struct{ Code, Severity, Message string }

// Review P1: a sitemap URL carries no query string. If another query in the
// route needs a parameter that has no default, resolving the listed page
// answers 400, so the whole sitemap is dead links.
func TestSitemapRejectsQueryParameterWithoutDefault(t *testing.T) {
	doc := `{"schema_version":1,"template_engine":"go-html-v1","routes":[{
		"name":"product","path":"/products/{slug}/","template":"pages/product.html",
		"query_parameters":{"page":{"type":"integer","min":1}},
		"queries":{
			"product":{"collection":"products","mode":"one","required":true,"filter":{"slug":{"from":"route.slug"}},"fields":["slug"]},
			"catalog":{"collection":"products","mode":"many","fields":["id"],"filter":{"category_id":{"from":"query.page"}}}},
		"sitemap":{"query":"product","params":{"slug":"slug"}}
	}]}`
	for _, issue := range issuesOrEmpty(t, doc) {
		if issue.Code == "invalid_sitemap_binding" {
			return
		}
	}
	t.Fatal("a required query parameter without a default was accepted on a sitemap route")
}

// With a default, the SSR resolution fills the parameter and the page resolves,
// so the route stays listable.
func TestSitemapAcceptsQueryParameterWithDefault(t *testing.T) {
	doc := `{"schema_version":1,"template_engine":"go-html-v1","routes":[{
		"name":"product","path":"/products/{slug}/","template":"pages/product.html",
		"query_parameters":{"page":{"type":"integer","min":1,"default":1}},
		"queries":{
			"product":{"collection":"products","mode":"one","required":true,"filter":{"slug":{"from":"route.slug"}},"fields":["slug"]},
			"catalog":{"collection":"products","mode":"many","fields":["id"],"filter":{"category_id":{"from":"query.page"}}}},
		"sitemap":{"query":"product","params":{"slug":"slug"}}
	}]}`
	for _, issue := range issuesOrEmpty(t, doc) {
		if issue.Severity == "error" {
			t.Fatalf("a parameter with a default was rejected: %s %s", issue.Code, issue.Message)
		}
	}
}

// Review P1: the required-parameter check applied only to the object form.
// A literal route with boolean sitemap:true whose other query needs a parameter
// without a default still publishes a URL that answers 400.
func TestSitemapBooleanFormRejectsQueryParameterWithoutDefault(t *testing.T) {
	doc := `{"schema_version":1,"template_engine":"go-html-v1","routes":[{
		"name":"catalog","path":"/catalog/","template":"pages/catalog.html","sitemap":true,
		"query_parameters":{"category":{"type":"string"}},
		"queries":{"products":{"collection":"products","mode":"many","fields":["id"],
			"filter":{"category_id":{"from":"query.category"}}}}
	}]}`
	for _, issue := range issuesOrEmpty(t, doc) {
		if issue.Code == "invalid_sitemap_binding" {
			return
		}
	}
	t.Fatal("a boolean sitemap route was allowed to require a query parameter it cannot supply")
}
