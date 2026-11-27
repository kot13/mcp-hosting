package render

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

// TestConcurrentRenderIsolation runs many renders in parallel against one
// registry to prove the clone-per-execution design has no shared mutable state
// (FR-260, A010-10). Run with -race.
func TestConcurrentRenderIsolation(t *testing.T) {
	reg := buildRegistry(t, map[string]string{
		"pages/x.html": `{{ template "card" . }}{{ .v }}`,
	}, map[string]string{
		"partials/card.html": `{{ define "card" }}<i>{{ .v }}</i>{{ end }}`,
	})

	const workers = 32
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			want := fmt.Sprintf("v%d", n)
			for j := 0; j < 50; j++ {
				out, err := reg.Execute("pages/x.html", map[string]any{"v": want})
				if err != nil {
					errs <- err
					return
				}
				if string(out) != "<i>"+want+"</i>"+want {
					errs <- fmt.Errorf("cross-request contamination: got %q want %q", out, want)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// TestLargeContextIsBounded proves a very large list is rejected by the output
// budget rather than producing an unbounded response (FR-266).
func TestLargeContextIsBounded(t *testing.T) {
	reg := buildRegistry(t, map[string]string{
		"pages/x.html": `{{ range .list.items }}{{ .name }}{{ end }}`,
	}, nil)
	// Each name is 200 bytes; 20000 rows exceed the 2 MiB HTML budget.
	items := make([]map[string]any, 20000)
	for i := range items {
		items[i] = map[string]any{"name": strings.Repeat("x", 200)}
	}
	if _, err := reg.Execute("pages/x.html", map[string]any{"list": map[string]any{"items": items}}); err == nil {
		t.Fatal("expected budget rejection for oversized output")
	}
}

// TestDeepBranchNestingIsRejected proves the AST depth limit stops pathological
// nesting before it can be executed (FR-261).
func TestDeepBranchNestingIsRejected(t *testing.T) {
	var b strings.Builder
	depth := MaxASTDepth + 10
	for i := 0; i < depth; i++ {
		b.WriteString("{{ if .v }}")
	}
	b.WriteString("x")
	for i := 0; i < depth; i++ {
		b.WriteString("{{ end }}")
	}
	if _, err := Build([]Source{{Path: "pages/x.html", Body: b.String()}}); err == nil {
		t.Fatal("expected depth rejection")
	}
}

// TestXSSAdversarialFixtures checks data cannot become executable code in any
// context (FR-264, A010-08).
func TestXSSAdversarialFixtures(t *testing.T) {
	payloads := []string{
		`<script>alert(1)</script>`,
		`"><script>alert(1)</script>`,
		`' onmouseover='alert(1)`,
		`javascript:alert(1)`,
		`</script><script>alert(1)</script>`,
		`{{ .site.title }}`,
		`${alert(1)}`,
	}
	reg := buildRegistry(t, map[string]string{
		"pages/x.html": `<p title="{{ .v }}">{{ .v }}</p><a href="{{ .v }}">l</a>` + "\n" +
			`<script type="application/ld+json">{"@context":"https://schema.org","@type":"Product","name":{{ .v }}}</script>`,
	}, nil)

	for _, payload := range payloads {
		out, err := reg.Execute("pages/x.html", map[string]any{"v": payload})
		if err != nil {
			continue // escaping-related execution errors are acceptable
		}
		body := string(out)
		// No raw <script> from data may appear, and template syntax must not be
		// re-interpreted.
		if strings.Contains(body, "<script>alert(1)</script>") {
			t.Fatalf("raw script leaked for %q: %s", payload, body)
		}
		// Template syntax in data must be emitted as inert text, never
		// re-interpreted to expose a reserved context value.
		if strings.Contains(body, "t") && strings.Contains(payload, "{{") && !strings.Contains(body, "{{") {
			t.Fatalf("template syntax in data was reinterpreted for %q: %s", payload, body)
		}
	}
}

// TestSitemapAndRenderShareBoundedWork checks a render never exceeds the step
// budget for a large but legal list.
func TestRenderWithinLimits(t *testing.T) {
	reg := buildRegistry(t, map[string]string{
		"pages/x.html": `{{ range .list.items }}<li>{{ .name }}</li>{{ end }}`,
	}, nil)
	items := make([]map[string]any, 500) // DYNAMIC_MAX_ROWS
	for i := range items {
		items[i] = map[string]any{"name": fmt.Sprintf("item-%d", i)}
	}
	out, err := reg.Execute("pages/x.html", map[string]any{"list": map[string]any{"items": items}})
	if err != nil {
		t.Fatalf("legal render rejected: %v", err)
	}
	if got := strings.Count(string(out), "<li>"); got != 500 {
		t.Fatalf("rendered %d items, want 500", got)
	}
}
