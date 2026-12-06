//go:build load

package tests

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/capabilities"
	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/platform/content"
	"mcp-hosting/internal/platform/dynamic/renderworker"
)

// TestLoadDynamicPages runs the A010-17 reference workload: N products and M
// categories per site, page_size=24, mixed GET/HEAD on catalog/product/category
// pages plus concurrent writes, two tenants and one attacker tenant sending
// heavy or invalid requests. LOAD_DYN_REFERENCE=1 enforces the ADR-0033 targets.
//
//	LOAD_DYN_PRODUCTS=10000 LOAD_DYN_CATEGORIES=100 LOAD_DYN_CONCURRENCY=16 \
//	LOAD_DYN_SECONDS=10 go test -tags load ./tests -run TestLoadDynamicPages -v
//
// The reference catalogue exceeds the default 10000-URL sitemap limit, so the
// scenario sets DYNAMIC_SITEMAP_MAX_URLS to 20000 (override: LOAD_DYN_SITEMAP_URLS).
func TestLoadDynamicPages(t *testing.T) {
	// Dynamic pages are held by default; the load scenario opts in explicitly,
	// like the functional dynamic tests (review P2).
	enableDynamicPages(t)
	products := envInt("LOAD_DYN_PRODUCTS", 10000)
	categories := envInt("LOAD_DYN_CATEGORIES", 100)
	concurrency := envInt("LOAD_DYN_CONCURRENCY", 16)
	seconds := envInt("LOAD_DYN_SECONDS", 10)
	warmupSeconds := envInt("LOAD_DYN_WARMUP", 3)

	// A010-17 requires the merged sitemap to hold the reference catalogue
	// (10000 products + 100 categories), which exceeds the 10000 default: the
	// scenario configures the limit the way an operator would.
	options := app.Options{Logger: slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))}
	if executable := os.Getenv("LOAD_DYN_SERVER_BINARY"); executable != "" {
		pool, err := renderworker.NewPool(executable, config.Default().DynamicRequestTimeout, config.Default().RenderWorkers)
		if err != nil {
			t.Fatal(err)
		}
		if err := pool.Probe(t.Context()); err != nil {
			t.Fatalf("isolated renderer probe: %v", err)
		}
		options.RenderPool = pool
	}
	if os.Getenv("LOAD_DYN_REFERENCE") == "1" && options.RenderPool == nil {
		t.Fatal("reference workload needs LOAD_DYN_SERVER_BINARY")
	}
	h := newHarnessWithOptions(t, options, func(c *config.Config) {
		c.DynamicSitemapMaxURLs = envInt("LOAD_DYN_SITEMAP_URLS", 20000)
	})
	admin := h.bootstrapAdmin()

	// Two tenants with the same dynamic bundle plus one attacking tenant.
	tenantA := h.newSite(admin, "Dyn A", "dyn-a")
	tenantB := h.newSite(admin, "Dyn B", "dyn-b")
	attacker := h.newSite(admin, "Dyn Attacker", "dyn-attacker")

	seedStart := time.Now()
	for _, siteID := range []string{tenantA, tenantB, attacker} {
		depID := h.prepareAndUpload(admin, siteID, dynamicLoadBundle(t))
		validated := h.validateDeployment(admin, siteID, depID)
		if validated.Status != http.StatusOK || !strings.Contains(string(validated.Body), `"valid":true`) {
			t.Fatalf("validate: %s\nlogs:\n%s", validated, h.logBuf.String())
		}

		if resp := h.publishDeployment(admin, siteID, depID, ""); resp.Status != http.StatusOK {
			t.Fatalf("publish: %s (dynamic available: %v)", resp, capabilities.DynamicPagesAvailable())
		}
	}
	seed := time.Since(seedStart)

	// The exact URL set the merged document must contain (A010-17): every
	// published product and category route, plus the static pages the bundle
	// ships. Computed from the dataset, not read back from the server.
	expectedByHost := map[string]map[string]struct{}{
		"dyn-a.localhost": expectedSitemapURLs(h, "dyn-a.localhost", products, categories),
		"dyn-b.localhost": expectedSitemapURLs(h, "dyn-b.localhost", products, categories),
	}

	dataStart := time.Now()
	for _, siteID := range []string{tenantA, tenantB, attacker} {
		seedDynamicData(t, h, siteID, products, categories)
	}
	seed += time.Since(dataStart)

	// Verify a deterministic update while holding the same active release.
	active := h.activeDeployment(admin, tenantA)
	update := []content.UpsertRecord{{ID: "p-0000", Fields: map[string]json.RawMessage{
		"price_minor": json.RawMessage("12345"),
	}}}
	if _, err := h.app.Content.UpsertRecords(t.Context(), tenantA, "products", update, true); err != nil {
		t.Fatal(err)
	}
	baselineResources := sampleDynamicResources()
	cold := probeDynamicPages(t, h, expectedByHost)
	if page := h.publicGet("dyn-a", "/products/p-0000/"); page.Status != http.StatusOK ||
		!strings.Contains(string(page.Body), "₽123,45") || h.activeDeployment(admin, tenantA) != active {
		t.Fatal("updated price is not visible on the same release")
	}
	cached := map[string]any{}
	if options.RenderPool != nil {
		cached["after_cold_samples"] = options.RenderPool.Stats()
	}

	client := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        concurrency * 2,
			MaxIdleConnsPerHost: concurrency * 2,
			IdleConnTimeout:     30 * time.Second,
		},
	}

	var requests, failures, transportFailures, status5xx, status429 atomic.Int64
	var sitemapHits, sitemapDocuments, sitemapFailures, sitemapInvalid atomic.Int64
	var writes, writeFailures atomic.Int64
	var measuring atomic.Bool
	var sitemapMu sync.Mutex
	var sitemapFirstErr string
	var statusMu sync.Mutex
	statusCodes := map[int]int{}
	var latencyMu sync.Mutex
	latencies := make([]time.Duration, 0, 100000)
	var htmlLatencies []time.Duration
	stop := make(chan struct{})
	var wait sync.WaitGroup

	// Readers hit catalog/product/category on both healthy tenants.
	reader := func(id int) {
		defer wait.Done()
		rnd := uint64(id*2654435761 + 1)
		for {
			select {
			case <-stop:
				return
			default:
			}
			rnd = rnd*6364136223846793005 + 1442695040888963407
			slug := "dyn-a"
			if rnd%2 == 0 {
				slug = "dyn-b"
			}
			var path string
			switch b := (rnd >> 13) % 100; {
			case b < 40:
				path = fmt.Sprintf("/catalog/?page=%d", 1+rnd%5)
			case b < 75:
				path = fmt.Sprintf("/products/p-%04d/", rnd%uint64(productsOr(products)))
			case b < 93:
				path = fmt.Sprintf("/categories/c-%03d/", rnd%uint64(categories))
			case b < 97:
				// The merged sitemap enumerates every product and category, so
				// it is the heaviest dynamic endpoint (A010-17).
				path = "/sitemap.xml"
			default:
				path = "/"
			}
			method := http.MethodGet
			if (rnd>>30)%4 == 0 {
				method = http.MethodHead
			}
			req, err := http.NewRequest(method, h.server.URL+path, nil)
			if err != nil {
				failures.Add(1)
				continue
			}
			req.Host = slug + ".localhost"
			measured := measuring.Load()
			started := time.Now()
			resp, err := client.Do(req)
			var sitemapBody []byte
			sitemapDocument := false
			if err == nil {
				sitemapDocument = measured && path == "/sitemap.xml" && resp.StatusCode == http.StatusOK && method == http.MethodGet
				if sitemapDocument {
					sitemapBody, err = io.ReadAll(io.LimitReader(resp.Body, 64<<20))
				} else {
					_, err = io.Copy(io.Discard, resp.Body)
				}
				_ = resp.Body.Close()
			}
			elapsed := time.Since(started)
			if !measured {
				continue
			}
			requests.Add(1)
			if err != nil {
				transportFailures.Add(1)
				continue
			}
			statusMu.Lock()
			statusCodes[resp.StatusCode]++
			statusMu.Unlock()
			switch {
			case resp.StatusCode == http.StatusTooManyRequests:
				status429.Add(1)
			case resp.StatusCode >= 500:
				status5xx.Add(1)
			case resp.StatusCode >= 400:
				failures.Add(1)
			}
			if path == "/sitemap.xml" {
				if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusTooManyRequests {
					// A sitemap that answers 503 under load is the failure mode
					// this scenario exists to catch.
					sitemapFailures.Add(1)
				} else if resp.StatusCode == http.StatusOK {
					sitemapHits.Add(1)
					if sitemapDocument {
						sitemapDocuments.Add(1)
						if err := validateSitemapDocument(sitemapBody, expectedByHost[slug+".localhost"]); err != nil {
							sitemapInvalid.Add(1)
							sitemapMu.Lock()
							if sitemapFirstErr == "" {
								sitemapFirstErr = err.Error()
							}
							sitemapMu.Unlock()
						}
					}
				}
			}
			latencyMu.Lock()
			latencies = append(latencies, elapsed)
			if resp.StatusCode == http.StatusOK && path != "/sitemap.xml" {
				htmlLatencies = append(htmlLatencies, elapsed)
			}
			latencyMu.Unlock()
		}
	}

	// The attacker sends heavy/invalid dynamic requests.
	attackerWorker := func(id int) {
		defer wait.Done()
		rnd := uint64(id*40503 + 7)
		for {
			select {
			case <-stop:
				return
			default:
			}
			rnd = rnd*6364136223846793005 + 1442695040888963407
			var path string
			switch b := rnd % 6; b {
			case 0:
				path = "/catalog/?page=" + fmt.Sprint(1<<62) // overflow page
			case 1:
				path = "/products/not.a.slug/" // non-slug param
			case 2:
				path = "/catalog/?page=1&page=2&utm=a&b=c&d=e" // repeated + unknown
			case 3:
				path = "/categories/%00/" // NUL in path
			case 4:
				path = "/products/" + strings.Repeat("x", 300) + "/" // very long segment
			default:
				path = "/catalog/?page=-5" // invalid integer
			}
			req, err := http.NewRequest(http.MethodGet, h.server.URL+path, nil)
			if err != nil {
				continue
			}
			req.Host = "dyn-attacker.localhost"
			measured := measuring.Load()
			started := time.Now()
			resp, err := client.Do(req)
			if err == nil {
				_, err = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			elapsed := time.Since(started)
			if !measured {
				continue
			}
			requests.Add(1)
			if err != nil {
				transportFailures.Add(1)
				continue
			}
			statusMu.Lock()
			statusCodes[resp.StatusCode]++
			statusMu.Unlock()
			// 4xx is expected from the negative cases.
			if resp.StatusCode == http.StatusTooManyRequests {
				status429.Add(1)
			} else if resp.StatusCode >= 500 {
				status5xx.Add(1)
			}
			latencyMu.Lock()
			latencies = append(latencies, elapsed)
			latencyMu.Unlock()
		}
	}

	// A writer keeps mutating data under load.
	writer := func() {
		defer wait.Done()
		rnd := uint64(99)
		for {
			select {
			case <-stop:
				return
			default:
			}
			rnd = rnd*6364136223846793005 + 1442695040888963407
			id := fmt.Sprintf("p-%04d", rnd%uint64(products))
			price := int64(1000 + rnd%5000)
			records := []content.UpsertRecord{{ID: id, Fields: map[string]json.RawMessage{
				"price_minor": json.RawMessage(fmt.Sprint(price)),
			}}}
			measured := measuring.Load()
			_, err := h.app.Content.UpsertRecords(context.Background(), tenantA, "products", records, true)
			if measured {
				if err == nil {
					writes.Add(1)
				} else {
					writeFailures.Add(1)
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	peakSamples := make(chan dynamicResourceSample, 1)
	resourceStop := make(chan struct{})
	go func() {
		peak := sampleDynamicResources()
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-resourceStop:
				peakSamples <- peak
				return
			case <-ticker.C:
				current := sampleDynamicResources()
				peak.RSSKiB = max(peak.RSSKiB, current.RSSKiB)
				peak.FDs = max(peak.FDs, current.FDs)
				peak.Workers = max(peak.Workers, current.Workers)
			}
		}
	}()
	cpuBefore := dynamicCPUSeconds()
	for id := 0; id < concurrency; id++ {
		wait.Add(1)
		go reader(id)
	}
	for id := 0; id < 2; id++ {
		wait.Add(1)
		go attackerWorker(id)
	}
	wait.Add(1)
	go writer()

	time.Sleep(time.Duration(warmupSeconds) * time.Second)
	measuredStart := time.Now()
	measuring.Store(true)
	time.Sleep(time.Duration(seconds) * time.Second)
	close(stop)
	wait.Wait()
	duration := time.Since(measuredStart)

	close(resourceStop)
	peakResources := <-peakSamples
	recovery := probeDynamicPages(t, h, expectedByHost)
	if options.RenderPool != nil {
		cached["after_recovery"] = options.RenderPool.Stats()
		options.RenderPool.Close()
		cached["after_close"] = options.RenderPool.Stats()
	}
	cpuSeconds := dynamicCPUSeconds() - cpuBefore
	afterResources := sampleDynamicResources()

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	sort.Slice(htmlLatencies, func(i, j int) bool { return htmlLatencies[i] < htmlLatencies[j] })
	htmlLatency := dynamicPercentiles(htmlLatencies)
	htmlRPS := float64(len(htmlLatencies)) / duration.Seconds()
	dbStats := h.app.SiteDB.Stats()
	result := map[string]any{
		"dataset": map[string]any{
			"products": products, "categories": categories,
			"page_size": 24, "seed_seconds": seed.Seconds(),
			"tenants": 3, "attackers": 1,
		},
		"workload": map[string]any{
			"concurrency": concurrency, "attackers": 2, "writers": 1,
			"duration_seconds": int(duration.Seconds()), "warmup_seconds": warmupSeconds,
			"mix": "40% catalog(page), 35% product, 18% category, 4% sitemap, 3% home; 25% HEAD; plus attacker + writer",
		},
		"results": map[string]any{
			"requests": requests.Load(), "rps": float64(requests.Load()) / duration.Seconds(),
			"failures_client_4xx": failures.Load(), "transport_failures": transportFailures.Load(),
			"http_429": status429.Load(), "http_5xx": status5xx.Load(),
			"all_latency_ms":             dynamicPercentiles(latencies),
			"successful_html_latency_ms": htmlLatency,
			"successful_html":            len(htmlLatencies),
			"successful_html_rps":        float64(len(htmlLatencies)) / duration.Seconds(),
			"sitemap_ok":                 sitemapHits.Load(), "sitemap_failed": sitemapFailures.Load(),
			"sitemap_documents": sitemapDocuments.Load(), "sitemap_urls_per_tenant": len(expectedByHost["dyn-a.localhost"]),
			"sitemap_invalid": sitemapInvalid.Load(), "sitemap_first_error": sitemapFirstErr,
			"successful_writes": writes.Load(), "failed_writes": writeFailures.Load(),
		},
		"status_codes": statusCodesSnapshot(&statusMu, statusCodes),
		"sqlite": map[string]any{
			"open": dbStats.Open, "max_open": dbStats.MaxOpen,
			"evicted": dbStats.Evicted, "busy": dbStats.Busy,
		},
		"environment": map[string]any{
			"cpus": runtime.NumCPU(), "go": runtime.Version(), "arch": runtime.GOARCH,
			"isolated_renderer": options.RenderPool != nil,
			"data_max_limit":    h.cfg.DataMaxLimit, "data_max_offset": h.cfg.DataMaxOffset,
			"sitemap_max_urls": h.cfg.DynamicSitemapMaxURLs, "per_site_concurrency": h.cfg.DynamicMaxConcurrentPerSite,
			"global_concurrency": h.cfg.RenderWorkers, "timeout": h.cfg.DynamicRequestTimeout.String(),
		},
		"cold_samples_ms": cold, "recovery_samples_ms": recovery, "compiled_cache": cached,
		"resources": map[string]any{"before": baselineResources, "peak": peakResources, "after_close": afterResources, "cpu_seconds": cpuSeconds},
	}
	encoded, _ := json.MarshalIndent(result, "", "  ")
	t.Logf("DYN_BENCH_RESULT %s", encoded)
	if path := os.Getenv("LOAD_REPORT"); path != "" {
		if err := os.WriteFile(path, append(encoded, '\n'), 0o600); err != nil {
			t.Fatalf("write workload report: %v", err)
		}
	}
	if sitemapDocuments.Load() == 0 {
		t.Fatal("no sitemap GET document completed under load")
	}
	if sitemapInvalid.Load() > 0 {
		t.Fatalf("the merged sitemap was malformed %d times, first: %s", sitemapInvalid.Load(), sitemapFirstErr)
	}
	if sitemapFailures.Load() > 0 {
		t.Fatalf("the merged sitemap failed %d times under load (A010-17)", sitemapFailures.Load())
	}
	if status5xx.Load() > 0 {
		t.Logf("SERVER LOGS:\n%s", h.logBuf.String())
		t.Fatalf("dynamic workload produced %d 5xx responses", status5xx.Load())
	}
	if os.Getenv("LOAD_DYN_REFERENCE") == "1" {
		if transportFailures.Load() != 0 || failures.Load() != 0 || writes.Load() == 0 || writeFailures.Load() != 0 {
			t.Errorf("reference workload errors: transport=%d unexpected_4xx=%d writes=%d write_errors=%d",
				transportFailures.Load(), failures.Load(), writes.Load(), writeFailures.Load())
		}
		if htmlRPS < 100 || htmlLatency["p95"] > 250 {
			t.Errorf("reference HTML targets: %.1f responses/s and p95 %.1f ms", htmlRPS, htmlLatency["p95"])
		}
		if peakResources.RSSKiB <= 0 || peakResources.RSSKiB > 512*1024 || afterResources.Workers != 0 {
			t.Errorf("reference process budget: peak=%+v after_close=%+v", peakResources, afterResources)
		}
		hot := cached["after_recovery"].(renderworker.PoolStats)
		if hot.Hits <= hot.Misses {
			t.Errorf("reference workload did not reuse compiled registries: %+v", hot)
		}
	}
}

func probeDynamicPages(t *testing.T, h *harness, expected map[string]map[string]struct{}) map[string]float64 {
	t.Helper()
	times := make(map[string]float64, len(expected)*4)
	for host, want := range expected {
		slug := strings.TrimSuffix(host, ".localhost")
		for _, path := range []string{"/catalog/", "/products/p-0000/", "/categories/c-000/", "/sitemap.xml"} {
			started := time.Now()
			response := h.publicGet(slug, path)
			times[slug+path] = float64(time.Since(started).Microseconds()) / 1000
			if response.Status != http.StatusOK {
				t.Fatalf("public probe %s%s returned %d", host, path, response.Status)
			}
			if path == "/sitemap.xml" {
				if err := validateSitemapDocument(response.Body, want); err != nil {
					t.Fatalf("public sitemap probe %s: %v", host, err)
				}
			}
		}
	}
	return times
}

func dynamicPercentiles(samples []time.Duration) map[string]float64 {
	result := make(map[string]float64, 3)
	for name, p := range map[string]float64{"p50": 0.50, "p95": 0.95, "p99": 0.99} {
		if len(samples) > 0 {
			result[name] = float64(samples[int(float64(len(samples)-1)*p)].Microseconds()) / 1000
		}
	}
	return result
}

type dynamicResourceSample struct {
	RSSKiB  int `json:"rss_kib"`
	FDs     int `json:"fds"`
	Workers int `json:"worker_processes"`
}

// Sum the harness and renderer processes on Linux. On other hosts these
// /proc measurements are unavailable and the load run is only a local smoke.
func sampleDynamicResources() dynamicResourceSample {
	tasks, _ := os.ReadDir("/proc/self/task")
	children := map[string]struct{}{}
	for _, task := range tasks {
		list, _ := os.ReadFile("/proc/self/task/" + task.Name() + "/children")
		for _, pid := range strings.Fields(string(list)) {
			children[pid] = struct{}{}
		}
	}
	result := dynamicResourceSample{Workers: len(children)}
	children["self"] = struct{}{}
	for pid := range children {
		root := "/proc/" + pid
		fds, _ := os.ReadDir(root + "/fd")
		result.FDs += len(fds)
		status, _ := os.ReadFile(root + "/status")
		for _, line := range strings.Split(string(status), "\n") {
			if value, ok := strings.CutPrefix(line, "VmRSS:"); ok {
				fields := strings.Fields(value)
				if len(fields) > 0 {
					rss, _ := strconv.Atoi(fields[0])
					result.RSSKiB += rss
				}
				break
			}
		}
	}
	return result
}

func dynamicCPUSeconds() float64 {
	var total time.Duration
	for _, who := range []int{unix.RUSAGE_SELF, unix.RUSAGE_CHILDREN} {
		var usage unix.Rusage
		if err := unix.Getrusage(who, &usage); err == nil {
			total += time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
		}
	}
	return total.Seconds()
}

func productsOr(p int) int { return p }

// seedDynamicData creates categories then products referencing them.
func seedDynamicData(t *testing.T, h *harness, siteID string, products, categories int) {
	t.Helper()
	const batch = 100
	catRecords := make([]content.UpsertRecord, 0, batch)
	for i := 0; i < categories; i++ {
		if i%batch == 0 && len(catRecords) > 0 {
			if _, err := h.app.Content.UpsertRecords(context.Background(), siteID, "categories", catRecords, false); err != nil {
				t.Fatalf("seed categories: %v", err)
			}
			catRecords = catRecords[:0]
		}
		catRecords = append(catRecords, content.UpsertRecord{
			ID: fmt.Sprintf("c-%03d", i),
			Fields: map[string]json.RawMessage{
				"title":     json.RawMessage(fmt.Sprintf(`"Category %d"`, i)),
				"slug":      json.RawMessage(fmt.Sprintf(`"c-%03d"`, i)),
				"published": json.RawMessage(`true`),
			},
		})
	}
	if len(catRecords) > 0 {
		if _, err := h.app.Content.UpsertRecords(context.Background(), siteID, "categories", catRecords, false); err != nil {
			t.Fatalf("seed categories: %v", err)
		}
	}

	prodRecords := make([]content.UpsertRecord, 0, batch)
	for i := 0; i < products; i++ {
		if i%batch == 0 && len(prodRecords) > 0 {
			if _, err := h.app.Content.UpsertRecords(context.Background(), siteID, "products", prodRecords, false); err != nil {
				t.Fatalf("seed products: %v", err)
			}
			prodRecords = prodRecords[:0]
		}
		prodRecords = append(prodRecords, content.UpsertRecord{
			ID: fmt.Sprintf("p-%04d", i),
			Fields: map[string]json.RawMessage{
				"title":       json.RawMessage(fmt.Sprintf(`"Product %d"`, i)),
				"slug":        json.RawMessage(fmt.Sprintf(`"p-%04d"`, i)),
				"description": json.RawMessage(`"A product used for dynamic page load testing."`),
				"price_minor": json.RawMessage(fmt.Sprintf(`%d`, 1000+i%5000)),
				"available":   json.RawMessage(`true`),
				"category_id": json.RawMessage(fmt.Sprintf(`"c-%03d"`, i%categories)),
				"published":   json.RawMessage(`true`),
			},
		})
	}
	if len(prodRecords) > 0 {
		if _, err := h.app.Content.UpsertRecords(context.Background(), siteID, "products", prodRecords, false); err != nil {
			t.Fatalf("seed products: %v", err)
		}
	}
}

const dynamicLoadSchema = `{"schema_version":1,"collections":[
 {"name":"categories","fields":{"title":{"type":"string","required":true,"max_length":200},"slug":{"type":"string","required":true,"unique":true},"published":{"type":"boolean","default":false}},
  "access":{"public_read":{"fields":["id","slug","title"],"where":{"published":true},"filterable":["slug"],"sortable":["title"]}}},
 {"name":"products","fields":{"title":{"type":"string","required":true,"max_length":200},"slug":{"type":"string","required":true,"unique":true},"description":{"type":"text"},"price_minor":{"type":"integer","min":0},"available":{"type":"boolean","default":false},"category_id":{"type":"relation","relation":"categories","index":true},"published":{"type":"boolean","default":false}},
  "access":{"public_read":{"fields":["id","slug","title","description","price_minor","available","category_id"],"where":{"published":true},"filterable":["slug","category_id"],"sortable":["title","price_minor"]}}}
]}`

const dynamicLoadRoutes = `{"schema_version":1,"template_engine":"go-html-v1","routes":[
 {"name":"home","path":"/","template":"pages/home.html"},
 {"name":"catalog","path":"/catalog/","template":"pages/catalog.html","query_parameters":{"page":{"type":"integer","min":1,"default":1}},
  "queries":{"products":{"collection":"products","mode":"many","fields":["id","slug","title","price_minor","available","category_id"],"sort":"title","pagination":{"type":"page","page_size":24,"parameter":"page"}},
             "categories":{"collection":"categories","mode":"many","fields":["id","slug","title"],"sort":"title","limit":100}}},
 {"name":"product","path":"/products/{slug}/","template":"pages/product.html",
  "queries":{"product":{"collection":"products","mode":"one","fields":["id","slug","title","description","price_minor","available"],"filter":{"slug":{"from":"route.slug"}},"required":true}},
  "sitemap":{"query":"product","params":{"slug":"slug"}}},
 {"name":"category","path":"/categories/{slug}/","template":"pages/category.html","query_parameters":{"page":{"type":"integer","min":1,"default":1}},
  "queries":{"category":{"collection":"categories","mode":"one","fields":["id","slug","title"],"filter":{"slug":{"from":"route.slug"}},"required":true},
             "products":{"collection":"products","mode":"many","fields":["id","slug","title","price_minor"],"filter":{"category_id":{"from":"queries.category.id"}},"sort":"title","pagination":{"type":"page","page_size":24,"parameter":"page"}}},
  "sitemap":{"query":"category","params":{"slug":"slug"}}}
]}`

func dynamicLoadBundle(t *testing.T) []byte {
	t.Helper()
	manifest := `{"schema_version":1,"name":"Dynamic Load","public_dir":"public","routing":{"clean_urls":true,"not_found":"404.html"},"site":{"language":"en","title":"Dynamic Load"},"features":{"sitemap":true},"backend":{"collections":"backend/collections.json","routes":"backend/routes.json"}}`
	header := `{{ define "header" }}<header><a href="/">Home</a></header>{{ end }}`
	card := `{{ define "card" }}<article><a href="{{ url "product" "slug" .slug }}">{{ .title }}</a> <span>{{ money .price_minor "RUB" }}</span></article>{{ end }}`
	home := `<!doctype html><html lang="{{ .site.language }}"><head><title>{{ .site.title }}</title></head><body>{{ template "header" . }}<h1>{{ .site.title }}</h1></body></html>`
	catalog := `<!doctype html><html lang="{{ .site.language }}"><head><title>Catalog — {{ .site.title }}</title></head><body>{{ template "header" . }}` +
		`<nav>{{ range .categories.items }}<a href="{{ url "category" "slug" .slug }}">{{ .title }}</a>{{ end }}</nav>` +
		`<div>{{ range .products.items }}{{ template "card" . }}{{ end }}</div>` +
		`{{ if .products.pagination.has_previous }}<a href="{{ pageURL .products.pagination.page -1 }}">Back</a>{{ end }}` +
		`{{ if .products.pagination.has_next }}<a href="{{ pageURL .products.pagination.page 1 }}">Next</a>{{ end }}</body></html>`
	product := `<!doctype html><html lang="{{ .site.language }}"><head><title>{{ .product.title }} — {{ .site.title }}</title>` +
		`<meta name="description" content="{{ .product.description }}"><link rel="canonical" href="{{ .page.canonical_url }}"></head><body>` +
		`{{ template "header" . }}<h1>{{ .product.title }}</h1><p>{{ .product.description }}</p><strong>{{ money .product.price_minor "RUB" }}</strong></body></html>`
	category := `<!doctype html><html lang="{{ .site.language }}"><head><title>{{ .category.title }} — {{ .site.title }}</title></head><body>` +
		`{{ template "header" . }}<h1>{{ .category.title }}</h1><div>{{ range .products.items }}{{ template "card" . }}{{ end }}</div></body></html>`

	return makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(manifest)},
		{Name: "public/404.html", Body: []byte(`<!doctype html><title>404</title>`)},
		{Name: "public/assets/app.css", Body: []byte(`body{font-family:system-ui}`)},
		{Name: "backend/collections.json", Body: []byte(dynamicLoadSchema)},
		{Name: "backend/routes.json", Body: []byte(dynamicLoadRoutes)},
		{Name: "templates/pages/home.html", Body: []byte(home)},
		{Name: "templates/pages/catalog.html", Body: []byte(catalog)},
		{Name: "templates/pages/product.html", Body: []byte(product)},
		{Name: "templates/pages/category.html", Body: []byte(category)},
		{Name: "templates/partials/header.html", Body: []byte(header)},
		{Name: "templates/partials/card.html", Body: []byte(card)},
	})
}

// validateSitemapDocument checks the merged sitemap is a well-formed urlset with
// absolute URLs and no duplicates, and that it carries the dynamic entries the
// reference catalogue must produce (A010-17).
func validateSitemapDocument(body []byte, expected map[string]struct{}) error {
	if len(body) == 0 {
		return errors.New("empty sitemap body")
	}
	var doc struct {
		XMLName xml.Name `xml:"urlset"`
		URLs    []struct {
			Loc string `xml:"loc"`
		} `xml:"url"`
	}
	if err := xml.Unmarshal(body, &doc); err != nil {
		return fmt.Errorf("malformed XML: %w", err)
	}
	if doc.XMLName.Local != "urlset" {
		return fmt.Errorf("root element is %q, want urlset", doc.XMLName.Local)
	}
	if len(doc.URLs) == 0 {
		return errors.New("sitemap has no entries")
	}
	seen := make(map[string]struct{}, len(doc.URLs))
	for _, entry := range doc.URLs {
		loc := strings.TrimSpace(entry.Loc)
		if loc == "" {
			return errors.New("empty <loc>")
		}
		if !strings.HasPrefix(loc, "http://") && !strings.HasPrefix(loc, "https://") {
			return fmt.Errorf("relative <loc> %q", loc)
		}
		if _, dup := seen[loc]; dup {
			return fmt.Errorf("duplicate <loc> %q", loc)
		}
		seen[loc] = struct{}{}
	}
	// The document must contain EXACTLY the expected set: a missing entry means a
	// silently truncated sitemap, and an extra one means a URL SSR may reject
	// (A010-17).
	if expected != nil {
		missing := 0
		var firstMissing string
		for want := range expected {
			if _, ok := seen[want]; !ok {
				if missing == 0 {
					firstMissing = want
				}
				missing++
			}
		}
		extra := 0
		var firstExtra string
		for got := range seen {
			if _, ok := expected[got]; !ok {
				if extra == 0 {
					firstExtra = got
				}
				extra++
			}
		}
		if missing != 0 || extra != 0 {
			return fmt.Errorf("url set mismatch: %d missing (first %q), %d unexpected (first %q), want %d got %d",
				missing, firstMissing, extra, firstExtra, len(expected), len(seen))
		}
	}
	return nil
}

// The sitemap validator must reject what it claims to reject, otherwise the
// load scenario only re-checks the HTTP status.
func TestValidateSitemapDocumentRejectsBadDocuments(t *testing.T) {
	good := `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` +
		`<url><loc>https://x.example/products/a/</loc></url><url><loc>https://x.example/about/</loc></url></urlset>`
	if err := validateSitemapDocument([]byte(good), nil); err != nil {
		t.Fatalf("a valid document was rejected: %v", err)
	}
	// The exact-set mode must catch a truncated and an unexpected document.
	exact := map[string]struct{}{
		"https://x.example/products/a/": {},
		"https://x.example/about/":      {},
	}
	if err := validateSitemapDocument([]byte(good), exact); err != nil {
		t.Fatalf("an exact match was rejected: %v", err)
	}
	// A static-only document is only detectable against the expected set, which is
	// why the load scenario always passes one.
	staticOnly := `<?xml version="1.0"?><urlset><url><loc>https://x.example/about/</loc></url></urlset>`
	if err := validateSitemapDocument([]byte(staticOnly), exact); err == nil {
		t.Fatal("a dynamic-only dataset accepted a static-only sitemap")
	}
	truncated := `<?xml version="1.0"?><urlset><url><loc>https://x.example/products/a/</loc></url></urlset>`
	if err := validateSitemapDocument([]byte(truncated), exact); err == nil {
		t.Fatal("a truncated document matched the expected set")
	}
	extra := `<?xml version="1.0"?><urlset><url><loc>https://x.example/products/a/</loc></url>` +
		`<url><loc>https://x.example/about/</loc></url><url><loc>https://x.example/unlisted/</loc></url></urlset>`
	if err := validateSitemapDocument([]byte(extra), exact); err == nil {
		t.Fatal("a document with an unexpected URL matched the expected set")
	}
	cases := map[string]string{
		"empty":        "",
		"malformed":    `<urlset><url>`,
		"no urls":      `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"></urlset>`,
		"relative loc": `<urlset><url><loc>/products/a/</loc></url></urlset>`,
		"duplicate": `<urlset><url><loc>https://x.example/products/a/</loc></url>` +
			`<url><loc>https://x.example/products/a/</loc></url></urlset>`,
		"wrong root": `<sitemapindex><url><loc>https://x.example/products/a/</loc></url></sitemapindex>`,
	}
	for name, body := range cases {
		if err := validateSitemapDocument([]byte(body), nil); err == nil {
			t.Fatalf("%s: invalid document accepted", name)
		}
	}
}

// expectedSitemapURLs builds the set of URLs the merged sitemap must contain for
// one tenant: one entry per product and per category, plus the bundle's static
// pages. The base URL is the verified site origin the server uses.
func expectedSitemapURLs(h *harness, host string, products, categories int) map[string]struct{} {
	base := h.cfg.HostURL(host)
	// Only URLs the release actually declares contribute: this fixture marks
	// neither "/" nor "/catalog/" as sitemap routes, so the document is the
	// product and category routes alone.
	expected := map[string]struct{}{}
	for i := 0; i < products; i++ {
		expected[fmt.Sprintf("%s/products/p-%04d/", base, i)] = struct{}{}
	}
	for i := 0; i < categories; i++ {
		expected[fmt.Sprintf("%s/categories/c-%03d/", base, i)] = struct{}{}
	}
	return expected
}
