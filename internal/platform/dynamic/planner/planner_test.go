package planner

import (
	"testing"

	"mcp-hosting/internal/platform/dynamic/routes"
)

func compileDoc(t *testing.T, body string) (*Table, []string) {
	t.Helper()
	doc, issues := routes.Parse([]byte(body), 1<<20)
	for _, is := range issues {
		if is.Severity == "error" {
			t.Fatalf("routes.Parse error: %+v", is)
		}
	}
	table, issues := Compile(doc, nil)
	for _, is := range issues {
		if is.Severity == "error" {
			t.Fatalf("Compile error: %+v", is)
		}
	}
	return table, nil
}

const validDoc = `{
  "schema_version": 1,
  "template_engine": "go-html-v1",
  "routes": [
    {"name":"home","path":"/","template":"pages/home.html"},
    {"name":"catalog","path":"/catalog/","template":"pages/catalog.html"},
    {"name":"product","path":"/products/{slug}/","template":"pages/product.html","queries":{"p":{"collection":"products","mode":"one","fields":["id","slug"],"filter":{"slug":{"from":"route.slug"}}}}},
    {"name":"category","path":"/categories/{slug}/","template":"pages/category.html"},
    {"name":"multi","path":"/categories/{slug}/products/{pid}/","template":"pages/multi.html"}
  ]
}`

func TestCompileAndMatch(t *testing.T) {
	table, _ := compileDoc(t, validDoc)

	// Literal root.
	if cr, params, ok := table.Match("/"); !ok || cr.Name != "home" || len(params) != 0 {
		t.Fatalf("Match(/) = %+v %+v %v", cr, params, ok)
	}
	// Literal path.
	if cr, params, ok := table.Match("/catalog/"); !ok || cr.Name != "catalog" {
		t.Fatalf("Match(/catalog/) = %+v %+v %v", cr, params, ok)
	}
	// Parameterized.
	cr, params, ok := table.Match("/products/abc-123/")
	if !ok || cr.Name != "product" || params["slug"] != "abc-123" {
		t.Fatalf("Match(/products/abc-123/) = %+v %+v %v", cr, params, ok)
	}
	// Two parameters.
	cr, params, ok = table.Match("/categories/food/products/x1/")
	if !ok || cr.Name != "multi" || params["slug"] != "food" || params["pid"] != "x1" {
		t.Fatalf("Match(multi) = %+v %+v %v", cr, params, ok)
	}
	// Non-slug value must not match a parameter route.
	if cr, _, ok := table.Match("/products/bad.value/"); ok {
		t.Fatalf("Match(/products/bad.value/) should not match, got %+v", cr)
	}
	// Missing trailing slash must not match.
	if _, _, ok := table.Match("/catalog"); ok {
		t.Fatal("Match(/catalog) without trailing slash should not match")
	}
}

func TestCompileOverlapDetection(t *testing.T) {
	cases := map[string]struct {
		doc  string
		want bool // expect a route_conflict issue
	}{
		"literal vs literal": {
			doc:  `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"a","path":"/x/","template":"pages/a.html"},{"name":"b","path":"/x/","template":"pages/b.html"}]}`,
			want: true,
		},
		"literal vs param": {
			doc:  `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"a","path":"/x/","template":"pages/a.html"},{"name":"b","path":"/{slug}/","template":"pages/b.html"}]}`,
			want: true,
		},
		"param vs param same depth": {
			doc:  `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"a","path":"/{slug}/","template":"pages/a.html"},{"name":"b","path":"/{id}/","template":"pages/b.html"}]}`,
			want: true,
		},
		"different depths are fine": {
			doc:  `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"a","path":"/x/","template":"pages/a.html"},{"name":"b","path":"/x/{slug}/","template":"pages/b.html"}]}`,
			want: false,
		},
		"distinct literals are fine": {
			doc:  `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"a","path":"/x/","template":"pages/a.html"},{"name":"b","path":"/y/","template":"pages/b.html"}]}`,
			want: false,
		},
		"reserved root shadow": {
			doc:  `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"a","path":"/_api/x/","template":"pages/a.html"}]}`,
			want: true,
		},
		"reserved root via param": {
			doc:  `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"a","path":"/{slug}/","template":"pages/a.html"}]}`,
			want: false, // a parameter route does not shadow a literal reserved root
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			doc, issues := routes.Parse([]byte(tc.doc), 1<<20)
			for _, is := range issues {
				if is.Severity == "error" {
					t.Fatalf("routes.Parse error: %+v", is)
				}
			}
			_, issues = Compile(doc, nil)
			got := false
			for _, is := range issues {
				if is.Code == "route_conflict" {
					got = true
				}
			}
			if got != tc.want {
				t.Fatalf("conflict = %v, want %v (issues=%+v)", got, tc.want, issues)
			}
		})
	}
}

func TestCompileStaticConflict(t *testing.T) {
	doc, issues := routes.Parse([]byte(`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"a","path":"/about/","template":"pages/a.html"}]}`), 1<<20)
	for _, is := range issues {
		if is.Severity == "error" {
			t.Fatalf("routes.Parse error: %+v", is)
		}
	}
	_, issues = Compile(doc, []string{"/about/"})
	found := false
	for _, is := range issues {
		if is.Code == "route_conflict" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected static conflict, got %+v", issues)
	}
}

func TestMatchLiteralPrecedence(t *testing.T) {
	doc := `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"special","path":"/products/special/","template":"pages/special.html"},{"name":"product","path":"/products/{slug}/","template":"pages/product.html","queries":{"p":{"collection":"products","mode":"one","fields":["id","slug"],"filter":{"slug":{"from":"route.slug"}}}}}]}`
	// This is actually an overlap (literal /products/special/ overlaps
	// /products/{slug}/), so Compile should report a conflict; we assert that.
	docParsed, issues := routes.Parse([]byte(doc), 1<<20)
	for _, is := range issues {
		if is.Severity == "error" {
			t.Fatalf("routes.Parse error: %+v", is)
		}
	}
	table, issues := Compile(docParsed, nil)
	conflict := false
	for _, is := range issues {
		if is.Code == "route_conflict" {
			conflict = true
		}
	}
	_ = table
	if !conflict {
		t.Fatalf("expected overlap conflict between literal and parameter route, got %+v", issues)
	}
}

// Review P2-7: a route parameter keeps its case. Slug values are
// [A-Za-z0-9_-] and are looked up in stored data, so folding them changed the
// key ("/products/Bike/" became slug "bike") and the page 404'd.
func TestRouteParameterKeepsItsCase(t *testing.T) {
	doc := routes.Doc{Routes: []routes.Route{
		{Name: "product", Path: "/products/{slug}/", Template: "pages/p.html"},
	}}
	table, issues := Compile(doc, nil)
	if len(issues) != 0 {
		t.Fatalf("unexpected issues: %v", issues)
	}
	for _, tc := range []struct{ path, want string }{
		{"/products/Bike/", "Bike"},
		{"/products/bike/", "bike"},
		{"/products/My_Item-2/", "My_Item-2"},
	} {
		_, params, ok := table.Match(tc.path)
		if !ok {
			t.Fatalf("%s did not match", tc.path)
		}
		if params["slug"] != tc.want {
			t.Fatalf("%s captured %q, want %q", tc.path, params["slug"], tc.want)
		}
	}
}

// Literals still match case-insensitively.
func TestLiteralMatchingStaysCaseInsensitive(t *testing.T) {
	doc := routes.Doc{Routes: []routes.Route{
		{Name: "about", Path: "/About/", Template: "pages/a.html"},
	}}
	table, _ := Compile(doc, nil)
	if _, _, ok := table.Match("/about/"); !ok {
		t.Fatal("/about/ must match the /About/ route")
	}
}

// Review P2-7: routes differing after their first parameter must not be
// reported as overlapping. A parameter position matches any slug, so routes
// with the same literal skeleton genuinely collide and must stay rejected.
func TestOverlapIsDecidedByAllSegments(t *testing.T) {
	cases := map[string]struct {
		paths  []string
		issues bool
	}{
		"differ after the parameter": {[]string{"/products/{slug}/", "/blog/{slug}/"}, false},
		// A parameter position matches any slug, so the same literal skeleton
		// genuinely collides and must stay rejected.
		"same literal skeleton with parameter names": {[]string{"/products/{slug}/", "/products/{id}/"}, true},
		"literal and parameter at the same position": {[]string{"/products/{slug}/", "/products/featured/"}, true},
		"identical literals":                         {[]string{"/a/b/", "/a/b/"}, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var doc routes.Doc
			for i, p := range tc.paths {
				doc.Routes = append(doc.Routes, routes.Route{Name: "r" + string(rune('a'+i)), Path: p, Template: "pages/p.html"})
			}
			_, issues := Compile(doc, nil)
			if tc.issues && len(issues) == 0 {
				t.Fatalf("expected a conflict for %v", tc.paths)
			}
			if !tc.issues && len(issues) != 0 {
				t.Fatalf("unexpected conflict for %v: %v", tc.paths, issues)
			}
		})
	}
}
