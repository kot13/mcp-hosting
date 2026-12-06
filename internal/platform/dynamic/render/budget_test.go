package render

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// F1a: an include argument must pass the same allowlist as any other pipeline.
func TestRejectUnsafeIncludeArgument(t *testing.T) {
	cases := map[string]string{
		"printf in include arg":  `{{ template "partials/h.html" (printf "%s" "x") }}`,
		"call in include arg":    `{{ template "partials/h.html" (call .fn) }}`,
		"html in include arg":    `{{ template "partials/h.html" (html .x) }}`,
		"print in include arg":   `{{ template "partials/h.html" (print .x) }}`,
		"disallowed in arg pipe": `{{ template "partials/h.html" .x | printf "%s" }}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Build([]Source{
				{Path: "pages/x.html", Body: body},
				{Path: "partials/h.html", Body: `{{ define "partials/h" }}<b>ok</b>{{ end }}`},
			})
			if err == nil {
				t.Fatalf("expected rejection of include argument %q", body)
			}
		})
	}
}

// F1a: legitimate include arguments keep working.
func TestAcceptSafeIncludeArgument(t *testing.T) {
	_, err := Build([]Source{
		{Path: "pages/x.html", Body: `{{ template "partials/h" .product }}{{ template "partials/h" . }}`},
		{Path: "partials/h.html", Body: `{{ define "partials/h" }}<b>{{ .title }}</b>{{ end }}`},
	})
	if err != nil {
		t.Fatalf("safe include argument rejected: %v", err)
	}
}

// A repeated include graph must be rejected promptly if its longest path
// exceeds the profile limit.
func TestValidationRejectsDeepRepeatedIncludes(t *testing.T) {
	const n = 26
	sources := []Source{{Path: "pages/p.html", Body: `{{ template "partials/p0" . }}`}}
	for i := 0; i < n; i++ {
		body := "leaf"
		if i < n-1 {
			body = fmt.Sprintf(`{{ template "partials/p%d" . }}{{ template "partials/p%d" . }}`, i+1, i+1)
		}
		sources = append(sources, Source{Path: fmt.Sprintf("partials/p%d.html", i), Body: fmt.Sprintf(`{{ define "partials/p%d" }}%s{{ end }}`, i, body)})
	}
	start := time.Now()
	if _, err := Build(sources); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("Build accepted an over-deep call graph: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("validation took %s for %d templates: include graph walk is not linear", elapsed, n)
	}
}

// F1c: the wall-clock budget is enforced on the output writer (FR-267), so a
// render that has not finished by the deadline stops at its next write.
func TestRenderStopsAtDeadline(t *testing.T) {
	reg := buildRegistry(t, map[string]string{
		"pages/p.html": `<p>{{ range .big.items }}<em>{{ .body }}</em>{{ end }}</p>`,
	}, nil)
	filler := strings.Repeat("x", 1200)
	items := make([]map[string]any, 0, 1000)
	for i := 0; i < 1000; i++ {
		items = append(items, map[string]any{"body": filler})
	}
	data := map[string]any{"big": map[string]any{"items": items}}

	// Well inside the budget: the page renders normally.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := reg.ExecuteWithFuncsContext(ctx, "pages/p.html", data, nil); err != nil {
		t.Fatalf("render within budget failed: %v", err)
	}

	// Already expired: the writer refuses the first write.
	expired, cancel2 := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel2()
	_, err := reg.ExecuteWithFuncsContext(expired, "pages/p.html", data, nil)
	if !errors.Is(err, ErrDeadlineExceeded) {
		t.Fatalf("expired deadline: want ErrDeadlineExceeded, got %v", err)
	}
}

// F1c: the deploy-time bound refuses range bodies that can emit far more than
// fits in the output budget within the render deadline.
func TestRejectUnboundedRangeBody(t *testing.T) {
	filler := TextLong(maxRangeBodyBytes + 1)
	reject := map[string]string{
		"long text per iteration": `{{ range .list.items }}` + filler + `{{ end }}`,
		"upper over record value": `{{ range .list.items }}<i>{{ upper .title }}</i>{{ end }}`,
		"literal plus record":     `{{ range .list.items }}` + TextLong(maxRangeBodyBytes) + `{{ .title }}{{ end }}`,
	}
	for name, body := range reject {
		t.Run(name, func(t *testing.T) {
			_, err := Build([]Source{{Path: "pages/x.html", Body: body}})
			if err == nil {
				t.Fatalf("expected an unbounded range body to be rejected")
			}
		})
	}
	accept := map[string]string{
		"bounded helper":   `{{ range .list.items }}<i>{{ truncate .title 80 }}</i>{{ end }}`,
		"short text":       `{{ range .list.items }}<li>{{ .title }}</li>{{ end }}`,
		"bounded upper":    `{{ range .list.items }}<i>{{ upper .title | truncate 40 }}</i>{{ end }}`,
		"upper of literal": `{{ range .list.items }}<i>{{ upper "abc" }}</i>{{ end }}`,
	}
	for name, body := range accept {
		t.Run(name, func(t *testing.T) {
			if _, err := Build([]Source{{Path: "pages/x.html", Body: body}}); err != nil {
				t.Fatalf("bounded range body rejected: %v", err)
			}
		})
	}
}

// TextLong returns a string of n ASCII bytes for template fixtures.
func TextLong(n int) string { return strings.Repeat("a", n) }

// Review P1: the step and nesting budgets must be enforced, not merely
// declared. A template that loops without emitting output consumes CPU while
// never writing, so the byte budget and the per-write deadline never fired.
func TestRenderStepBudgetIsEnforced(t *testing.T) {
	reg := buildRegistry(t, map[string]string{
		"pages/loop.html": `<!doctype html><body>{{ range .products.items }}x{{ end }}</body>`,
	}, nil)
	data := map[string]any{"products": map[string]any{"items": make([]int, 200000)}}
	_, err := reg.Execute("pages/loop.html", data)
	if err == nil {
		t.Fatal("an unbounded loop rendered without hitting the step budget")
	}
	if !errors.Is(err, ErrRenderStepsExceeded) && !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("unexpected error: %v", err)
	}
}

// A cancelled request must stop the render even without a deadline.
func TestRenderStopsOnCancellation(t *testing.T) {
	reg := buildRegistry(t, map[string]string{
		"pages/loop.html": `<!doctype html><body>{{ range .products.items }}x{{ end }}</body>`,
	}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := reg.ExecuteWithFuncsContext(ctx, "pages/loop.html", map[string]any{"products": map[string]any{"items": make([]int, 200000)}}, nil)
	if err == nil {
		t.Fatal("a cancelled request rendered to completion")
	}
}

// Review P1: a panic must never become an empty 200. The renderer recovered
// from any panic and returned the partial buffer as success, so a template that
// crashed mid-render produced a silently truncated page.
func TestRenderPanicBecomesAnError(t *testing.T) {
	reg := buildRegistry(t, map[string]string{
		"pages/p.html": `<!doctype html><body>{{ .boom }}</body>`,
	}, nil)
	// html/template turns a helper panic into an error by itself, so that path
	// is covered without us. The dangerous case is a panic from the writer or a
	// helper that escapes recovery: it must surface as an error, never as a
	// truncated document with a nil error.
	reg2, err := Build([]Source{{Path: "pages/q.html", Body: `<!doctype html><body>{{ .x }}</body>`}})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	_ = reg
	if err := executeTemplate(reg2.root, panicWriter{}, "pages/q.html", map[string]any{"x": "y"}); err == nil {
		t.Fatal("a panic inside the writer was not reported")
	} else if !errors.Is(err, ErrRenderPanicked) && !strings.Contains(err.Error(), "execute") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// panicWriter panics on the first write, simulating a failure below the template
// engine's own recovery.
type panicWriter struct{}

func (panicWriter) Write([]byte) (int, error) { panic("writer failed") }
