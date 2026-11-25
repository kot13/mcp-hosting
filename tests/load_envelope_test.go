//go:build load

package tests

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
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

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/platform/content"
)

// TestLoadEnvelope runs a reproducible mixed workload against N published sites
// and prints a machine-readable envelope. It is a local measurement, not a claim
// about 10k sites on every machine.
func TestLoadEnvelope(t *testing.T) {
	sites := envInt("LOAD_SITES", 25)
	concurrency := envInt("LOAD_CONCURRENCY", 32)
	seconds := envInt("LOAD_SECONDS", 8)
	warmupSeconds := envInt("LOAD_WARMUP", 2)

	maxOpen := envInt("LOAD_MAX_OPEN", 64)
	h := newHarnessWithOptions(t, app.Options{}, func(cfg *config.Config) {
		cfg.SiteDBMaxOpen = maxOpen
	})
	admin := h.bootstrapAdmin()
	slugs := make([]string, 0, sites)
	siteIDs := make(map[string]string, sites)
	startSeed := time.Now()
	for index := 0; index < sites; index++ {
		slug := fmt.Sprintf("load-%03d", index)
		siteID := h.newSite(admin, "Load Site", slug)
		deploymentID := h.prepareAndUpload(admin, siteID, loadBundle(t))
		if response := h.validateDeployment(admin, siteID, deploymentID); response.Status != http.StatusOK {
			t.Fatalf("validate load bundle: %s", response)
		}
		if response := h.publishDeployment(admin, siteID, deploymentID, ""); response.Status != http.StatusOK {
			t.Fatalf("publish load bundle: %s", response)
		}
		siteIDs[slug] = siteID
		slugs = append(slugs, slug)
	}
	seedDuration := time.Since(startSeed)

	// 100 records per site, matching the baseline dataset shape.
	recordStart := time.Now()
	for _, slug := range slugs {
		siteID := siteIDs[slug]
		records := make([]content.UpsertRecord, 0, 100)
		for record := 0; record < 100; record++ {
			records = append(records, content.UpsertRecord{Fields: map[string]json.RawMessage{
				"title":     json.RawMessage(fmt.Sprintf(`"Product %d"`, record)),
				"slug":      json.RawMessage(fmt.Sprintf(`"p-%03d"`, record)),
				"price":     json.RawMessage(`9.99`),
				"published": json.RawMessage(`true`),
			}})
		}
		if _, err := h.app.Content.UpsertRecords(context.Background(), siteID, "products", records, false); err != nil {
			t.Fatalf("seed records: %v", err)
		}
	}
	seedDuration += time.Since(recordStart)

	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        concurrency * 2,
			MaxIdleConnsPerHost: concurrency * 2,
			IdleConnTimeout:     30 * time.Second,
		},
	}
	var requests, failures, status429, status5xx atomic.Int64
	var statusMu sync.Mutex
	statusCodes := map[int]int{}
	errorSamples := map[string]int{}
	var latencyMu sync.Mutex
	latencies := make([]time.Duration, 0, 20000)
	stop := make(chan struct{})
	var wait sync.WaitGroup

	worker := func(id int) {
		defer wait.Done()
		random := uint64(id*2654435761 + 1)
		for {
			select {
			case <-stop:
				return
			default:
			}
			random = random*6364136223846793005 + 1442695040888963407
			slug := slugs[int(random>>33)%len(slugs)]
			bucket := (random >> 13) % 100
			var request *http.Request
			var err error
			base := h.server.URL
			switch {
			case bucket < 60:
				request, err = http.NewRequest(http.MethodGet, base+"/", nil)
			case bucket < 85:
				request, err = http.NewRequest(http.MethodGet, base+"/assets/app.js", nil)
			case bucket < 99:
				request, err = http.NewRequest(http.MethodGet, base+"/_api/v1/collections/products?limit=20", nil)
			default:
				body := fmt.Sprintf(`{"name":"Load","email":"load%d@example.com","message":"bench"}`, random%1000000)
				request, err = http.NewRequest(http.MethodPost, base+"/_forms/v1/contact", strings.NewReader(body))
				if err == nil {
					request.Header.Set("Content-Type", "application/json")
					request.Header.Set("Idempotency-Key", fmt.Sprintf("load-%d-%d", id, random))
				}
			}
			if err != nil {
				failures.Add(1)
				continue
			}
			request.Host = slug + ".localhost"
			started := time.Now()
			response, err := client.Do(request)
			elapsed := time.Since(started)
			requests.Add(1)
			if err != nil {
				failures.Add(1)
				statusMu.Lock()
				errorSamples[err.Error()]++
				statusMu.Unlock()
				continue
			}
			_ = response.Body.Close()
			statusMu.Lock()
			statusCodes[response.StatusCode]++
			statusMu.Unlock()
			switch {
			case response.StatusCode == http.StatusTooManyRequests:
				status429.Add(1)
			case response.StatusCode >= 500:
				status5xx.Add(1)
			case response.StatusCode >= 400:
				failures.Add(1)
			}
			latencyMu.Lock()
			latencies = append(latencies, elapsed)
			latencyMu.Unlock()
		}
	}

	for id := 0; id < concurrency; id++ {
		wait.Add(1)
		go worker(id)
	}
	time.Sleep(time.Duration(warmupSeconds) * time.Second)
	latencyMu.Lock()
	latencies = latencies[:0]
	requests.Store(0)
	latencyMu.Unlock()

	measuredStart := time.Now()
	time.Sleep(time.Duration(seconds) * time.Second)
	close(stop)
	wait.Wait()
	duration := time.Since(measuredStart)

	latencyMu.Lock()
	samples := append([]time.Duration{}, latencies...)
	latencyMu.Unlock()
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	percentile := func(p float64) float64 {
		if len(samples) == 0 {
			return 0
		}
		index := int(float64(len(samples)-1) * p)
		return float64(samples[index].Microseconds()) / 1000.0
	}
	stats := h.app.SiteDB.Stats()
	result := map[string]any{
		"dataset": map[string]any{
			"sites": sites, "records_per_site": 100, "seed_seconds": seedDuration.Seconds(),
			"html_bytes": 20 << 10, "asset_bytes": 100 << 10,
		},
		"workload": map[string]any{
			"concurrency": concurrency, "duration_seconds": int(duration.Seconds()),
			"warmup_seconds": warmupSeconds,
			"mix":            "60% html, 25% asset, 14% public api, 1% form submissions",
		},
		"results": map[string]any{
			"requests": requests.Load(), "rps": float64(requests.Load()) / duration.Seconds(),
			"failures": failures.Load(), "http_429": status429.Load(), "http_5xx": status5xx.Load(),
			"p50_ms": percentile(0.50), "p95_ms": percentile(0.95), "p99_ms": percentile(0.99),
		},
		"status_codes":  statusCodesSnapshot(&statusMu, statusCodes),
		"client_errors": errorSampleSnapshot(&statusMu, errorSamples),
		"sqlite": map[string]any{
			"open": stats.Open, "max_open": stats.MaxOpen, "evicted": stats.Evicted, "busy": stats.Busy,
		},
		"environment": map[string]any{
			"cpus": runtime.NumCPU(), "go": runtime.Version(),
			"rss_mb": memoryRSSMegabytes(),
		},
	}
	encoded, _ := json.MarshalIndent(result, "", "  ")
	t.Logf("BENCH_RESULT %s", encoded)
	if path := os.Getenv("LOAD_REPORT"); path != "" {
		_ = os.WriteFile(path, append(encoded, '\n'), 0o600)
	}
	if failures.Load() > 0 || status5xx.Load() > 0 {
		t.Fatalf("workload had failures: %d errors, %d 5xx", failures.Load(), status5xx.Load())
	}
}

// loadBundle mirrors the baseline dataset: 20 KiB HTML, 100 KiB asset, public
// read collection and a small form.
func loadBundle(t *testing.T) []byte {
	t.Helper()
	manifest := `{"schema_version":1,"name":"Load Site","public_dir":"public","backend":{"collections":"backend/collections.json","forms":"backend/forms.json"},"routing":{"clean_urls":true,"not_found":"404.html"}}`
	index := `<!doctype html><html lang="en"><head><title>Load Site</title></head><body><h1>Load</h1><p>` +
		incompressible(20<<10) + `</p></body></html>`
	asset := incompressible(100 << 10)
	return makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(manifest)},
		{Name: "public/index.html", Body: []byte(index)},
		{Name: "public/404.html", Body: []byte(`<!doctype html><title>404</title>`)},
		{Name: "public/assets/app.js", Body: []byte(asset)},
		{Name: "backend/collections.json", Body: []byte(loadSchema)},
		{Name: "backend/forms.json", Body: []byte(loadForms)},
	})
}

// incompressible returns hex data so the archive ratio stays realistic.
func incompressible(size int) string {
	var builder strings.Builder
	counter := make([]byte, 4)
	for index := uint32(0); builder.Len() < size; index++ {
		binary.BigEndian.PutUint32(counter, index)
		sum := sha256.Sum256(append([]byte("mcp-hosting-load-dataset"), counter...))
		builder.WriteString(hex.EncodeToString(sum[:]))
	}
	return builder.String()[:size]
}

const loadSchema = `{
  "schema_version": 1,
  "collections": [
    {"name": "products", "fields": {
      "title": {"type":"string","required":true,"max_length":200},
      "slug": {"type":"string","required":true,"unique":true},
      "price": {"type":"decimal","scale":2},
      "published": {"type":"boolean","default":false}
    }, "access": {"public_read": {"fields":["title","slug","price"],"where":{"published":true},"filterable":["slug"]}}},
    {"name": "leads", "fields": {
      "name": {"type":"string","required":true,"max_length":100},
      "email": {"type":"string","required":true,"max_length":200},
      "message": {"type":"text","required":true,"max_length":2000}
    }, "access": {"public_write": false}}
  ]
}`

const loadForms = `{
  "schema_version": 1,
  "forms": [{"name":"contact","collection":"leads",
    "fields":{"name":{"required":true,"max_length":100},"email":{"required":true,"format":"email","max_length":200},"message":{"required":true,"max_length":2000}},
    "protection":{"rate_limit_per_minute":600,"honeypot":"website"},
    "actions":[{"type":"core.record.create"}]}]
}`

func statusCodesSnapshot(mu *sync.Mutex, codes map[int]int) map[int]int {
	mu.Lock()
	defer mu.Unlock()
	out := make(map[int]int, len(codes))
	for code, count := range codes {
		out[code] = count
	}
	return out
}

func errorSampleSnapshot(mu *sync.Mutex, samples map[string]int) map[string]int {
	mu.Lock()
	defer mu.Unlock()
	out := make(map[string]int, len(samples))
	for message, count := range samples {
		out[message] = count
	}
	return out
}

func memoryRSSMegabytes() uint64 {
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.Sys >> 20
}

func envInt(key string, fallback int) int {
	if value, ok := os.LookupEnv(key); ok {
		if parsed, err := strconv.Atoi(value); err == nil && parsed > 0 {
			return parsed
		}
	}
	return fallback
}
