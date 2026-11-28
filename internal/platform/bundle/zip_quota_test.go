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
	const dynamicManifest = `{"schema_version":1,"name":"Quota","backend":{"routes":"backend/routes.json"}}`
	const routes = `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"a","path":"/a/","template":"pages/a.html"}]}`

	build := func(perTemplate int) []byte {
		body := strings.Repeat("b", perTemplate)
		return archiveBytes(t, []zipEntry{
			{Name: "manifest.json", Body: []byte(dynamicManifest)},
			{Name: "public/index.html", Body: []byte("<!doctype html><h1>x</h1>")},
			{Name: "backend/routes.json", Body: []byte(routes)},
			{Name: "templates/pages/a.html", Body: []byte(`<h1>a</h1>`)},
			{Name: "templates/partials/p1.html", Body: []byte(body)},
			{Name: "templates/partials/p2.html", Body: []byte(body)},
			{Name: "templates/partials/p3.html", Body: []byte(body)},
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
