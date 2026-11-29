package routes

import (
	"testing"

	"mcp-hosting/internal/platform/schemacontract"
)

// FuzzParseRoutes ensures the strict routes parser and its semantic validator
// never panic on hostile input (FR-249, A010-05).
func FuzzParseRoutes(f *testing.F) {
	f.Add([]byte(`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/","template":"pages/x.html"}]}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"schema_version":1,"template_engine":"go-html-v1","routes":[]}`))
	f.Add([]byte(`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/a/{s}/{s}/","template":"pages/x.html","queries":{"q":{"collection":"c","mode":"one","fields":["id"],"filter":{"id":{"from":"queries.q.id"}}}}}]}`))
	f.Add([]byte(`{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/x/","template":"pages/x.html","sitemap":{"query":"q","params":{"a":"b"}}}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		doc, issues := Parse(data, 1<<20)
		for _, issue := range issues {
			if issue.Severity != "error" && issue.Severity != "warning" {
				t.Fatalf("unexpected severity %q", issue.Severity)
			}
			if issue.Code == "" {
				t.Fatal("issue without a code")
			}
		}
		// A successfully parsed document must also survive schema checking.
		if len(issues) == 0 {
			schema, problems := schemacontract.Parse([]byte(`{"schema_version":1,"collections":[]}`))
			if len(problems) == 0 {
				_ = CheckAgainstSchema(doc, schema)
			}
		}
	})
}

// FuzzSplitPath ensures path decomposition never panics and never accepts a
// non-canonical path.
func FuzzSplitPath(f *testing.F) {
	for _, seed := range []string{"/", "/x/", "/{a}/", "/a/{b}/c/", "/a", "//", "/a//", "/{a}/{a}/", "/%2e/", "/a b/"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		segments, ok := SplitPath(raw)
		if !ok {
			return
		}
		// A canonical root path has no segments; any other accepted path must
		// start and end with a slash.
		if len(segments) > 0 && (raw[0] != '/' || raw[len(raw)-1] != '/') {
			t.Fatalf("accepted non-canonical path %q", raw)
		}
	})
}

// FuzzValidSlugValue ensures the slug validator accepts only the documented
// character set and length.
func FuzzValidSlugValue(f *testing.F) {
	for _, seed := range []string{"a", "abc-DEF_123", "", ".", "..", "a/b", "a.b", "a%2Fb", "a b"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, v string) {
		got := ValidSlugValue(v)
		// Independent re-implementation of the contract.
		want := len(v) >= 1 && len(v) <= 128
		for i := 0; i < len(v) && want; i++ {
			c := v[i]
			ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
				(c >= '0' && c <= '9') || c == '_' || c == '-'
			if !ok {
				want = false
			}
		}
		if got != want {
			t.Fatalf("ValidSlugValue(%q) = %v, want %v", v, got, want)
		}
	})
}
