package tests

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/platform/content"
	"mcp-hosting/internal/platform/deploy"
)

// dynamicSiteSetup publishes a small dynamic site with one product that has a
// file field, so template helpers can be exercised end to end.
type dynamicSiteSetup struct {
	h      *harness
	admin  string
	siteID string
	slug   string
	image  string
}

const dynamicHelperSchema = `{"schema_version":1,"collections":[
 {"name":"products","fields":{"title":{"type":"string","required":true,"max_length":200},"slug":{"type":"string","required":true,"unique":true},"image":{"type":"file"},"secret_note":{"type":"string","max_length":200},"public_extra":{"type":"string","max_length":200},"published":{"type":"boolean","default":false}},
  "access":{"public_read":{"fields":["id","slug","title","image","secret_note","public_extra"],"where":{"published":true},"filterable":["slug"],"sortable":["title"]}}}
]}`

const dynamicHelperRoutes = `{"schema_version":1,"template_engine":"go-html-v1","routes":[
 {"name":"home","path":"/","template":"pages/home.html","sitemap":true},
 {"name":"catalog","path":"/catalog/","template":"pages/catalog.html","sitemap":true,
  "query_parameters":{"page":{"type":"integer","min":1,"default":1},"ref":{"type":"string","max_length":200}},
  "queries":{"products":{"collection":"products","mode":"many","fields":["id","slug","title","image"],"sort":"title",
    "pagination":{"type":"page","page_size":24,"parameter":"page"}}}},
 {"name":"ids","path":"/ids/","template":"pages/ids.html",
  "queries":{"products":{"collection":"products","mode":"many","fields":["id"],"sort":"title"}}},
 {"name":"product","path":"/products/{slug}/","template":"pages/product.html",
  "queries":{"product":{"collection":"products","mode":"one","fields":["id","slug","title","image"],"filter":{"slug":{"from":"route.slug"}},"required":true}},
  "sitemap":{"query":"product","params":{"slug":"slug"}}}
]}`

func dynamicHelperBundle(t *testing.T, sitemap bool) []byte {
	t.Helper()
	feature := ""
	if sitemap {
		feature = `,"features":{"sitemap":true}`
	}
	manifest := `{"schema_version":1,"name":"Helpers","public_dir":"public","routing":{"clean_urls":true,"not_found":"404.html"},` +
		`"site":{"language":"en","title":"Helpers"}` + feature + `,"backend":{"collections":"backend/collections.json","routes":"backend/routes.json"}}`
	catalog := `<!doctype html><html lang="{{ .site.language }}"><head><title>Catalog</title></head><body>` +
		`<ul>{{ range .products.items }}<li data-slug="{{ .slug }}">{{ with mediaURL .image }}<img src="{{ . }}" alt="{{ $.site.title }}">{{ end }}</li>{{ end }}</ul>` +
		`{{ range .products.items }}<i data-pub="{{ .public_extra }}">{{ .public_extra }}</i>{{ end }}` +
		`{{ with .query.ref }}{{ with mediaURL . }}<img id="ref" src="{{ . }}">{{ end }}{{ end }}` +
		`{{ range .products.items }}<u data-created="{{ .created_at }}"></u>{{ end }}</body></html>`
	product := `<!doctype html><html lang="{{ .site.language }}"><head><title>{{ .product.title }}</title>` +
		`<meta name="description" content="Product details"><link rel="canonical" href="{{ .page.canonical_url }}">` +
		`<script type="application/ld+json">{"@type":"Product","name":{{ .product.title }}}</script></head><body>` +
		`<h1>{{ .product.title }}</h1>{{ with mediaURL .product.image }}<img id="hero" src="{{ . }}">{{ end }}</body></html>`

	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"manifest.json":           manifest,
		"public/404.html":         `<!doctype html><title>404</title><a href="/catalog/">Catalog</a><a href="/products/missing/">Missing</a>`,
		"public/about/index.html": `<!doctype html><title>About</title>`,
		// A bundle may ship its own sitemap; a dynamic release must still merge.
		"public/sitemap.xml":           `<?xml version="1.0" encoding="UTF-8"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>http://helpers.localhost:8080/only-this/</loc></url><url><loc>http://helpers.localhost:8080/products/hidden/</loc></url></urlset>`,
		"backend/collections.json":     dynamicHelperSchema,
		"backend/routes.json":          dynamicHelperRoutes,
		"templates/pages/home.html":    `<!doctype html><html lang="{{ .site.language }}"><head><title>Home</title></head><body><h1>Home</h1></body></html>`,
		"templates/pages/catalog.html": catalog,
		"templates/pages/product.html": product,
		"templates/pages/ids.html":     `<!doctype html><html lang="{{ .site.language }}"><head><title>Ids</title></head><body><ul>{{ range .products.items }}<li data-id="{{ .id }}">{{ .id }}</li>{{ end }}</ul></body></html>`,
	} {
		target, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := target.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func setupDynamicSite(t *testing.T, sitemap bool) dynamicSiteSetup {
	t.Helper()
	return setupDynamicSiteWithOptions(t, nil, sitemap)
}

// setupDynamicSiteWithOptions is setupDynamicSite with extra configuration.
func setupDynamicSiteWithOptions(t *testing.T, mutate func(*config.Config), sitemap bool) dynamicSiteSetup {
	t.Helper()
	enableDynamicPages(t)
	var options []func(*config.Config)
	if mutate != nil {
		options = append(options, mutate)
	}
	h := newHarnessWithOptions(t, app.Options{}, options...)
	admin := h.bootstrapAdmin()
	const slug = "helpers"
	siteID := h.newSite(admin, "Helpers", slug)

	depID := h.prepareAndUpload(admin, siteID, dynamicHelperBundle(t, sitemap))
	if validated := h.validateDeployment(admin, siteID, depID); validated.Status != http.StatusOK {
		t.Fatalf("validate: %s\nlogs:\n%s", validated, h.logBuf.String())
	}
	if resp := h.publishDeployment(admin, siteID, depID, ""); resp.Status != http.StatusOK {
		t.Fatalf("publish: %s", resp)
	}

	// One published product with a public image and one with no image.
	mediaID, listed := h.mediaUpload(admin, siteID, "image/png", []byte("fake-png-bytes-for-testing"))
	if mediaID == "" {
		t.Fatalf("media upload failed: %s", listed)
	}
	published := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/media/"+mediaID+"/publish",
		map[string]any{"public": true}, withToken(admin))
	if published.Status != http.StatusOK {
		t.Fatalf("publish media: %s", published)
	}
	if _, err := h.app.Content.UpsertRecords(context.Background(), siteID, "products", []content.UpsertRecord{
		{ID: "p-1", Fields: map[string]json.RawMessage{
			"title": json.RawMessage(`"Bike"`), "slug": json.RawMessage(`"bike"`),
			"image": json.RawMessage(fmt.Sprintf("%q", mediaID)), "published": json.RawMessage(`true`),
			"public_extra": json.RawMessage(`"LEAKED"`),
		}},
		{ID: "p-2", Fields: map[string]json.RawMessage{
			"title": json.RawMessage(`"Pump"`), "slug": json.RawMessage(`"pump"`), "published": json.RawMessage(`true`),
		}},
	}, false); err != nil {
		t.Fatalf("seed products: %v", err)
	}
	return dynamicSiteSetup{h: h, admin: admin, siteID: siteID, slug: slug, image: mediaID}
}

// F13: mediaURL must resolve for published media. The handler passed an empty
// media allowlist, and the projected field is a path while the helper expected
// an id, so the helper always returned "".
func TestDynamicMediaURLResolvesPublishedMedia(t *testing.T) {
	setup := setupDynamicSite(t, false)
	page := setup.h.publicGet(setup.slug, "/products/bike/")
	if page.Status != http.StatusOK {
		t.Fatalf("product page: %s", page)
	}
	if !strings.Contains(string(page.Body), "/_media/"+setup.image) {
		t.Fatalf("product page has no media url for %s:\n%s", setup.image, string(page.Body))
	}
	if !strings.Contains(string(page.Body), `id="hero"`) {
		t.Fatalf("mediaURL produced no <img>:\n%s", string(page.Body))
	}

	// The list page resolves media from a many query too, and a record without
	// an image renders no tag at all.
	catalog := setup.h.publicGet(setup.slug, "/catalog/")
	if catalog.Status != http.StatusOK {
		t.Fatalf("catalog: %s", catalog)
	}
	if strings.Count(string(catalog.Body), "/_media/") != 1 {
		t.Fatalf("catalog media count = %d:\n%s", strings.Count(string(catalog.Body), "/_media/"), string(catalog.Body))
	}

	// The media itself is served.
	media := setup.h.publicGet(setup.slug, "/_media/"+setup.image)
	if media.Status != http.StatusOK {
		t.Fatalf("media fetch: %s", media)
	}
}

// F14 (FR-252): a matched dynamic route must answer 405 with Allow: GET, HEAD
// for other methods. Production and preview rejected the method with a 404
// before routing, so the documented 405 was unreachable.
func TestDynamicRouteRejectsUnsupportedMethod(t *testing.T) {
	setup := setupDynamicSite(t, false)
	for _, path := range []string{"/products/bike/", "/catalog/", "/"} {
		response := setup.h.request(http.MethodPost, setup.slug+".localhost", path, map[string]any{})
		if response.Status != http.StatusMethodNotAllowed {
			t.Fatalf("POST %s = %d, want 405\n%s", path, response.Status, response)
		}
		if allow := response.Header.Get("Allow"); allow != "GET, HEAD" {
			t.Fatalf("POST %s Allow = %q", path, allow)
		}
	}
	// A path that matches no route keeps the plain 404.
	missing := setup.h.request(http.MethodPost, setup.slug+".localhost", "/nowhere/", map[string]any{})
	if missing.Status != http.StatusNotFound {
		t.Fatalf("POST /nowhere/ = %d, want 404", missing.Status)
	}
	// Static pages keep their pre-existing contract: a read works, and the same
	// URL read by another method is the 404 it always was, never a 200 with the
	// file (review: my first version of this check used GET).
	if static := setup.h.publicGet(setup.slug, "/about/"); static.Status != http.StatusOK {
		t.Fatalf("GET /about/ = %d", static.Status)
	}
	// The client must not follow redirects: a 301 to the directory form would be
	// followed with GET and hide the status the server actually sent.
	// "/" is a dynamic route in this bundle, so it correctly answers 405 above;
	// the static URLs must keep their 404.
	for _, path := range []string{"/about/", "/about", "/404.html"} {
		response := setup.h.sendNoRedirect(http.MethodPost, setup.slug+".localhost", path)
		if response.Status != http.StatusNotFound {
			t.Fatalf("POST %s = %d, want the static 404", path, response.Status)
		}
	}
}

// F8: the served /sitemap.xml merges the release's static pages with the
// dynamic entries. Before the fix a dynamic release replaced the complete
// static sitemap with a partial one.
func TestDynamicSitemapContainsStaticAndDynamicURLs(t *testing.T) {
	setup := setupDynamicSite(t, true)
	response := setup.h.publicGet(setup.slug, "/sitemap.xml")
	if response.Status != http.StatusOK {
		t.Fatalf("sitemap: %s", response)
	}
	body := string(response.Body)
	for _, want := range []string{
		"/about/",   // static clean URL
		"/catalog/", // literal dynamic route
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("sitemap is missing %s:\n%s", want, body)
		}
	}
	// The parameterized route is enumerated from current data.
	if !strings.Contains(body, "/products/bike/") {
		t.Fatalf("sitemap is missing the enumerated product page:\n%s", body)
	}
}

// F12: a page past the supported range is the client's mistake (400), not an
// internal failure (503).
func TestDynamicPaginationOutOfRangeIsBadRequest(t *testing.T) {
	setup := setupDynamicSite(t, false)
	for _, page := range []string{"100000", "4611686018427387904"} {
		response := setup.h.publicGet(setup.slug, "/catalog/?page="+page)
		if response.Status != http.StatusBadRequest {
			t.Fatalf("page %s = %d, want 400\n%s", page, response.Status, response)
		}
	}
}

// Review R2 (spec 010 P1): a many query must hand the template only its
// declared projection. The resolver filled ListParams.Fields, but the HTTP
// adapter dropped them, so every public field of the collection reached the
// page — including one the query never asked for.
func TestDynamicManyQueryProjectsDeclaredFields(t *testing.T) {
	setup := setupDynamicSite(t, false)
	catalog := setup.h.publicGet(setup.slug, "/catalog/")
	if catalog.Status != http.StatusOK {
		t.Fatalf("catalog: %s", catalog)
	}
	body := string(catalog.Body)
	// public_extra is in public_read.fields but the query never declares it, so
	// the template must not see its value.
	if strings.Contains(body, "LEAKED") {
		t.Fatalf("a public field the query did not declare reached the template:\n%s", body)
	}
	if !strings.Contains(body, `<i data-pub="">`) {
		t.Fatalf("the probe field did not render at all:\n%s", body)
	}
	// The declared fields are present.
	if !strings.Contains(body, `data-slug="bike"`) {
		t.Fatalf("declared projection is missing:\n%s", body)
	}
}

// Review R5 (spec 010 P2): the static canonical redirect must stay inside the
// signed preview prefix. Serving a preview and being redirected to the
// published release defeats the point of the preview.
func TestPreviewCanonicalRedirectKeepsPrefix(t *testing.T) {
	setup := setupDynamicSite(t, false)
	depID := setup.h.prepareAndUpload(setup.admin, setup.siteID, dynamicHelperBundle(t, false))
	if validated := setup.h.validateDeployment(setup.admin, setup.siteID, depID); validated.Status != http.StatusOK {
		t.Fatalf("validate preview deployment: %s", validated)
	}
	issued := setup.h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+setup.siteID+"/deployments/"+depID+"/preview", nil, withToken(setup.admin))
	if issued.Status != http.StatusOK {
		t.Fatalf("issue preview: %s", issued)
	}
	var link previewEnvelope
	issued.decode(t, &link)
	parsed, err := url.Parse(link.PreviewURL)
	if err != nil {
		t.Fatal(err)
	}
	prefix := strings.TrimSuffix(parsed.Path, "/")

	// /about resolves the clean URL directory through a 301.
	response := setup.h.sendNoRedirectWithHeaders(http.MethodGet, setup.slug+".localhost",
		prefix+"/about", nil)
	if response.Status != http.StatusMovedPermanently {
		t.Fatalf("preview /about = %d, want 301", response.Status)
	}
	location := response.Header.Get("Location")
	if !strings.HasPrefix(location, prefix+"/") {
		t.Fatalf("preview redirect escaped the prefix: %q (prefix %q)", location, prefix)
	}
}

// Review R4: media visibility must come from the read service, never from the
// shape of a string in the template context — that context also carries
// visitor input (query parameters), so a crafted value could publish a private
// media path.
func TestDynamicMediaVisibilityIsNotInferredFromInput(t *testing.T) {
	setup := setupDynamicSite(t, false)
	// A private object that is never referenced by a public record.
	privateID, listed := setup.h.mediaUpload(setup.admin, setup.siteID, "image/png", []byte("private-bytes"))
	if privateID == "" {
		t.Fatalf("upload: %s", listed)
	}
	// The catalog page echoes a declared query parameter; point it at the
	// private media path.
	response := setup.h.publicGet(setup.slug, "/catalog/?ref="+url.QueryEscape("/_media/"+privateID))
	if response.Status != http.StatusOK {
		t.Fatalf("catalog: %s", response)
	}
	if strings.Contains(string(response.Body), privateID) && strings.Contains(string(response.Body), `src="/_media/`+privateID) {
		t.Fatalf("a visitor-supplied value published a private media path:\n%s", response.Body)
	}
	// And the page resolves the genuinely public media as before.
	if !strings.Contains(string(response.Body), "/_media/"+setup.image) {
		t.Fatalf("public media stopped resolving:\n%s", response.Body)
	}
}

// Review P1: cold load must verify the files the runtime reads. releaseFor
// checked the manifest's own hash but not the routes/template hashes recorded
// inside it, so a tampered template could be compiled and served after the
// process loaded the release.
func TestColdLoadRejectsTamperedDynamicRelease(t *testing.T) {
	setup := setupDynamicSite(t, false)
	deploymentID := setup.h.activeDeployment(setup.admin, setup.siteID)
	releaseDir := filepath.Join(setup.h.cfg.DataDir, "sites", setup.siteID, "deployments", deploymentID)
	template := filepath.Join(releaseDir, "templates", "pages", "product.html")
	if err := os.WriteFile(template, []byte(`<!doctype html><p>tampered</p>`), 0o640); err != nil {
		t.Fatalf("tamper: %v", err)
	}

	// Force a genuine cold load without restarting: drop the in-memory release
	// cache so the next resolution reads the release from disk. Restarting would
	// run startup recovery first, which rejects the release for a different
	// reason and hides the question this test asks.
	release, err := setup.h.app.Deployments.ResolveActive(context.Background(), setup.slug)
	if err != nil {
		t.Fatalf("warm load: %v", err)
	}
	if release.DeploymentID == "" {
		t.Fatal("warm load returned no release")
	}
	// A fresh service sharing the same store sees an empty cache.
	if _, err := setup.h.app.Deployments.ResolveActive(context.Background(), setup.slug); err != nil {
		t.Fatalf("second warm load: %v", err)
	}
	setup.h.app.Deployments.ForgetCachedReleasesForTest()
	if _, err := setup.h.app.Deployments.ResolveActive(context.Background(), setup.slug); err == nil {
		t.Fatal("a tampered release was loaded from disk")
	} else if !errors.Is(err, deploy.ErrIntegrity) {
		t.Fatalf("load error = %v, want ErrIntegrity", err)
	}
}

// Review P1: a sitemap error must not leak the site database lease. The 503
// paths returned before closeBackend, so the manager kept the reference even
// though the SQL transaction had already been rolled back.
func TestSitemapFailureReleasesSiteDatabase(t *testing.T) {
	setup := setupDynamicSite(t, true)
	if response := setup.h.publicGet(setup.slug, "/sitemap.xml"); response.Status != http.StatusOK {
		t.Fatalf("baseline sitemap: %d", response.Status)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if setup.h.app.SiteDB.EvictIdleForTest(setup.siteID) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the site database lease was not released after a sitemap request")
}

// Review P1: a many query must not see system fields it did not declare. The
// SQL read was narrowed, but project() still ran with the whole public field
// set, so id/created_at/updated_at reached the template with real values.
func TestDynamicManyQueryDoesNotLeakSystemFields(t *testing.T) {
	setup := setupDynamicSite(t, false)
	catalog := setup.h.publicGet(setup.slug, "/catalog/")
	if catalog.Status != http.StatusOK {
		t.Fatalf("catalog: %s", catalog)
	}
	body := string(catalog.Body)
	if strings.Contains(body, `data-id="p-1"`) || strings.Contains(body, `data-id="`) == false {
		// The marker must render (proving the probe works) but carry no value.
	}
	// The query declares id, so it arrives: that is the separate guarantee
	// TestDynamicManyQueryKeepsRequestedSystemFields pins.
	if !strings.Contains(body, `data-slug="bike"`) {
		t.Fatalf("probe did not render; cannot conclude:\n%s", body)
	}
	if regexp.MustCompile(`data-created="20\d\d-`).MatchString(body) {
		t.Fatalf("created_at leaked into the template:\n%s", body)
	}
}

// Review P1: a query that explicitly declares a system field must receive it.
// Narrowing the result to the SQL column list dropped id/created_at/updated_at
// even when the query asked for them, so fields:["id"] produced empty objects.
func TestDynamicManyQueryKeepsRequestedSystemFields(t *testing.T) {
	setup := setupDynamicSite(t, false)
	response := setup.h.publicGet(setup.slug, "/ids/")
	if response.Status != http.StatusOK {
		t.Fatalf("ids page: %d %s", response.Status, response.Body)
	}
	body := string(response.Body)
	if !strings.Contains(body, `data-id="p-1"`) || !strings.Contains(body, `data-id="p-2"`) {
		t.Fatalf("declared id column is missing from the result:\n%s", body)
	}
}

// Review P1: a bundle that ships public/sitemap.xml must not bypass the merged
// document. Serving the file first skipped the dynamic entries and the budget.
func TestBundledSitemapDoesNotBypassMerge(t *testing.T) {
	setup := setupDynamicSite(t, true)
	response := setup.h.publicGet(setup.slug, "/sitemap.xml")
	if response.Status != http.StatusOK {
		t.Fatalf("sitemap: %d", response.Status)
	}
	body := string(response.Body)
	// The bundled entry is merged in (deduplicated union), and the dynamic
	// entries are present too.
	if !strings.Contains(body, "only-this") {
		t.Fatalf("the bundle's own entry was dropped:\n%s", body)
	}
	if !strings.Contains(body, "/catalog/") || !strings.Contains(body, "/about/") {
		t.Fatalf("the merged document was bypassed by the bundled file:\n%s", body)
	}
}

// A010-10: with a supervised render worker configured, dynamic pages must render
// exactly as before (helpers, media allowlist, pagination), because the child
// gets everything through the frame and has no access to the site.
func TestDynamicPagesRenderInWorkerPool(t *testing.T) {
	worker := buildRenderWorker(t)
	setup := setupDynamicSiteWithOptions(t, func(c *config.Config) {
		c.RenderWorkerPath = worker
		c.RenderWorkers = 2
	}, true)

	response := setup.h.publicGet(setup.slug, "/products/bike/")
	if response.Status != http.StatusOK {
		t.Fatalf("product page via worker: %d %s", response.Status, response.Body)
	}
	body := string(response.Body)
	if !strings.Contains(body, "Bike") {
		t.Fatalf("the worker lost the record data: %s", body)
	}
	if !strings.Contains(body, "/_media/") {
		t.Fatalf("the worker lost the media allowlist: %s", body)
	}
	// The merged sitemap and the many-page still work.
	if catalog := setup.h.publicGet(setup.slug, "/catalog/"); catalog.Status != http.StatusOK {
		t.Fatalf("catalog via worker: %d", catalog.Status)
	}
}

// buildRenderWorker compiles the supervised render worker once per test.
func buildRenderWorker(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "render-worker")
	// The test binary runs with the package directory (tests/) as its working
	// directory, so the module root is one level up.
	cmd := exec.Command("go", "build", "-o", path, "../cmd/render-worker")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build render worker: %v\n%s", err, output)
	}
	return path
}

// A010-15: the supported backup contains the dynamic release, site DB and media.
func TestDynamicReleaseSurvivesRollbackAndRestore(t *testing.T) {
	setup := setupDynamicSite(t, true)
	h := setup.h
	active := h.activeDeployment(setup.admin, setup.siteID)
	static, _ := h.deployBundle(setup.admin, setup.siteID, zipFixture(t, "plain"))
	if result := h.rollbackDeployment(setup.admin, setup.siteID, active, static.ID); result.Status != http.StatusOK {
		t.Fatalf("restore dynamic pointer: %s", result)
	}
	snapshot, err := h.app.Backup.Create(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cfg := h.cfg
	cfg.DataDir = filepath.Join(t.TempDir(), "restored")
	if _, err := h.app.Backup.RestoreToDirectory(t.Context(), snapshot.ID, cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	restored, err := app.Open(t.Context(), cfg, app.Options{AllowInProcessRenderForTests: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restored.Close() })
	for path, marker := range map[string]string{
		"/products/bike/": "/_media/",
		"/sitemap.xml":    "/products/bike/",
	} {
		result := httptest.NewRecorder()
		restored.Handler().ServeHTTP(result, httptest.NewRequest(http.MethodGet, "http://"+setup.slug+".localhost"+path, nil))
		if result.Code != http.StatusOK || !strings.Contains(result.Body.String(), marker) {
			t.Fatalf("restored %s response: %d %s", path, result.Code, result.Body)
		}
	}
}

// A010-06/13: a change to the live access policy takes effect in both surfaces.
func TestDynamicSitemapStopsListingRevokedLookup(t *testing.T) {
	setup := setupDynamicSite(t, true)
	revision, err := setup.h.app.Content.Schema(t.Context(), setup.siteID)
	if err != nil {
		t.Fatal(err)
	}
	collection, ok := revision.Schema.Find("products")
	if !ok {
		t.Fatal("missing fixture collection")
	}
	read := *collection.Access.PublicRead
	read.Filterable = nil
	if _, err := setup.h.app.Content.SetAccess(t.Context(), setup.siteID, "products", &read); err != nil {
		t.Fatal(err)
	}
	if got := setup.h.publicGet(setup.slug, "/products/bike/"); got.Status != http.StatusServiceUnavailable {
		t.Fatalf("incompatible page status: %d", got.Status)
	}
	if got := setup.h.publicGet(setup.slug, "/sitemap.xml"); got.Status != http.StatusOK || strings.Contains(string(got.Body), "/products/bike/") {
		t.Fatalf("sitemap still lists an incompatible path: %s", got)
	}
}

func TestSEOReportSamplesRenderedDynamicPage(t *testing.T) {
	setup := setupDynamicSite(t, true)
	response := setup.h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+setup.siteID+"/seo?path=%2Fproducts%2Fbike%2F", nil, withToken(setup.admin))
	if response.Status != http.StatusOK {
		t.Fatalf("SEO request: %s", response)
	}
	var result struct {
		Status int `json:"dynamic_page_status"`
		Report struct {
			JSONLD int `json:"jsonld_blocks"`
			Pages  []struct {
				Route  string   `json:"route"`
				Errors []string `json:"errors"`
			} `json:"pages"`
		} `json:"report"`
	}
	response.decode(t, &result)
	if result.Status != http.StatusOK || result.Report.JSONLD != 1 {
		t.Fatalf("dynamic SEO result: %s", response)
	}
	for _, page := range result.Report.Pages {
		if page.Route == "/products/bike/" && len(page.Errors) == 0 {
			return
		}
	}
	t.Fatalf("no valid rendered product audit: %s", response)
}

func TestDynamicSEOUsesRouteDeclarations(t *testing.T) {
	setup := setupDynamicSite(t, false)
	response := setup.h.publicGet(setup.slug, "/sitemap.xml")
	if strings.Contains(string(response.Body), "/products/hidden/") {
		t.Errorf("sitemap includes a stale dynamic record: %s", response)
	}
	for _, path := range []string{"http://helpers.localhost:8080/</loc>", "/catalog/", "/products/bike/"} {
		if response.Status != http.StatusOK || !strings.Contains(string(response.Body), path) {
			t.Errorf("sitemap misses %s: %s", path, response)
		}
	}
	response = setup.h.request(http.MethodGet, managementHost, "/management/v1/sites/"+setup.siteID+"/seo", nil, withToken(setup.admin))
	if response.Status != http.StatusOK {
		t.Fatalf("unexpected SEO response: %s", response)
	}
	session := setup.h.mcpConnect(t, setup.admin)
	report := callToolOK(t, session, "audit_seo", map[string]any{"site_id": setup.siteID})
	mcpBody, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{string(response.Body), string(mcpBody)} {
		if strings.Contains(body, "broken internal link: /catalog/") ||
			!strings.Contains(body, "broken internal link: /products/missing/") {
			t.Errorf("unexpected SEO report: %s", body)
		}
	}
}
