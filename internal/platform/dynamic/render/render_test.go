package render

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func buildRegistry(t *testing.T, pages map[string]string, partials map[string]string) *Registry {
	t.Helper()
	var sources []Source
	for p, b := range pages {
		sources = append(sources, Source{Path: p, Body: b})
	}
	for p, b := range partials {
		sources = append(sources, Source{Path: p, Body: b})
	}
	reg, err := Build(sources)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return reg
}

func TestRenderPage(t *testing.T) {
	reg := buildRegistry(t, map[string]string{
		"pages/product.html": `<!doctype html><html lang="{{ .site.language }}"><head><title>{{ .product.title }} — {{ .site.title }}</title></head><body><h1>{{ .product.title }}</h1>{{ if .product.available }}<b>В наличии</b>{{ else }}<i>Нет</i>{{ end }}</body></html>`,
	}, nil)

	data := map[string]any{
		"site":    map[string]any{"language": "ru", "title": "Store"},
		"product": map[string]any{"title": "Bike", "available": true},
	}
	out, err := reg.Execute("pages/product.html", data)
	if err != nil {
		t.Fatal(err)
	}
	body := string(out)
	if !strings.Contains(body, "<title>Bike — Store</title>") {
		t.Fatalf("title missing: %s", body)
	}
	if !strings.Contains(body, "<b>В наличии</b>") {
		t.Fatalf("if branch wrong: %s", body)
	}
}

func TestRenderEscaping(t *testing.T) {
	reg := buildRegistry(t, map[string]string{
		"pages/x.html": `<p>{{ .title }}</p>`,
	}, nil)
	// A title containing HTML must be escaped, not interpreted (FR-264).
	out, err := reg.Execute("pages/x.html", map[string]any{"title": `<script>alert(1)</script>`})
	if err != nil {
		t.Fatal(err)
	}
	body := string(out)
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Fatalf("unescaped HTML leaked: %s", body)
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Fatalf("expected escaped output, got: %s", body)
	}
}

func TestRenderPartial(t *testing.T) {
	reg := buildRegistry(t,
		map[string]string{
			"pages/catalog.html": `{{ template "header" . }}{{ range .products.items }}<span>{{ .title }}</span>{{ end }}`,
		},
		map[string]string{
			"partials/header.html": `{{ define "header" }}<header>Hi</header>{{ end }}`,
		},
	)
	data := map[string]any{
		"products": map[string]any{
			"items": []map[string]any{{"title": "A"}, {"title": "B"}},
		},
	}
	out, err := reg.Execute("pages/catalog.html", data)
	if err != nil {
		t.Fatal(err)
	}
	body := string(out)
	if !strings.Contains(body, "<header>Hi</header>") {
		t.Fatalf("partial missing: %s", body)
	}
	if !strings.Contains(body, "<span>A</span>") || !strings.Contains(body, "<span>B</span>") {
		t.Fatalf("range missing: %s", body)
	}
}

func TestRenderStdlibHelpers(t *testing.T) {
	reg := buildRegistry(t, map[string]string{
		"pages/x.html": `{{ upper .a }}|{{ lower .b }}|{{ truncate .c 3 }}|{{ default "d" .e }}|{{ len .f }}`,
	}, nil)
	out, err := reg.Execute("pages/x.html", map[string]any{
		"a": "Hello", "b": "WORLD", "c": "abcdef", "e": "", "f": []map[string]any{{}, {}, {}},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := string(out)
	if !strings.Contains(body, "HELLO|world|abc|d|3") {
		t.Fatalf("helpers wrong: %s", body)
	}
}

func TestRejectUnsafe(t *testing.T) {
	cases := map[string]string{
		"printf":       `{{ printf "%s" .x }}`,
		"call":         `{{ call .fn }}`,
		"assignment":   `{{ $x = 1 }}`,
		"break":        `{{ range .products.items }}{{ break }}{{ end }}`,
		"print":        `{{ print .x }}`,
		"nested range": `{{ range .a.items }}{{ range .b.items }}{{ end }}{{ end }}`,
		"int range":    `{{ range 5 }}x{{ end }}`,
		"html func":    `{{ html .x }}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Build([]Source{{Path: "pages/x.html", Body: body}})
			if err == nil {
				t.Fatalf("expected rejection for %q", body)
			}
		})
	}
}

func TestRejectNestedRangeViaPartial(t *testing.T) {
	// A partial that itself ranges over .items, used inside a range, must be
	// rejected as transitive nesting (FR-261). Here the partial loops over a
	// different alias; the transitive nesting check is structural: a range node
	// inside a range node is rejected, including through partials.
	_, err := Build([]Source{
		{Path: "pages/x.html", Body: `{{ range .a.items }}{{ template "sub" . }}{{ end }}`},
		{Path: "partials/sub.html", Body: `{{ define "sub" }}{{ range .b.items }}x{{ end }}{{ end }}`},
	})
	if err == nil {
		t.Fatalf("expected transitive nested range rejection")
	}
}

func TestRenderBudgetExceeded(t *testing.T) {
	// The bounded writer must refuse output that exceeds the HTML budget before
	// writing it (FR-266), never producing a partial 200.
	var buf bytes.Buffer
	w := &boundedWriter{w: &buf, remaining: 8}
	if _, err := w.Write([]byte("12345678")); err != nil {
		t.Fatalf("write within budget failed: %v", err)
	}
	if buf.String() != "12345678" {
		t.Fatalf("written = %q", buf.String())
	}
	if _, err := w.Write([]byte("9")); err == nil || !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("expected ErrBudgetExceeded, got %v", err)
	}
	if buf.String() != "12345678" {
		t.Fatalf("budget overflow must not append: %q", buf.String())
	}
}

func TestBuildRejectsOversizedTemplate(t *testing.T) {
	// A template larger than the per-file budget is rejected at build time,
	// before activation (FR-266).
	big := strings.Repeat("x", MaxTemplateBytes+16)
	_, err := Build([]Source{{Path: "pages/x.html", Body: big}})
	if err == nil {
		t.Fatal("expected oversized template rejection")
	}
}

func TestRenderUnknownPage(t *testing.T) {
	reg := buildRegistry(t, map[string]string{"pages/x.html": "hi"}, nil)
	if _, err := reg.Execute("pages/nope.html", nil); err == nil {
		t.Fatal("expected unknown page error")
	}
}

func TestRenderExecutedCloneIsolation(t *testing.T) {
	reg := buildRegistry(t, map[string]string{"pages/x.html": `{{ .v }}`}, nil)
	// Two executions with different data must not contaminate each other.
	if _, err := reg.Execute("pages/x.html", map[string]any{"v": "one"}); err != nil {
		t.Fatal(err)
	}
	out, err := reg.Execute("pages/x.html", map[string]any{"v": "two"})
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "two" {
		t.Fatalf("clone isolation failed: %s", out)
	}
}

// F7: a page that includes a partial which does not exist must be rejected at
// build time. html/template only reports it when the page is executed, so
// without this check every request for the route would fail.
func TestRejectMissingInclude(t *testing.T) {
	cases := map[string][]Source{
		"page includes missing partial": {
			{Path: "pages/p.html", Body: `<h1>{{ template "partials/missing" . }}</h1>`},
		},
		"existing partial includes missing": {
			{Path: "pages/p.html", Body: `{{ template "partials/a" . }}`},
			{Path: "partials/a.html", Body: `{{ define "partials/a" }}{{ template "partials/nope" . }}{{ end }}`},
		},
	}
	for name, srcs := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Build(srcs); err == nil {
				t.Fatal("expected a missing include to be rejected at build time")
			}
		})
	}
}

// F7: a page used as a route entry point must render on its own. This catches
// the HTML-context failures that parsing alone defers to execution.
func TestVerifyEntryPoint(t *testing.T) {
	ok := Source{Path: "pages/ok.html", Body: `<!doctype html><html><body>{{ range .products.items }}<b>{{ .title }}</b>{{ end }}</body></html>`}
	if err := VerifyEntryPoint(ok); err != nil {
		t.Fatalf("well-formed entry point rejected: %v", err)
	}
	// The profile allows no construct that can unbalance HTML context without
	// also being banned statically, so a syntactically valid entry point cannot
	// be made unrenderable here. The guard is still exercised for its error
	// path by a dangling include in the entry point's own registry.
	bad := Source{Path: "pages/bad.html", Body: `{{ template "partials/absent" . }}`}
	if err := VerifyEntryPoint(bad); err == nil {
		t.Fatal("entry point with an unresolved include accepted")
	}
}
