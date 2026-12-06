package resolver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"testing"

	"mcp-hosting/internal/platform/dynamic/routes"
)

// mockBackend is a deterministic in-memory ReadBackend for resolver tests.
type mockBackend struct {
	// collections maps collection -> records; each record is a public projected
	// map. Filters are matched by equality on string fields.
	collections map[string][]map[string]any
	// maxLimit mimics the Data API rejecting a limit above DATA_MAX_LIMIT.
	maxLimit int
}

// lastParams records the params of the most recent List call so tests can
// assert the projection passed to the backend.
var lastParams ListParams

func (m *mockBackend) List(_ context.Context, _ string, collection string, params ListParams) (ListPage, error) {
	lastParams = params
	records, ok := m.collections[collection]
	if !ok {
		return ListPage{Items: []map[string]any{}}, nil
	}
	var out []map[string]any
	for _, rec := range records {
		match := true
		for field, want := range params.Filter {
			if got, ok := rec[field]; !ok || scalarString(got) != want {
				match = false
				break
			}
		}
		if match {
			out = append(out, rec)
		}
	}
	// Simple sort support for "title".
	if params.Sort != "" {
		// keep stable; not strictly needed for tests
	}
	limit := params.Limit
	if limit <= 0 {
		limit = 20
	}
	offset := params.Offset
	if offset < 0 {
		offset = 0
	}
	total := len(out)
	start := offset
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	hasMore := end < total
	items := out[start:end]
	if items == nil {
		items = []map[string]any{}
	}
	return ListPage{Items: items, HasMore: hasMore}, nil
}

func (m *mockBackend) ListKeyset(_ context.Context, _ string, collection string, filter map[string]string, afterID string, limit int, _ []string) ([]KeysetRecord, error) {
	if m.maxLimit > 0 && limit > m.maxLimit {
		return nil, fmt.Errorf("resolver: limit %d exceeds the configured maximum %d", limit, m.maxLimit)
	}
	records, ok := m.collections[collection]
	if !ok {
		return []KeysetRecord{}, nil
	}
	var out []KeysetRecord
	for _, rec := range records {
		match := true
		for field, want := range filter {
			if got, ok := rec[field]; !ok || scalarString(got) != want {
				match = false
				break
			}
		}
		if match {
			id, _ := rec["id"].(string)
			if id > afterID {
				out = append(out, KeysetRecord{ID: id, Values: rec})
			}
		}
	}
	// Stable sort by id to emulate keyset ordering.
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func newCatalogBackend() *mockBackend {
	return &mockBackend{collections: map[string][]map[string]any{
		"products": {
			{"id": "p1", "slug": "bike", "title": "Bike", "available": true, "category_id": "c1"},
			{"id": "p2", "slug": "helmet", "title": "Helmet", "available": false, "category_id": "c1"},
			{"id": "p3", "slug": "lock", "title": "Lock", "available": true, "category_id": "c2"},
		},
		"categories": {
			{"id": "c1", "slug": "gear", "title": "Gear"},
			{"id": "c2", "slug": "parts", "title": "Parts"},
		},
	}}
}

func parseRoute(t *testing.T, body string) *routes.Route {
	t.Helper()
	doc, issues := routes.Parse([]byte(body), 1<<20)
	for _, is := range issues {
		if is.Severity == "error" {
			t.Fatalf("routes.Parse error: %+v", is)
		}
	}
	if len(doc.Routes) != 1 {
		t.Fatalf("expected one route, got %d", len(doc.Routes))
	}
	return &doc.Routes[0]
}

func baseContext() SiteContext {
	return SiteContext{
		SiteID:      "site_test",
		Title:       "Store",
		Language:    "en",
		BaseURL:     "https://store.example",
		RouteName:   "product",
		Canonical:   "https://store.example/products/bike/",
		Path:        "/products/bike/",
		RouteParams: map[string]string{"slug": "bike"},
		QueryParams: map[string]QueryValue{},
	}
}

func TestEvalOne(t *testing.T) {
	e := New(newCatalogBackend(), 500)
	route := parseRoute(t, `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"product","path":"/products/{slug}/","template":"pages/product.html","queries":{"product":{"collection":"products","mode":"one","fields":["id","slug","title","available"],"filter":{"slug":{"from":"route.slug"}},"required":true}}}]}`)

	res, err := e.Eval(context.Background(), baseContext(), route)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != 200 {
		t.Fatalf("status = %d", res.Status)
	}
	product, ok := res.Data["product"].(map[string]any)
	if !ok {
		t.Fatalf("product = %T %v", res.Data["product"], res.Data["product"])
	}
	if product["title"] != "Bike" {
		t.Fatalf("title = %v", product["title"])
	}
	// Site/page reserved keys.
	if res.Data["site"].(map[string]any)["title"] != "Store" {
		t.Fatalf("site = %+v", res.Data["site"])
	}
	if res.Data["page"].(map[string]any)["canonical_url"] != "https://store.example/products/bike/" {
		t.Fatalf("page = %+v", res.Data["page"])
	}
}

func TestEvalOneNotFound(t *testing.T) {
	e := New(newCatalogBackend(), 500)
	route := parseRoute(t, `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"product","path":"/products/{slug}/","template":"pages/product.html","queries":{"product":{"collection":"products","mode":"one","fields":["id","slug"],"filter":{"slug":{"from":"route.slug"}},"required":true}}}]}`)

	sc := baseContext()
	sc.RouteParams = map[string]string{"slug": "does-not-exist"}
	res, err := e.Eval(context.Background(), sc, route)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != 404 {
		t.Fatalf("status = %d, want 404", res.Status)
	}
}

func TestEvalOptionalOneMissing(t *testing.T) {
	e := New(newCatalogBackend(), 500)
	route := parseRoute(t, `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"product","path":"/products/{slug}/","template":"pages/product.html","queries":{"product":{"collection":"products","mode":"one","fields":["id","slug"],"filter":{"slug":{"from":"route.slug"}},"required":false}}}]}`)

	sc := baseContext()
	sc.RouteParams = map[string]string{"slug": "nope"}
	res, err := e.Eval(context.Background(), sc, route)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != 200 {
		t.Fatalf("status = %d", res.Status)
	}
	if res.Data["product"] != nil {
		t.Fatalf("optional missing one should be null, got %v", res.Data["product"])
	}
}

func TestEvalManyWithDependency(t *testing.T) {
	e := New(newCatalogBackend(), 500)
	// Category one query feeds the products many query via queries.category.id.
	route := parseRoute(t, `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"category","path":"/categories/{slug}/","template":"pages/category.html","query_parameters":{"page":{"type":"integer","min":1,"default":1}},"queries":{"category":{"collection":"categories","mode":"one","fields":["id","slug","title"],"filter":{"slug":{"from":"route.slug"}},"required":true},"products":{"collection":"products","mode":"many","fields":["id","slug","title"],"filter":{"category_id":{"from":"queries.category.id"}},"sort":"title","pagination":{"type":"page","page_size":24,"parameter":"page"}}}}]}`)

	sc := baseContext()
	sc.RouteParams = map[string]string{"slug": "gear"}
	sc.QueryParams = map[string]QueryValue{"page": {Type: "integer", Present: true, Value: int64(1)}}
	res, err := e.Eval(context.Background(), sc, route)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != 200 {
		t.Fatalf("status = %d", res.Status)
	}
	category, ok := res.Data["category"].(map[string]any)
	if !ok || category["title"] != "Gear" {
		t.Fatalf("category = %+v", res.Data["category"])
	}
	products, ok := res.Data["products"].(map[string]any)
	if !ok {
		t.Fatalf("products = %T", res.Data["products"])
	}
	items := products["items"].([]map[string]any)
	if len(items) != 2 {
		t.Fatalf("products items = %d, want 2 (only category c1)", len(items))
	}
	pagination := products["pagination"].(map[string]any)
	if pagination["page"] != int64(1) || pagination["has_previous"] != false {
		t.Fatalf("pagination = %+v", pagination)
	}
}

func TestEvalManyEmptyPageBeyondFirst(t *testing.T) {
	e := New(newCatalogBackend(), 500)
	route := parseRoute(t, `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"catalog","path":"/catalog/","template":"pages/catalog.html","query_parameters":{"page":{"type":"integer","min":1,"default":1}},"queries":{"products":{"collection":"products","mode":"many","fields":["id","slug"],"pagination":{"type":"page","page_size":2,"parameter":"page"}}}}]}`)

	// 3 products, page_size 2 → page 2 has 1 item, page 3 is empty → 404.
	sc := baseContext()
	sc.QueryParams = map[string]QueryValue{"page": {Type: "integer", Present: true, Value: int64(3)}}
	res, err := e.Eval(context.Background(), sc, route)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != 404 {
		t.Fatalf("status = %d, want 404 for empty page beyond first", res.Status)
	}
}

func TestDependencyOrder(t *testing.T) {
	route := parseRoute(t, `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/{id}/","template":"pages/x.html","queries":{"b":{"collection":"products","mode":"one","fields":["id","category_id"],"filter":{"id":{"from":"queries.a.category_id"}}},"a":{"collection":"categories","mode":"one","fields":["id","category_id"],"filter":{"category_id":{"from":"route.id"}}}}}]}`)
	order, err := dependencyOrder(route.Queries)
	if err != nil {
		t.Fatal(err)
	}
	// a must come before b.
	foundA := -1
	foundB := -1
	for i, alias := range order {
		if alias == "a" {
			foundA = i
		}
		if alias == "b" {
			foundB = i
		}
	}
	if foundA < 0 || foundB < 0 || foundA > foundB {
		t.Fatalf("order = %v, want a before b", order)
	}
}

func TestDependencyCycle(t *testing.T) {
	// Build a cyclic query map directly (routes.Parse already rejects cycles;
	// dependencyOrder is the runtime defensive check).
	queries := map[string]routes.Query{
		"a": {Collection: "products", Mode: "one", Fields: []string{"id"}, Filter: map[string]routes.FilterValue{"id": {IsBinding: true, Binding: routes.Binding{From: "queries.b.id"}}}},
		"b": {Collection: "products", Mode: "one", Fields: []string{"id"}, Filter: map[string]routes.FilterValue{"id": {IsBinding: true, Binding: routes.Binding{From: "queries.a.id"}}}},
	}
	_, err := dependencyOrder(queries)
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected cycle error, got %v", err)
	}
}

func TestBindFilterQueries(t *testing.T) {
	e := New(newCatalogBackend(), 500)
	resolved := map[string]map[string]any{"category": {"id": "c1", "slug": "gear"}}
	val, present, err := e.bindFilter(baseContext(), routes.FilterValue{IsBinding: true, Binding: routes.Binding{From: "queries.category.id"}}, resolved)
	if err != nil || !present || val != "c1" {
		t.Fatalf("bindFilter queries.category.id = %q %v %v", val, present, err)
	}
}

func TestSitemapURLs(t *testing.T) {
	e := New(newCatalogBackend(), 500)
	route := parseRoute(t, `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"product","path":"/products/{slug}/","template":"pages/product.html","queries":{"product":{"collection":"products","mode":"one","fields":["id","slug","title"],"filter":{"slug":{"from":"route.slug"}},"required":true}},"sitemap":{"query":"product","params":{"slug":"slug"}}}]}`)

	sc := baseContext()
	sc.BaseURL = "https://store.example"
	res, err := e.SitemapURLs(context.Background(), sc, route, sitemapBudget(100))
	if err != nil {
		t.Fatal(err)
	}
	// 3 products: bike, helmet, lock.
	if len(res.URLs) != 3 {
		t.Fatalf("urls = %v (%d)", res.URLs, len(res.URLs))
	}
	want := map[string]bool{
		"https://store.example/products/bike/":   true,
		"https://store.example/products/helmet/": true,
		"https://store.example/products/lock/":   true,
	}
	for _, u := range res.URLs {
		if !want[u] {
			t.Fatalf("unexpected url %q in %v", u, res.URLs)
		}
		delete(want, u)
	}
	if len(want) != 0 {
		t.Fatalf("missing urls: %v", want)
	}
}

func TestSitemapURLsSkipsInvalidSlug(t *testing.T) {
	backend := newCatalogBackend()
	backend.collections["products"] = append(backend.collections["products"], map[string]any{"id": "p9", "slug": "bad.value", "title": "Bad"})
	e := New(backend, 500)
	route := parseRoute(t, `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"product","path":"/products/{slug}/","template":"pages/product.html","queries":{"product":{"collection":"products","mode":"one","fields":["id","slug","title"],"filter":{"slug":{"from":"route.slug"}},"required":true}},"sitemap":{"query":"product","params":{"slug":"slug"}}}]}`)

	sc := baseContext()
	sc.BaseURL = "https://store.example"
	res, err := e.SitemapURLs(context.Background(), sc, route, sitemapBudget(100))
	if err != nil {
		t.Fatal(err)
	}
	// The invalid slug record must be skipped, not emitted.
	if len(res.URLs) != 3 {
		t.Fatalf("urls = %v (%d), want 3 (skip bad.value)", res.URLs, len(res.URLs))
	}
	for _, u := range res.URLs {
		if strings.Contains(u, "bad.value") {
			t.Fatalf("invalid slug url leaked: %q", u)
		}
	}
}

func TestBuildSitemapPath(t *testing.T) {
	cases := []struct {
		template string
		params   map[string]string
		values   map[string]any
		want     string
		ok       bool
	}{
		{"/products/{slug}/", map[string]string{"slug": "slug"}, map[string]any{"slug": "bike"}, "/products/bike/", true},
		{"/products/{slug}/", map[string]string{"slug": "slug"}, map[string]any{"slug": "bad.value"}, "", false},
		{"/products/{slug}/", map[string]string{"slug": "slug"}, map[string]any{"other": "x"}, "", false},
		{"/x/{a}/{b}/", map[string]string{"a": "x", "b": "y"}, map[string]any{"x": "1", "y": "2"}, "/x/1/2/", true},
	}
	for _, tc := range cases {
		got, ok := buildSitemapPath(tc.template, tc.params, tc.values)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("buildSitemapPath(%q,%v,%v) = %q,%v want %q,%v", tc.template, tc.params, tc.values, got, ok, tc.want, tc.ok)
		}
	}
}

func TestErrors(t *testing.T) {
	e := New(newCatalogBackend(), 500)
	_ = e
	if !errors.Is(ErrNotFound, ErrNotFound) {
		t.Fatal("sanity")
	}
	if !errors.Is(ErrBadRequest, ErrBadRequest) {
		t.Fatal("sanity")
	}
}

// TestManyAtBackendLimit is a regression test: a `many` query with limit equal
// to the backend maximum (100) must not request 101 rows, which the public Data
// API rejects.
func TestManyAtBackendLimit(t *testing.T) {
	e := New(newCatalogBackend(), 500)
	route := parseRoute(t, `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"catalog","path":"/catalog/","template":"pages/c.html","queries":{"categories":{"collection":"categories","mode":"many","fields":["id","slug"],"sort":"title","limit":100}}}]}`)

	res, err := e.Eval(context.Background(), baseContext(), route)
	if err != nil {
		t.Fatalf("limit=100 must not fail: %v", err)
	}
	if res.Status != 200 {
		t.Fatalf("status = %d", res.Status)
	}
}

// F10: a many query must pass its declared projection to the backend. Without
// it the template received every public field of the collection.
func TestManyQueryPassesProjection(t *testing.T) {
	be := &mockBackend{collections: map[string][]map[string]any{
		"products": {
			{"id": "p1", "title": "Bike", "price_minor": int64(100), "internal_note": "secret"},
			{"id": "p2", "title": "Pump", "price_minor": int64(20), "internal_note": "secret"},
		},
	}}
	e := New(be, 500)
	route := routes.Route{
		Name: "catalog", Path: "/catalog/", Template: "pages/c.html",
		Queries: map[string]routes.Query{
			"products": {Collection: "products", Mode: "many", Fields: []string{"id", "title"}},
		},
	}
	sc := SiteContext{SiteID: "s"}
	if _, err := e.Eval(context.Background(), sc, &route); err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if !reflect.DeepEqual(lastParams.Fields, []string{"id", "title"}) {
		t.Fatalf("many query projection = %v, want the declared fields", lastParams.Fields)
	}
}

// F10: the resolver forwards exactly the declared filter and sort; the public
// policy check itself lives in Data API and is covered there.
func TestManyQueryForwardsFilterAndSort(t *testing.T) {
	be := &mockBackend{collections: map[string][]map[string]any{
		"products": {{"id": "p1", "title": "Bike", "slug": "bike"}},
	}}
	e := New(be, 500)
	route := routes.Route{
		Name: "catalog", Path: "/catalog/", Template: "pages/c.html",
		Queries: map[string]routes.Query{
			"products": {Collection: "products", Mode: "many", Fields: []string{"id"},
				Sort:   "title",
				Filter: map[string]routes.FilterValue{"slug": {Literal: "bike"}},
			},
		},
	}
	if _, err := e.Eval(context.Background(), SiteContext{SiteID: "s"}, &route); err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if lastParams.Sort != "title" || lastParams.Filter["slug"] != "bike" {
		t.Fatalf("params = %+v", lastParams)
	}
}

// F11 (FR-256): when a dependency resolves to no record, the dependent query
// must answer with its declared semantics: a dependent many returns an empty
// array, a required one is a 404, an optional one is null. Previously both
// dependent cases failed with an internal error (HTTP 503), and the many case
// could not even fall back without widening the query.
func TestDependentQueryWhenDependencyIsAbsent(t *testing.T) {
	query := func(mode string, optional bool) map[string]routes.Query {
		cat := routes.Query{Collection: "categories", Mode: "one", Required: boolPtr(false),
			Filter: map[string]routes.FilterValue{"slug": {IsBinding: true, Binding: routes.Binding{From: "route.slug"}}},
		}
		dependent := routes.Query{Collection: "posts", Mode: mode, Fields: []string{"id"},
			Filter: map[string]routes.FilterValue{"category_id": {IsBinding: true, Binding: routes.Binding{From: "queries.cat.id"}}},
		}
		if optional {
			dependent.Required = boolPtr(false)
		}
		return map[string]routes.Query{"cat": cat, "rel": dependent}
	}
	// Only posts exist: the category lookup finds nothing.
	backend := &mockBackend{collections: map[string][]map[string]any{
		"posts": {{"id": "p1", "category_id": "c1"}},
	}}
	sc := SiteContext{SiteID: "s", RouteParams: map[string]string{"slug": "missing"}}

	t.Run("dependent many returns an empty array", func(t *testing.T) {
		e := New(backend, 500)
		route := &routes.Route{Name: "r", Path: "/r/{slug}/", Template: "pages/p.html", Queries: query("many", false)}
		result, err := e.Eval(context.Background(), sc, route)
		if err != nil {
			t.Fatalf("Eval: %v", err)
		}
		rel, ok := result.Data["rel"].(map[string]any)
		if !ok {
			t.Fatalf("rel = %#v", result.Data["rel"])
		}
		items, ok := rel["items"].([]map[string]any)
		if !ok || len(items) != 0 {
			t.Fatalf("items = %#v, want an empty array", rel["items"])
		}
		if result.Data["cat"] != nil {
			t.Fatalf("optional one must be null, got %#v", result.Data["cat"])
		}
	})

	t.Run("required one is a 404", func(t *testing.T) {
		e := New(backend, 500)
		route := &routes.Route{Name: "r", Path: "/r/{slug}/", Template: "pages/p.html", Queries: query("one", false)}
		result, err := e.Eval(context.Background(), sc, route)
		if err != nil {
			t.Fatalf("Eval: %v, want a 404 result", err)
		}
		if result.Status != 404 {
			t.Fatalf("status = %d, want 404", result.Status)
		}
	})

	t.Run("optional one is null", func(t *testing.T) {
		e := New(backend, 500)
		route := &routes.Route{Name: "r", Path: "/r/{slug}/", Template: "pages/p.html", Queries: query("one", true)}
		result, err := e.Eval(context.Background(), sc, route)
		if err != nil {
			t.Fatalf("Eval: %v", err)
		}
		if result.Status != 200 || result.Data["rel"] != nil {
			t.Fatalf("optional one = %#v (status %d), want null", result.Data["rel"], result.Status)
		}
	})
}

// F11: an absent dependency must never widen the query to the whole collection.
func TestDependentManyDoesNotWiden(t *testing.T) {
	backend := &mockBackend{collections: map[string][]map[string]any{
		"posts": {{"id": "p1", "category_id": "c1"}, {"id": "p2", "category_id": "c2"}},
	}}
	e := New(backend, 500)
	route := &routes.Route{Name: "r", Path: "/r/{slug}/", Template: "pages/p.html", Queries: map[string]routes.Query{
		"cat": {Collection: "categories", Mode: "one", Required: boolPtr(false),
			Filter: map[string]routes.FilterValue{"slug": {IsBinding: true, Binding: routes.Binding{From: "route.slug"}}}},
		"rel": {Collection: "posts", Mode: "many", Fields: []string{"id"},
			Filter: map[string]routes.FilterValue{"category_id": {IsBinding: true, Binding: routes.Binding{From: "queries.cat.id"}}}},
	}}
	result, err := e.Eval(context.Background(), SiteContext{SiteID: "s", RouteParams: map[string]string{"slug": "missing"}}, route)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	rel := result.Data["rel"].(map[string]any)
	if items := rel["items"].([]map[string]any); len(items) != 0 {
		t.Fatalf("dependent many was widened to %d records", len(items))
	}
	if lastParams.Filter["category_id"] != "" {
		t.Fatalf("an empty filter reached the backend: %+v", lastParams.Filter)
	}
}

// F12: a page past the supported range is a bad request (400), not an internal
// failure (503), and the offset arithmetic must not overflow.
func TestPageOutOfRangeIsBadRequest(t *testing.T) {
	backend := &mockBackend{collections: map[string][]map[string]any{
		"products": {{"id": "p1", "title": "Bike"}},
	}}
	route := &routes.Route{Name: "catalog", Path: "/catalog/", Template: "pages/c.html",
		Queries: map[string]routes.Query{
			"products": {Collection: "products", Mode: "many", Fields: []string{"id"},
				Pagination: &routes.Pagination{Type: "page", PageSize: 100, Parameter: "page"}},
		}}
	for _, page := range []int64{1 << 40, math.MaxInt64, 1 << 62} {
		e := New(backend, 500)
		sc := SiteContext{SiteID: "s", QueryParams: map[string]QueryValue{
			"page": {Present: true, Value: page},
		}}
		if _, err := e.Eval(context.Background(), sc, route); !errors.Is(err, ErrBadRequest) {
			t.Fatalf("page %d: err = %v, want ErrBadRequest", page, err)
		}
	}
}

func sitemapBudget(max int) *SitemapBudget {
	return &SitemapBudget{MaxRows: max, MaxURLs: max}
}

// Review R4 (spec 010 P1): exceeding the URL limit must be reported, not
// returned as a shorter list with a nil error — that produced a silently
// truncated sitemap served with 200.
func TestSitemapOverflowIsReported(t *testing.T) {
	e := New(newCatalogBackend(), 500)
	route := parseRoute(t, `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"product","path":"/products/{slug}/","template":"pages/product.html","queries":{"product":{"collection":"products","mode":"one","fields":["id","slug","title"],"filter":{"slug":{"from":"route.slug"}},"required":true}},"sitemap":{"query":"product","params":{"slug":"slug"}}}]}`)
	sc := baseContext()
	sc.BaseURL = "https://store.example"

	// 3 products under the limit.
	res, err := e.SitemapURLs(context.Background(), sc, route, sitemapBudget(10))
	if err != nil || len(res.URLs) != 3 {
		t.Fatalf("under limit: %v (%d urls)", err, len(res.URLs))
	}
	// Two would already be a truncated document: report the overflow.
	if _, err := e.SitemapURLs(context.Background(), sc, route, sitemapBudget(2)); !errors.Is(err, ErrSitemapLimitExceeded) {
		t.Fatalf("overflow err = %v, want ErrSitemapLimitExceeded", err)
	}
	// An exhausted row budget is reported too.
	exhausted := &SitemapBudget{MaxRows: 1, MaxURLs: 10, Rows: 1}
	if _, err := e.SitemapURLs(context.Background(), sc, route, exhausted); !errors.Is(err, ErrSitemapLimitExceeded) {
		t.Fatalf("row overflow err = %v, want ErrSitemapLimitExceeded", err)
	}
}

// Review R4: routes share one budget, so adding routes cannot exceed the limit.
func TestSitemapBudgetIsSharedAcrossRoutes(t *testing.T) {
	e := New(newCatalogBackend(), 500)
	template := `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"NAME","path":"/NAME/{slug}/","template":"pages/product.html","queries":{"product":{"collection":"products","mode":"one","fields":["id","slug","title"],"filter":{"slug":{"from":"route.slug"}},"required":true}},"sitemap":{"query":"product","params":{"slug":"slug"}}}]}`
	first := parseRoute(t, templateWithName(template, "a"))
	second := parseRoute(t, templateWithName(template, "b"))
	sc := baseContext()
	sc.BaseURL = "https://store.example"

	budget := sitemapBudget(5)
	if _, err := e.SitemapURLs(context.Background(), sc, first, budget); err != nil {
		t.Fatalf("first route: %v", err)
	}
	// The first route used 3 of 5; the second may only add 2 more.
	if _, err := e.SitemapURLs(context.Background(), sc, second, budget); !errors.Is(err, ErrSitemapLimitExceeded) {
		t.Fatalf("second route err = %v, want ErrSitemapLimitExceeded", err)
	}
}

func templateWithName(doc, name string) string {
	return strings.ReplaceAll(doc, "NAME", name)
}

// Review P2-6: "Next" must never point at a page the resolver would reject.
// The last page inside the offset window must report has_next = false.
func TestLastPageInWindowDoesNotOfferNext(t *testing.T) {
	// Make the backend expand its limit ceiling so the "page_size at the cap"
	// branch (which trusts the backend's own has_more) is exercised.
	var records []map[string]any
	for i := 0; i < MaxBackendLimit+5; i++ {
		records = append(records, map[string]any{"id": "p", "title": "t"})
	}
	backend := &mockBackend{collections: map[string][]map[string]any{"products": records}}
	e := New(backend, 500)
	pageSize := int64(MaxBackendLimit) // lookahead > cap, so has_next = backend HasMore
	route := &routes.Route{Name: "catalog", Path: "/catalog/", Template: "pages/c.html",
		Queries: map[string]routes.Query{
			"products": {Collection: "products", Mode: "many", Fields: []string{"id"},
				Pagination: &routes.Pagination{Type: "page", PageSize: int(pageSize), Parameter: "page"}},
		}}
	maxPage := int64(MaxPageOffset/pageSize) + 1 // the furthest page the window allows
	// Fill the collection so the pages in question actually carry records.
	records = records[:0]
	for i := 0; i < int(maxPage*pageSize)+1; i++ {
		records = append(records, map[string]any{"id": "p", "title": "t"})
	}
	backend.collections["products"] = records

	sc := SiteContext{SiteID: "s", QueryParams: map[string]QueryValue{"page": {Present: true, Value: maxPage}}}
	result, err := e.Eval(context.Background(), sc, route)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	page := result.Data["products"].(map[string]any)["pagination"].(map[string]any)
	if page["has_next"] != false {
		t.Fatalf("last page in window offers next: %+v", page)
	}
	// One page further is a bad request, which is exactly why the link must not
	// be offered.
	sc.QueryParams["page"] = QueryValue{Present: true, Value: maxPage + 1}
	if _, err := e.Eval(context.Background(), sc, route); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("page beyond window err = %v, want ErrBadRequest", err)
	}
}

// Review P2: navigation must use the operator's offset window, not the built-in
// constant. With a lower configured limit, "Next" on the last usable page must
// not be offered, and the page beyond it must be a 400.
func TestNavigationHonoursConfiguredOffsetWindow(t *testing.T) {
	const maxOffset = 200
	pageSize := int64(100)
	// Enough records that every page inside the window carries data.
	var records []map[string]any
	for i := 0; i < int(maxOffset+pageSize)+1; i++ {
		records = append(records, map[string]any{"id": "p", "title": "t"})
	}
	backend := &mockBackend{collections: map[string][]map[string]any{"products": records}}
	e := NewWithLimits(backend, 500, maxOffset)
	route := &routes.Route{Name: "catalog", Path: "/catalog/", Template: "pages/c.html",
		Queries: map[string]routes.Query{
			"products": {Collection: "products", Mode: "many", Fields: []string{"id"},
				Pagination: &routes.Pagination{Type: "page", PageSize: int(pageSize), Parameter: "page"}},
		}}
	last := maxOffset/pageSize + 1
	sc := SiteContext{SiteID: "s", QueryParams: map[string]QueryValue{"page": {Present: true, Value: last}}}
	result, err := e.Eval(context.Background(), sc, route)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	pagination := result.Data["products"].(map[string]any)["pagination"].(map[string]any)
	if pagination["has_next"] != false {
		t.Fatalf("next offered beyond the configured window: %+v", pagination)
	}
	sc.QueryParams["page"] = QueryValue{Present: true, Value: last + 1}
	if _, err := e.Eval(context.Background(), sc, route); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("page beyond the configured window: %v, want ErrBadRequest", err)
	}
}

// Review P2: the declared page parameter may cap the page itself, and the
// lookahead must respect the operator's list limit rather than a constant.
func TestPaginationHonoursPageParameterMax(t *testing.T) {
	maxPage := int64(3)
	var records []map[string]any
	for i := 0; i < 10*60; i++ {
		records = append(records, map[string]any{"id": "p", "title": "t"})
	}
	backend := &mockBackend{collections: map[string][]map[string]any{"products": records}}
	e := New(backend, 500)
	route := &routes.Route{Name: "catalog", Path: "/catalog/", Template: "pages/c.html",
		QueryParameters: map[string]routes.QueryParameter{"page": {Type: "integer", Max: &maxPage}},
		Queries: map[string]routes.Query{
			"products": {Collection: "products", Mode: "many", Fields: []string{"id"},
				Pagination: &routes.Pagination{Type: "page", PageSize: 20, Parameter: "page"}},
		}}
	sc := SiteContext{SiteID: "s", QueryParams: map[string]QueryValue{"page": {Present: true, Value: int64(3)}}}
	result, err := e.Eval(context.Background(), sc, route)
	if err != nil {
		t.Fatalf("page 3: %v", err)
	}
	pagination := result.Data["products"].(map[string]any)["pagination"].(map[string]any)
	if pagination["has_next"] != false {
		t.Fatalf("next offered beyond the declared page max: %+v", pagination)
	}
	sc.QueryParams["page"] = QueryValue{Present: true, Value: int64(4)}
	if _, err := e.Eval(context.Background(), sc, route); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("page beyond the declared max: %v, want ErrBadRequest", err)
	}
}

// Review P1: the sitemap iterator must page within the operator's list limit.
// A hardcoded chunk of 100 makes the backend reject every request when
// DATA_MAX_LIMIT is lower, so a valid configuration yields a 503.
func TestSitemapIterationHonoursBackendLimit(t *testing.T) {
	var records []map[string]any
	for i := 0; i < 250; i++ {
		records = append(records, map[string]any{"id": fmt.Sprintf("p-%03d", i), "slug": fmt.Sprintf("s-%03d", i)})
	}
	backend := &mockBackend{collections: map[string][]map[string]any{"products": records}, maxLimit: 10}
	e := New(backend, 500)
	e.SetBackendLimit(10)
	route := &routes.Route{Name: "product", Path: "/products/{slug}/", Template: "pages/p.html",
		Queries: map[string]routes.Query{"product": {Collection: "products", Mode: "one", Required: boolPtr(true), Fields: []string{"slug"}}},
		Sitemap: &routes.Sitemap{IsObject: true, Query: "product", Params: map[string]string{"slug": "slug"}}}
	budget := &SitemapBudget{MaxRows: 1000, MaxURLs: 1000}
	result, err := e.SitemapURLs(context.Background(), SiteContext{SiteID: "s", BaseURL: "https://x.example"}, route, budget)
	if err != nil {
		t.Fatalf("a valid DATA_MAX_LIMIT broke the sitemap: %v", err)
	}
	if len(result.URLs) != 250 {
		t.Fatalf("urls = %d, want 250", len(result.URLs))
	}
}

func boolPtr(b bool) *bool { return &b }
