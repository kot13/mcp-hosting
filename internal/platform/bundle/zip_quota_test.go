package bundle

import (
	"os"
	"strings"
	"testing"
)

// zipEntry mirrors the anonymous struct archiveBytes accepts.
type zipEntry = struct {
	Name string
	Body []byte
	Mode os.FileMode
}

// F2: templates must be accounted against the archive quotas before their
// bodies are read, exactly like public/ files. Previously the 4 MiB template
// total was checked only after every template was already in memory, and
// templates were excluded from MaxExtractedBytes and the compression ratio.
func TestTemplateQuotasApplyBeforeReading(t *testing.T) {
	enableDynamicPages(t)
	const dynamicManifest = `{"schema_version":1,"name":"Quota","backend":{"routes":"backend/routes.json"}}`
	const routes = `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"a","path":"/a/","template":"pages/a.html"}]}`

	build := func(perTemplate int) []byte {
		body := strings.Repeat("b", perTemplate)
		return archiveBytes(t, []zipEntry{
			{Name: "manifest.json", Body: []byte(dynamicManifest)},
			{Name: "public/index.html", Body: []byte("<!doctype html><h1>x</h1>")},
			{Name: "backend/routes.json", Body: []byte(routes)},
			{Name: "templates/pages/a.html", Body: []byte(`<h1>a</h1>`)},
			{Name: "templates/partials/p1.html", Body: []byte(`{{ define "p1" }}` + body + `{{ end }}`)},
			{Name: "templates/partials/p2.html", Body: []byte(`{{ define "p2" }}` + body + `{{ end }}`)},
			{Name: "templates/partials/p3.html", Body: []byte(`{{ define "p3" }}` + body + `{{ end }}`)},
		})
	}

	t.Run("template total is enforced", func(t *testing.T) {
		// Each template is under MaxTemplateBytes (256 KiB) and the extracted
		// quota, but 18 x 250 KiB exceeds MaxTemplateTotalBytes (4 MiB).
		body := strings.Repeat("b", 250<<10)
		entries := []zipEntry{
			{Name: "manifest.json", Body: []byte(dynamicManifest)},
			{Name: "public/index.html", Body: []byte("<!doctype html><h1>x</h1>")},
			{Name: "backend/routes.json", Body: []byte(routes)},
			{Name: "templates/pages/a.html", Body: []byte(`<h1>a</h1>`)},
		}
		for i := 0; i < 18; i++ {
			entries = append(entries, zipEntry{Name: "templates/partials/p" + string(rune('a'+i)) + ".html", Body: []byte(body)})
		}
		limits := defaultLimits()
		limits.MaxExtractedBytes = 40 << 20
		report, _, err := ValidateArchive(writeArchive(t, archiveBytes(t, entries)), limits)
		if err != nil {
			t.Fatal(err)
		}
		if !containsIssue(report, "template_limit_exceeded") {
			t.Fatalf("expected template_limit_exceeded, got %v", issueCodes(report))
		}
	})

	t.Run("templates count towards extracted size", func(t *testing.T) {
		limits := defaultLimits()
		limits.MaxExtractedBytes = 400 << 10 // smaller than the templates alone
		report, _, err := ValidateArchive(writeArchive(t, build(150<<10)), limits)
		if err != nil {
			t.Fatal(err)
		}
		if !containsIssue(report, "quota_exceeded") {
			t.Fatalf("expected extracted-size quota_exceeded, got %v", issueCodes(report))
		}
	})

	t.Run("ordinary bundle still validates", func(t *testing.T) {
		report, _, err := ValidateArchive(writeArchive(t, build(1<<10)), defaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Errors) != 0 {
			t.Fatalf("unexpected errors: %v", issueCodes(report))
		}
	})
}

func containsIssue(report *Report, code string) bool {
	for _, issue := range report.Errors {
		if issue.Code == code {
			return true
		}
	}
	return false
}

func issueCodes(report *Report) []string {
	codes := make([]string, 0, len(report.Errors))
	for _, issue := range report.Errors {
		codes = append(codes, issue.Code)
	}
	return codes
}

// F7: a dynamic route must be satisfiable by the bundle. A route pointing at a
// template the bundle does not carry, or a route that a static page shadows,
// used to validate cleanly and only fail (or silently disappear) at request
// time.
func TestDynamicRoutesMustBeSatisfiable(t *testing.T) {
	enableDynamicPages(t)
	const manifest = `{"schema_version":1,"name":"Routes","backend":{"routes":"backend/routes.json"}}`
	const engine = `"template_engine":"go-html-v1",`

	build := func(routesJSON string, extra map[string]string) []byte {
		entries := []zipEntry{
			{Name: "manifest.json", Body: []byte(manifest)},
			{Name: "public/index.html", Body: []byte("<!doctype html><h1>x</h1>")},
			{Name: "backend/routes.json", Body: []byte(routesJSON)},
			{Name: "templates/pages/post.html", Body: []byte(`<h1>{{ .post.title }}</h1>`)},
		}
		for name, body := range extra {
			entries = append(entries, zipEntry{Name: name, Body: []byte(body)})
		}
		return archiveBytes(t, entries)
	}

	t.Run("route template is missing from the bundle", func(t *testing.T) {
		routesJSON := `{"schema_version":1,` + engine + `"routes":[{"name":"post","path":"/blog/{slug}/","template":"pages/absent.html","queries":{}}]}`
		report, _, err := ValidateArchive(writeArchive(t, build(routesJSON, nil)), defaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if !containsIssue(report, "route_template_missing") {
			t.Fatalf("expected route_template_missing, got %v", issueCodes(report))
		}
	})

	t.Run("static clean URL shadows a dynamic route", func(t *testing.T) {
		routesJSON := `{"schema_version":1,` + engine + `"routes":[{"name":"about","path":"/about/","template":"pages/post.html","queries":{}}]}`
		report, _, err := ValidateArchive(writeArchive(t, build(routesJSON, map[string]string{
			"public/about/index.html": `<!doctype html><h1>static</h1>`,
		})), defaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if !containsIssue(report, "route_conflict") {
			t.Fatalf("expected route_conflict (static shadowing), got %v", issueCodes(report))
		}
	})

	t.Run("satisfiable routes still validate", func(t *testing.T) {
		routesJSON := `{"schema_version":1,` + engine + `"routes":[{"name":"post","path":"/blog/{slug}/","template":"pages/post.html","queries":{}}]}`
		report, _, err := ValidateArchive(writeArchive(t, build(routesJSON, nil)), defaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Errors) != 0 {
			t.Fatalf("unexpected errors: %v", issueCodes(report))
		}
	})
}

// Review R3: a route whose page includes partials must validate. The entry
// point check built a one-file registry, so every real bundle failed with
// "includes undefined template".
func TestRoutePagesMayUsePartials(t *testing.T) {
	enableDynamicPages(t)
	const manifest = `{"schema_version":1,"name":"Partials","backend":{"routes":"backend/routes.json"}}`
	const routesJSON = `{"schema_version":1,"template_engine":"go-html-v1","routes":[
	 {"name":"home","path":"/","template":"pages/home.html"},
	 {"name":"post","path":"/blog/{slug}/","template":"pages/blog/post.html","queries":{}}]}`
	entries := []zipEntry{
		{Name: "manifest.json", Body: []byte(manifest)},
		{Name: "backend/routes.json", Body: []byte(routesJSON)},
		{Name: "templates/pages/home.html", Body: []byte(`<!doctype html><body>{{ template "partials/header" . }}</body>`)},
		// A nested page directory and a nested partial are both allowed.
		{Name: "templates/pages/blog/post.html", Body: []byte(`<!doctype html><body>{{ template "partials/cards/meta" . }}</body>`)},
		{Name: "templates/partials/header.html", Body: []byte(`{{ define "partials/header" }}<header>x</header>{{ end }}`)},
		{Name: "templates/partials/cards/meta.html", Body: []byte(`{{ define "partials/cards/meta" }}<p>meta</p>{{ end }}`)},
	}
	report, _, err := ValidateArchive(writeArchive(t, archiveBytes(t, entries)), defaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Errors) != 0 {
		t.Fatalf("a bundle with partials must validate: %v", report.Errors)
	}
}
