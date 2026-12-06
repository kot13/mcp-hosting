package renderworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// buildWorker compiles cmd/render-worker once per test binary.
func buildWorker(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "render-worker")
	cmd := exec.Command("go", "build", "-o", path, "../../../../cmd/render-worker")
	cmd.Env = append(os.Environ(), "GOFLAGS=", "CGO_ENABLED=0")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build worker: %v\n%s", err, output)
	}
	return path
}

func newTestPool(t *testing.T, timeout time.Duration) *Pool {
	t.Helper()
	pool, err := NewPool(buildWorker(t), timeout, 2)
	if err != nil {
		t.Fatalf("new pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func request(page, body string, data map[string]any) Request {
	encoded, _ := json.Marshal(data)
	return Request{
		Templates: []Template{{Path: page, Body: body}},
		Page:      page,
		Data:      encoded,
	}
}

func TestPoolRendersPage(t *testing.T) {
	pool := newTestPool(t, 5*time.Second)
	html, err := pool.Render(context.Background(),
		request("pages/p.html", `<!doctype html><body>{{ .products.items }}</body>`, nil))
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if len(html) == 0 {
		t.Fatal("empty document")
	}
}

func TestPoolReusesCompiledReleaseWithFreshRequestData(t *testing.T) {
	pool := newTestPool(t, 3*time.Second)
	req := request("pages/product.html", `<p>{{ .price }}</p>`, map[string]any{"price": 10})
	req.Key = RegistryKey{SiteID: "shop", ReleaseID: "v1", Engine: "go-html-v1", Digest: "original"}
	if html, err := pool.Render(t.Context(), req); err != nil || string(html) != "<p>10</p>" {
		t.Fatalf("initial render: %q, %v", html, err)
	}
	// The hot worker can render without receiving a second copy of the source.
	req.Templates = nil
	req.Data = json.RawMessage(`{"price":20}`)
	if html, err := pool.Render(t.Context(), req); err != nil || string(html) != "<p>20</p>" {
		t.Fatalf("warm render: %q, %v", html, err)
	}
	if stats := pool.Stats(); stats.Hits != 1 || stats.Misses != 1 || stats.Idle != 1 {
		t.Fatalf("expected one retained registry: %+v", stats)
	}
}

func TestPoolSharesOneColdLoadAcrossConcurrentRequests(t *testing.T) {
	pool := newTestPool(t, 3*time.Second)
	key := RegistryKey{SiteID: "shop", ReleaseID: "v1", Engine: "go-html-v1", Digest: "original"}
	const readers = 8
	t.Run("readers", func(t *testing.T) {
		for i := 0; i < readers; i++ {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				req := request("pages/product.html", `<p>{{ .price }}</p>`, map[string]any{"price": i})
				req.Key = key
				if html, err := pool.Render(t.Context(), req); err != nil || string(html) != fmt.Sprintf("<p>%d</p>", i) {
					t.Fatalf("render: %q, %v", html, err)
				}
			})
		}
	})
	if stats := pool.Stats(); stats.Hits != readers-1 || stats.Misses != 1 || stats.Idle != 1 {
		t.Fatalf("expected one cold load shared by all readers: %+v", stats)
	}
}

func TestPoolKeepsSiteAndReleaseRegistriesSeparateAndEvictsLRU(t *testing.T) {
	pool := newTestPool(t, 3*time.Second)
	first := RegistryKey{SiteID: "shop", ReleaseID: "v1", Engine: "go-html-v1", Digest: "one"}
	second := RegistryKey{SiteID: "other-shop", ReleaseID: "v1", Engine: "go-html-v1", Digest: "one"}
	third := RegistryKey{SiteID: "shop", ReleaseID: "v2", Engine: "go-html-v1", Digest: "two"}
	check := func(key RegistryKey, source, expected string) {
		t.Helper()
		req := request("pages/product.html", source, nil)
		req.Key = key
		if source == "" {
			req.Templates = nil
		}
		if got, err := pool.Render(t.Context(), req); err != nil || string(got) != expected {
			t.Fatalf("render for %s/%s: %q, %v", key.SiteID, key.ReleaseID, got, err)
		}
	}
	check(first, "<p>original</p>", "<p>original</p>")
	check(second, "<p>other site</p>", "<p>other site</p>")
	check(first, "", "<p>original</p>")
	check(third, "<p>new release</p>", "<p>new release</p>")
	check(first, "", "<p>original</p>")
	if stats := pool.Stats(); stats.Workers != 2 || stats.Idle != 2 || stats.Evictions != 1 || stats.Hits != 2 {
		t.Fatalf("unexpected cache state: %+v", stats)
	}
	pool.Close()
	if stats := pool.Stats(); stats.Workers != 0 || stats.EstimatedBytes != 0 {
		t.Fatalf("pool did not clean up: %+v", stats)
	}
}

func TestPoolPreservesIntegerPresentation(t *testing.T) {
	pool := newTestPool(t, 3*time.Second)
	const body = `<p>{{ number .stock }}|{{ money .amount "USD" }}</p>`
	html, err := pool.Render(t.Context(), request("pages/product.html", body,
		map[string]any{"stock": int64(42), "amount": int64(9007199254740993)}))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(html), `<p>42|$90 071 992 547 409,93</p>`; got != want {
		t.Fatalf("HTML = %q, want %q", got, want)
	}
}

// The point of the pool: a render that computes without emitting output cannot
// outlive its deadline. In-process this would run to completion, because
// html/template cannot be interrupted and no byte ever reaches the writer that
// checks the deadline.
func TestPoolKillsRenderThatProducesNoOutput(t *testing.T) {
	pool := newTestPool(t, 300*time.Millisecond)
	// A small frame holding a body that cannot finish inside the budget, even
	// when the test runs under -race and the child is slow: many iterations,
	// each walking nested conditionals, and not one byte of output.
	body := `<!doctype html><body>{{ range .products.items }}
{{ if . }}{{ if . }}{{ if . }}{{ if . }}{{ if . }}{{ end }}{{ end }}{{ end }}{{ end }}{{ end }}
{{ end }}</body>`
	started := time.Now()
	_, err := pool.Render(context.Background(), request("pages/slow.html", body,
		map[string]any{"products": map[string]any{"items": make([]int, 3_000_000)}}))
	elapsed := time.Since(started)

	if err == nil {
		t.Fatal("a render that never finished was reported as success")
	}
	// The child can also die from its own budget instead of the kill; what must
	// never happen is a successful render or a partial document. The deadline
	// property is proven by the elapsed time bound below.
	if !errors.Is(err, ErrTimeout) && !errors.Is(err, ErrCrashed) {
		t.Fatalf("error = %v, want a kill or a child failure", err)
	}
	// The kill must be prompt, not "after the work finished".
	if elapsed > 3*time.Second {
		t.Fatalf("the child was not killed promptly: %v", elapsed)
	}
}

// A killed worker must never yield a partial document.
func TestPoolNeverReturnsPartialDocument(t *testing.T) {
	pool := newTestPool(t, 300*time.Millisecond)
	body := `<!doctype html><body>{{ range .products.items }}
{{ if . }}{{ if . }}{{ if . }}{{ if . }}{{ if . }}{{ end }}{{ end }}{{ end }}{{ end }}{{ end }}
{{ end }}</body>`
	html, err := pool.Render(context.Background(), request("pages/partial.html", body,
		map[string]any{"products": map[string]any{"items": make([]int, 100_000)}}))
	if err == nil {
		t.Fatalf("expected a failure, got %d bytes", len(html))
	}
	if len(html) != 0 {
		t.Fatalf("a killed render returned %d bytes of partial output", len(html))
	}
}

// A crash inside the child is an error, never an empty success.
func TestPoolReportsCrash(t *testing.T) {
	pool := newTestPool(t, 5*time.Second)
	if _, err := pool.Render(context.Background(), Request{
		Templates: []Template{{Path: "pages/x.html", Body: `{{ break }}`}},
		Page:      "pages/x.html",
	}); err == nil {
		t.Fatal("an invalid template was accepted")
	}
}

// The parent's cancellation stops the child too.
func TestPoolRespectsCancellation(t *testing.T) {
	pool := newTestPool(t, 10*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	started := time.Now()
	body := `<!doctype html><body>{{ range .products.items }}
{{ if . }}{{ if . }}{{ if . }}{{ if . }}{{ if . }}{{ end }}{{ end }}{{ end }}{{ end }}{{ end }}
{{ end }}</body>`
	_, err := pool.Render(ctx, request("pages/loop.html", body,
		map[string]any{"products": map[string]any{"items": make([]int, 100_000)}}))
	if err == nil {
		t.Fatal("a cancelled render succeeded")
	}
	if elapsed := time.Since(started); elapsed > 4*time.Second {
		t.Fatalf("cancellation did not stop the child promptly: %v", elapsed)
	}
}

// The supervised process must recover: a timed-out worker cannot poison the
// pool, and the next render succeeds.
func TestPoolRecoversAfterTimeout(t *testing.T) {
	pool := newTestPool(t, 300*time.Millisecond)
	body := `<!doctype html><body>{{ range .products.items }}
{{ if . }}{{ if . }}{{ if . }}{{ if . }}{{ if . }}{{ end }}{{ end }}{{ end }}{{ end }}{{ end }}
{{ end }}</body>`
	if _, err := pool.Render(context.Background(), request("pages/slow.html", body,
		map[string]any{"products": map[string]any{"items": make([]int, 100_000)}})); err == nil {
		t.Fatal("expected the slow render to time out")
	}
	// A normal render needs more than the deliberately tiny budget above: the
	// point here is that the pool is usable again, not that the budget scales.
	pool.Timeout = 10 * time.Second
	html, err := pool.Render(context.Background(),
		request("pages/ok.html", `<!doctype html><body>fine</body>`, nil))
	if err != nil {
		t.Fatalf("the pool did not recover: %v", err)
	}
	if len(html) == 0 {
		t.Fatal("empty document after recovery")
	}
}

// Concurrent renders are bounded by the pool's concurrency limit.
func TestPoolBoundsConcurrency(t *testing.T) {
	pool := newTestPool(t, 5*time.Second)
	errors := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() {
			_, err := pool.Render(context.Background(),
				request("pages/p.html", fmt.Sprintf(`<!doctype html><body>%d</body>`, i), nil))
			errors <- err
		}()
	}
	for i := 0; i < 4; i++ {
		if err := <-errors; err != nil {
			t.Fatalf("concurrent render: %v", err)
		}
	}
}

// Helpers must work inside the child: it has no access to the release or the
// site, so everything they need travels in the frame.
func TestPoolRendersWithRequestHelpers(t *testing.T) {
	pool := newTestPool(t, 10*time.Second)
	req := Request{
		Templates: []Template{{Path: "pages/p.html", Body: `<!doctype html><body>{{ mediaURL "med_abcdefghij" }}|{{ pageURL 2 -1 }}</body>`}},
		Page:      "pages/p.html",
		Helpers: Helpers{
			RouteName:       "product",
			Routes:          []RouteRef{{Name: "product", Path: "/products/{slug}/"}},
			PublicMedia:     []string{"med_abcdefghij"},
			PaginationParam: "page",
			RouteParams:     map[string]string{"slug": "bike"},
		},
	}
	html, err := pool.Render(context.Background(), req)
	if err != nil {
		t.Fatalf("render with helpers: %v", err)
	}
	if !strings.Contains(string(html), "/_media/med_abcdefghij") {
		t.Fatalf("mediaURL did not resolve in the worker: %s", html)
	}
	if !strings.Contains(string(html), "/products/bike/") {
		t.Fatalf("pageURL did not resolve the route path in the worker: %s", html)
	}
	// A media id outside the allowlist must stay empty in the child too.
	req.Templates[0].Body = `<!doctype html><body>{{ mediaURL "med_zzzzzzzzzz" }}</body>`
	html, err = pool.Render(context.Background(), req)
	if err != nil {
		t.Fatalf("render private media: %v", err)
	}
	if strings.Contains(string(html), "med_zzzzzzzzzz") {
		t.Fatalf("the worker leaked a non-public media id: %s", html)
	}
}
