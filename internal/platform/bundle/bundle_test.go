package bundle

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func defaultLimits() Limits {
	return Limits{
		MaxBytes:            1 << 20,
		MaxExtractedBytes:   4 << 20,
		MaxFileBytes:        1 << 20,
		MaxFiles:            100,
		MaxCompressionRatio: 100,
		MaxManifestBytes:    64 << 10,
	}
}

func archiveBytes(t *testing.T, entries []struct {
	Name string
	Body []byte
	Mode os.FileMode
}) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for _, entry := range entries {
		header := &zip.FileHeader{Name: entry.Name, Method: zip.Deflate}
		mode := entry.Mode
		if mode == 0 {
			mode = 0o644
		}
		header.SetMode(mode)
		target, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := target.Write(entry.Body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func writeArchive(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bundle.zip")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func validEntries() []struct {
	Name string
	Body []byte
	Mode os.FileMode
} {
	return []struct {
		Name string
		Body []byte
		Mode os.FileMode
	}{
		{Name: "manifest.json", Body: []byte(`{"schema_version":1,"name":"Unit","public_dir":"public","routing":{"clean_urls":true,"not_found":"404.html"}}`)},
		{Name: "public/index.html", Body: []byte("<!doctype html><h1>unit</h1>")},
		{Name: "public/404.html", Body: []byte("<!doctype html><h1>404</h1>")},
		{Name: "public/assets/app.js", Body: []byte("console.log(1)")},
	}
}

func TestParseManifest(t *testing.T) {
	manifest, issues := ParseManifest([]byte(`{"schema_version":1,"name":"  My Site  ","features":{"seo":true}}`), 1<<16)
	if len(issues) == 0 || issues[0].Code != "capability_planned" || issues[0].Severity != "warning" {
		t.Fatalf("expected a capability warning, got %+v", issues)
	}
	if manifest.Name != "  My Site  " || manifest.PublicDir != "public" || !manifest.CleanURLsEnabled() {
		t.Fatalf("manifest = %+v", manifest)
	}

	cases := map[string]string{
		"missing name":       `{"schema_version":1}`,
		"wrong version":      `{"schema_version":2,"name":"x"}`,
		"unknown field":      `{"schema_version":1,"name":"x","build_command":"npm build"}`,
		"unknown public_dir": `{"schema_version":1,"name":"x","public_dir":"dist"}`,
		"unsafe not_found":   `{"schema_version":1,"name":"x","routing":{"not_found":"../secret"}}`,
		"bad routes path":    `{"schema_version":1,"name":"x","backend":{"routes":"backend/wrong.json"}}`,
		"bad commerce path":  `{"schema_version":1,"name":"x","backend":{"commerce":"backend/other.json"}}`,
		"two objects":        `{"schema_version":1,"name":"x"}{"schema_version":1,"name":"y"}`,
		"trailing garbage":   `{"schema_version":1,"name":"x"} garbage`,
		"wrong type":         `{"schema_version":"1","name":"x"}`,
	}
	wantCodes := map[string]string{
		"missing name":       "manifest_invalid",
		"wrong version":      "unsupported_schema_version",
		"unknown field":      "unsupported_field",
		"unknown public_dir": "unsupported_field",
		"unsafe not_found":   "manifest_invalid",
		"bad routes path":    "unsupported_field",
		"bad commerce path":  "unsupported_field",
		"two objects":        "manifest_invalid",
		"trailing garbage":   "manifest_invalid",
		"wrong type":         "invalid JSON",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, issues := ParseManifest([]byte(body), 1<<16)
			if len(issues) == 0 {
				t.Fatal("expected a validation issue")
			}
			if name == "wrong type" {
				if !strings.Contains(issues[0].Message, "expected an integer, got a string") ||
					!strings.Contains(issues[0].Message, "at schema_version") {
					t.Fatalf("unexpected message: %+v", issues[0])
				}
				return
			}
			if issues[0].Code != wantCodes[name] {
				t.Fatalf("code = %q, want %q (%+v)", issues[0].Code, wantCodes[name], issues)
			}
		})
	}

	if _, issues := ParseManifest([]byte(`{"schema_version":1,"name":"x"}`), 4); len(issues) == 0 || issues[0].Code != "quota_exceeded" {
		t.Fatalf("manifest size limit not enforced: %+v", issues)
	}
}

func TestNormalizeEntryPath(t *testing.T) {
	valid := map[string]string{
		"manifest.json":            "manifest.json",
		"public/index.html":        "public/index.html",
		"public/.well-known/x.txt": "public/.well-known/x.txt",
		"public/assets/app.js":     "public/assets/app.js",
	}
	for raw, want := range valid {
		got, code := NormalizeEntryPath(raw)
		if code != "" || got != want {
			t.Fatalf("NormalizeEntryPath(%q) = %q, %q", raw, got, code)
		}
	}
	invalid := map[string]string{
		"":                       "invalid_path",
		"/etc/passwd":            "zip_slip",
		"../evil.html":           "zip_slip",
		"public/../../evil.html": "zip_slip",
		`public\evil.html`:       "zip_slip",
		"C:/windows/evil":        "zip_slip",
		"public/.env":            "hidden_path",
		"public/.git/config":     "hidden_path",
		"public//index.html":     "zip_slip",
		"public/./index.html":    "zip_slip",
		strings.Repeat("a", 300): "invalid_path",
	}
	for raw, want := range invalid {
		if _, code := NormalizeEntryPath(raw); code != want {
			t.Fatalf("NormalizeEntryPath(%q) code = %q, want %q", raw, code, want)
		}
	}
}

func TestCheckPublicFileAndMIME(t *testing.T) {
	if code, _ := CheckPublicFile("index.html"); code != "" {
		t.Fatalf("index.html rejected: %s", code)
	}
	if code, _ := CheckPublicFile("_platform/evil.html"); code != "reserved_path" {
		t.Fatalf("reserved path code = %q", code)
	}
	if code, _ := CheckPublicFile("manifest.json"); code != "reserved_path" {
		t.Fatalf("platform file code = %q", code)
	}
	if code, _ := CheckPublicFile("app.exe"); code != "unsupported_file_type" {
		t.Fatalf("exe code = %q", code)
	}
	if media, ok := MIMEType("app.js"); !ok || media != "text/javascript" {
		t.Fatalf("js mime = %q %v", media, ok)
	}
	if _, ok := MIMEType("source.map"); ok {
		t.Fatal("source maps must not be allowed")
	}
	if !IsTextMediaType("text/html") || IsTextMediaType("image/png") {
		t.Fatal("text media detection is wrong")
	}
}

func TestValidateAndExtract(t *testing.T) {
	path := writeArchive(t, archiveBytes(t, validEntries()))
	report, plan, err := ValidateArchive(path, defaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if !report.Valid || plan == nil || len(plan.Files) != 3 {
		t.Fatalf("report=%+v plan=%+v", report, plan)
	}
	if report.Manifest == nil || report.Manifest.Name != "Unit" {
		t.Fatalf("manifest = %+v", report.Manifest)
	}

	publicDir := filepath.Join(t.TempDir(), "public")
	index, err := Extract(path, publicDir, plan, defaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if len(index) != 3 || index["index.html"].MIME != "text/html" {
		t.Fatalf("index = %+v", index)
	}
	fileName := filepath.Join(publicDir, "index.html")
	if body, err := os.ReadFile(fileName); err != nil || !strings.Contains(string(body), "unit") {
		t.Fatalf("extracted file: %v %s", err, body)
	}

	checksumOne, err := WriteFileIndex(filepath.Dir(publicDir), index)
	if err != nil {
		t.Fatal(err)
	}
	checksumTwo, err := WriteFileIndex(filepath.Dir(publicDir), index)
	if err != nil || checksumOne != checksumTwo {
		t.Fatalf("file index checksum is not deterministic: %q %q %v", checksumOne, checksumTwo, err)
	}
	loaded, loadedChecksum, err := ReadFileIndex(filepath.Dir(publicDir))
	if err != nil || loadedChecksum != checksumOne || len(loaded) != 3 {
		t.Fatalf("ReadFileIndex: %v %q", err, loadedChecksum)
	}
	if err := VerifyRelease(publicDir, loaded); err != nil {
		t.Fatalf("VerifyRelease: %v", err)
	}

	// Tampering is detected.
	if err := os.WriteFile(fileName, []byte("tampered!"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := VerifyRelease(publicDir, loaded); err == nil {
		t.Fatal("tampered release passed verification")
	}

	// A second extraction into the same directory must not overwrite files.
	if _, err := Extract(path, publicDir, plan, defaultLimits()); err == nil {
		t.Fatal("duplicate extraction overwrote existing files")
	}
}

// dynamicEntries builds a valid dynamic bundle: static home absent, / served by
// a dynamic route, plus templates/ and backend/routes.json.
func dynamicEntries() []struct {
	Name string
	Body []byte
	Mode os.FileMode
} {
	return []struct {
		Name string
		Body []byte
		Mode os.FileMode
	}{
		{Name: "manifest.json", Body: []byte(`{"schema_version":1,"name":"Unit","public_dir":"public","backend":{"collections":"backend/collections.json","routes":"backend/routes.json"}}`)},
		{Name: "backend/collections.json", Body: []byte(`{"schema_version":1,"collections":[{"name":"products","fields":{"slug":{"type":"string","required":true,"unique":true},"title":{"type":"string"},"published":{"type":"boolean","default":false}},"access":{"public_read":{"fields":["id","slug","title"],"where":{"published":true},"filterable":["slug"],"sortable":["title"]}}}]}`)},
		{Name: "backend/routes.json", Body: []byte(`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"home","path":"/","template":"pages/home.html"},{"name":"product","path":"/products/{slug}/","template":"pages/product.html","queries":{"product":{"collection":"products","mode":"one","fields":["id","slug","title"],"filter":{"slug":{"from":"route.slug"}}}}}]}`)},
		{Name: "templates/pages/home.html", Body: []byte(`<!doctype html><h1>{{ .site.title }}</h1>`)},
		{Name: "templates/pages/product.html", Body: []byte(`<!doctype html><h1>{{ .product.title }}</h1>`)},
		{Name: "templates/partials/header.html", Body: []byte(`{{ define "header" }}<header>x</header>{{ end }}`)},
		{Name: "public/404.html", Body: []byte("<!doctype html><h1>404</h1>")},
	}
}

func TestValidateDynamicBundle(t *testing.T) {
	enableDynamicPages(t)
	path := writeArchive(t, archiveBytes(t, dynamicEntries()))
	report, plan, err := ValidateArchive(path, defaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if !report.Valid {
		t.Fatalf("dynamic bundle should be valid, errors=%+v", report.Errors)
	}
	if !report.RoutesRoot {
		t.Fatal("RoutesRoot should be true for a / dynamic route")
	}
	if len(report.Templates) != 3 || plan == nil || len(plan.Templates) != 3 {
		t.Fatalf("templates = %d, plan.Templates = %d", len(report.Templates), len(plan.Templates))
	}
	if len(plan.Routes) == 0 {
		t.Fatal("plan.Routes should carry the routes declaration")
	}
	if !bytes.Contains(plan.Routes, []byte(`"path":"/"`)) {
		t.Fatalf("routes = %s", plan.Routes)
	}
	// Templates are sorted by path.
	if plan.Templates[0].Path != "pages/home.html" || plan.Templates[1].Path != "pages/product.html" {
		t.Fatalf("template order = %+v", plan.Templates)
	}
}

func TestValidateDynamicBundleNegative(t *testing.T) {
	enableDynamicPages(t)
	cases := map[string]struct {
		transform func([]struct {
			Name string
			Body []byte
			Mode os.FileMode
		}) []struct {
			Name string
			Body []byte
			Mode os.FileMode
		}
		wantCode string
	}{
		"dynamic / and index.html": {
			transform: func(entries []struct {
				Name string
				Body []byte
				Mode os.FileMode
			}) []struct {
				Name string
				Body []byte
				Mode os.FileMode
			} {
				return append(entries, struct {
					Name string
					Body []byte
					Mode os.FileMode
				}{Name: "public/index.html", Body: []byte("<h1>x</h1>")})
			},
			wantCode: "route_conflict",
		},
		"templates without routes": {
			transform: func(entries []struct {
				Name string
				Body []byte
				Mode os.FileMode
			}) []struct {
				Name string
				Body []byte
				Mode os.FileMode
			} {
				// remove routes.json + drop the backend.routes manifest ref
				var out []struct {
					Name string
					Body []byte
					Mode os.FileMode
				}
				for _, e := range entries {
					if e.Name == "backend/routes.json" {
						continue
					}
					if e.Name == "manifest.json" {
						e.Body = []byte(`{"schema_version":1,"name":"Unit","public_dir":"public","backend":{"collections":"backend/collections.json"}}`)
					}
					out = append(out, e)
				}
				return out
			},
			wantCode: "routes_missing",
		},
		"bad template path": {
			transform: func(entries []struct {
				Name string
				Body []byte
				Mode os.FileMode
			}) []struct {
				Name string
				Body []byte
				Mode os.FileMode
			} {
				return append(entries, struct {
					Name string
					Body []byte
					Mode os.FileMode
				}{Name: "templates/layouts/evil.html", Body: []byte("<h1>x</h1>")})
			},
			wantCode: "invalid_template",
		},
		"template traversal": {
			transform: func(entries []struct {
				Name string
				Body []byte
				Mode os.FileMode
			}) []struct {
				Name string
				Body []byte
				Mode os.FileMode
			} {
				return append(entries, struct {
					Name string
					Body []byte
					Mode os.FileMode
				}{Name: "templates/pages/../../evil.html", Body: []byte("<h1>x</h1>")})
			},
			wantCode: "zip_slip",
		},
		"overlapping routes": {
			transform: func(entries []struct {
				Name string
				Body []byte
				Mode os.FileMode
			}) []struct {
				Name string
				Body []byte
				Mode os.FileMode
			} {
				for i := range entries {
					if entries[i].Name == "backend/routes.json" {
						entries[i].Body = []byte(`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"home","path":"/","template":"pages/home.html"},{"name":"a","path":"/products/{slug}/","template":"pages/product.html"},{"name":"b","path":"/products/{id}/","template":"pages/product.html"}]}`)
					}
				}
				return entries
			},
			wantCode: "route_conflict",
		},
		"unsafe template": {
			transform: func(entries []struct {
				Name string
				Body []byte
				Mode os.FileMode
			}) []struct {
				Name string
				Body []byte
				Mode os.FileMode
			} {
				for i := range entries {
					if entries[i].Name == "templates/pages/product.html" {
						entries[i].Body = []byte(`<h1>{{ printf "%v" .product.title }}</h1>`)
					}
				}
				return entries
			},
			wantCode: "invalid_template",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			entries := tc.transform(dynamicEntries())
			path := writeArchive(t, archiveBytes(t, entries))
			report, _, err := ValidateArchive(path, defaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, is := range report.Errors {
				if is.Code == tc.wantCode {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected %q, got %+v", tc.wantCode, report.Errors)
			}
		})
	}
}

func TestCheckTemplatePath(t *testing.T) {
	valid := []string{"pages/home.html", "pages/catalog/index.html", "partials/header.html"}
	for _, p := range valid {
		if code := checkTemplatePath(p); code != "" {
			t.Errorf("checkTemplatePath(%q) = %q, want ok", p, code)
		}
	}
	invalid := []string{"", "home.html", "pages/home.js", "layouts/evil.html", "pages/../evil.html", "pages/.hidden.html", "pages/a\\b.html", "/pages/x.html"}
	for _, p := range invalid {
		if code := checkTemplatePath(p); code == "" {
			t.Errorf("checkTemplatePath(%q) should be rejected", p)
		}
	}
}

func TestLimits(t *testing.T) {
	cases := []struct {
		name    string
		entries []struct {
			Name string
			Body []byte
			Mode os.FileMode
		}
		limits   func() Limits
		wantCode string
	}{
		{
			name: "too many files",
			entries: append(validEntries(),
				struct {
					Name string
					Body []byte
					Mode os.FileMode
				}{Name: "public/extra.txt", Body: []byte("x")}),
			limits:   func() Limits { limits := defaultLimits(); limits.MaxFiles = 2; return limits },
			wantCode: "quota_exceeded",
		},
		{
			name: "file too large",
			entries: append(validEntries(), struct {
				Name string
				Body []byte
				Mode os.FileMode
			}{Name: "public/big.txt", Body: make([]byte, 4096)}),
			limits:   func() Limits { limits := defaultLimits(); limits.MaxFileBytes = 1024; return limits },
			wantCode: "quota_exceeded",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			report, _, err := ValidateArchive(writeArchive(t, archiveBytes(t, testCase.entries)), testCase.limits())
			if err != nil {
				t.Fatal(err)
			}
			if report.Valid {
				t.Fatal("archive was accepted")
			}
			found := false
			for _, issue := range report.Errors {
				if issue.Code == testCase.wantCode {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected %q, got %+v", testCase.wantCode, report.Errors)
			}
		})
	}
}

func TestManifestSchemaMatchesGoStruct(t *testing.T) {
	// The JSON Schema ships next to the code; this test prevents drift between
	// the published contract and the strict decoder.
	path := filepath.Join("..", "..", "..", "schemas", "website-bundle", "manifest-v1.schema.json")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read manifest schema: %v", err)
	}
	for _, needle := range []string{
		`"schema_version"`, `"name"`, `"public_dir"`, `"backend"`, `"routing"`, `"site"`, `"features"`,
		`"commerce"`,
		`"additionalProperties": false`,
	} {
		if !bytes.Contains(body, []byte(needle)) {
			t.Fatalf("manifest schema is missing %s", needle)
		}
	}
}
