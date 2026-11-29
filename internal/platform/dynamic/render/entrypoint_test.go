package render

import (
	"testing"

	"mcp-hosting/internal/platform/dynamic/routes"
)

// Review R3 (spec 010 P1): the entry-point check must use the release registry.
// Building a one-file registry reported every legitimate partial as a missing
// include, so a normal bundle (pages plus partials) failed validation.
func TestVerifyPageResolvesPartials(t *testing.T) {
	reg := buildRegistry(t, map[string]string{
		"pages/p.html": `<!doctype html><body>{{ template "partials/h" . }}{{ template "partials/nested/c" . }}</body>`,
	}, map[string]string{
		"partials/h.html":        `{{ define "partials/h" }}<header>hi</header>{{ end }}`,
		"partials/nested/c.html": `{{ define "partials/nested/c" }}<footer>c</footer>{{ end }}`,
	})
	if err := reg.VerifyPage("pages/p.html", nil); err != nil {
		t.Fatalf("entry point with partials rejected: %v", err)
	}
	if err := reg.VerifyPage("pages/absent.html", nil); err == nil {
		t.Fatal("unknown page must be rejected")
	}
}

// Review P2: a page that calls request helpers must not be rejected. The
// placeholders fail closed, so verification installs real helpers.
func TestVerifyPageAllowsHelpers(t *testing.T) {
	reg := buildRegistry(t, map[string]string{
		"pages/p.html": `<!doctype html><body><a href="{{ url "product" "slug" "bike" }}">{{ money .product.price_minor "RUB" }}</a></body>`,
	}, nil)
	helpers := &HelperContext{Routes: []routes.Route{{Name: "product", Path: "/products/{slug}/"}},
		PublicMedia: map[string]struct{}{}}
	if err := reg.VerifyPage("pages/p.html", helpers); err != nil {
		t.Fatalf("a page using url/money was rejected: %v", err)
	}
	// An unknown page is still rejected.
	if err := reg.VerifyPage("pages/absent.html", helpers); err == nil {
		t.Fatal("an unknown page must be rejected")
	}
	// An unconditional defect (an unknown route name) is a page defect, not a
	// data problem: it must be reported, not swallowed (review P2).
	bad := buildRegistry(t, map[string]string{
		"pages/c.html": `<!doctype html><body><a href="{{ url "missing-route" }}">x</a></body>`,
	}, nil)
	if err := bad.VerifyPage("pages/c.html", helpers); err == nil {
		t.Fatal("a reference to an unknown route must be rejected")
	}
	// A data-dependent helper failure (money on an absent value) is forgiven.
	forgiving := buildRegistry(t, map[string]string{
		"pages/d.html": `<!doctype html><body>{{ money .product.price_minor "RUB" }}</body>`,
	}, nil)
	if err := forgiving.VerifyPage("pages/d.html", helpers); err != nil {
		t.Fatalf("an absent record value is not a page defect: %v", err)
	}
}

// Review P2: a page that builds its canonical URL from the current route's
// parameters must verify. Verification previously passed no route parameters,
// so url/pageURL rejected a perfectly valid page.
func TestVerifyPageProvidesRouteParams(t *testing.T) {
	reg := buildRegistry(t, map[string]string{
		"pages/p.html": `<!doctype html><body><a href="{{ url "product" "slug" "bike" }}">x</a>
			<a href="{{ pageURL 1 1 }}">next</a></body>`,
	}, nil)
	helpers := &HelperContext{
		RouteName: "product",
		Routes: []routes.Route{{Name: "product", Path: "/products/{slug}/",
			Queries: map[string]routes.Query{
				"product": {Collection: "products", Mode: "many", Fields: []string{"slug"},
					Pagination: &routes.Pagination{Type: "page", PageSize: 24, Parameter: "page"}},
			}}},
		RouteParams:     map[string]string{"slug": "sample"},
		PaginationParam: "page",
		PublicMedia:     map[string]struct{}{},
	}
	if err := reg.VerifyPage("pages/p.html", helpers); err != nil {
		t.Fatalf("a page using route parameters was rejected: %v", err)
	}
	// Without the parameters, the same valid page would be rejected: this is
	// what the route-aware context fixes.
	bare := &HelperContext{RouteName: "product", Routes: helpers.Routes, PublicMedia: map[string]struct{}{}}
	if err := reg.VerifyPage("pages/p.html", bare); err == nil {
		t.Skip("pageURL/url no longer require route parameters")
	}
}
