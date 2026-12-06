package httpapi

import (
	"fmt"
	"io"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Metrics holds the small, dependency-free metric set of stage 001. It is served
// by the operator listener only (FR-009).
type Metrics struct {
	started time.Time
	now     func() time.Time

	mu                       sync.Mutex
	byStatus                 map[int]int64
	durationMs               float64
	requests                 int64
	rateLimits               int64
	jobs                     map[string]int64
	uploads                  int64
	uploadBytes              int64
	uploadDuration           float64
	deployments              map[string]int64
	siteQueries              int64
	siteQueryMs              float64
	siteQueryFails           int64
	mcpContractCalls         map[string]int64
	mcpContractResponseBytes int64
	mcpContractUnchangedHits int64
	dynamic                  map[dynamicMetricKey]dynamicMetric
	dynamicCacheEntries      int
	dynamicCacheBytes        int

	ready atomic.Bool
}

// NewMetrics creates a metrics registry.
func NewMetrics(now func() time.Time) *Metrics {
	if now == nil {
		now = time.Now
	}
	return &Metrics{
		started:          now(),
		now:              now,
		byStatus:         make(map[int]int64),
		jobs:             make(map[string]int64),
		deployments:      make(map[string]int64),
		mcpContractCalls: make(map[string]int64),
		dynamic:          make(map[dynamicMetricKey]dynamicMetric),
	}
}

// ObserveMCPContract records one get_development_contract call without storing
// topic bodies or project content (FR-242).
func (m *Metrics) ObserveMCPContract(status string, responseBytes int, unchanged bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mcpContractCalls[status]++
	m.mcpContractResponseBytes += int64(responseBytes)
	if unchanged {
		m.mcpContractUnchangedHits++
	}
}

// SetReady publishes the readiness gauge.
func (m *Metrics) SetReady(ready bool) { m.ready.Store(ready) }

// ObserveRequest records one HTTP request.
func (m *Metrics) ObserveRequest(status int, duration time.Duration) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byStatus[status]++
	m.requests++
	m.durationMs += float64(duration.Microseconds()) / 1000
}

// ObserveRateLimited records a rejected request.
func (m *Metrics) ObserveRateLimited() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rateLimits++
}

// ObserveJob records a finished job.
func (m *Metrics) ObserveJob(state string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobs[state]++
}

// ObserveUpload records an accepted bundle upload.
func (m *Metrics) ObserveUpload(bytes int64, duration time.Duration) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.uploads++
	m.uploadBytes += bytes
	m.uploadDuration += duration.Seconds()
}

// ObserveDeployment records a deployment state transition.
func (m *Metrics) ObserveDeployment(state string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deployments[state]++
}

// ObserveSiteQuery records one per-site database query (stage 003).
func (m *Metrics) ObserveSiteQuery(duration time.Duration, failed bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.siteQueries++
	m.siteQueryMs += float64(duration.Microseconds()) / 1000
	if failed {
		m.siteQueryFails++
	}
}

type dynamicMetricKey struct {
	phase  string
	status int
}

type dynamicMetric struct {
	count   int64
	seconds float64
	units   int64
}

func (m *Metrics) observeDynamic(phase string, status int, duration time.Duration, units int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := dynamicMetricKey{phase: phase, status: status}
	current := m.dynamic[key]
	current.count++
	current.seconds += duration.Seconds()
	current.units += int64(units)
	m.dynamic[key] = current
}

func (m *Metrics) setDynamicCache(entries, bytes int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dynamicCacheEntries, m.dynamicCacheBytes = entries, bytes
}

// WritePrometheus renders the metrics in the Prometheus text exposition format.
func (m *Metrics) WritePrometheus(w io.Writer) {
	m.mu.Lock()
	statuses := make([]int, 0, len(m.byStatus))
	byStatus := make(map[int]int64, len(m.byStatus))
	for status := range m.byStatus {
		statuses = append(statuses, status)
		byStatus[status] = m.byStatus[status]
	}
	sort.Ints(statuses)
	jobs := make(map[string]int64, len(m.jobs))
	for state, count := range m.jobs {
		jobs[state] = count
	}
	requests := m.requests
	durationMs := m.durationMs
	rateLimits := m.rateLimits
	uploads := m.uploads
	uploadBytes := m.uploadBytes
	uploadDuration := m.uploadDuration
	deployments := make(map[string]int64, len(m.deployments))
	for state, count := range m.deployments {
		deployments[state] = count
	}
	siteQueries := m.siteQueries
	siteQueryMs := m.siteQueryMs
	siteQueryFails := m.siteQueryFails
	mcpContractCalls := make(map[string]int64, len(m.mcpContractCalls))
	for status, count := range m.mcpContractCalls {
		mcpContractCalls[status] = count
	}
	mcpContractResponseBytes := m.mcpContractResponseBytes
	mcpContractUnchangedHits := m.mcpContractUnchangedHits
	cacheEntries, cacheBytes := m.dynamicCacheEntries, m.dynamicCacheBytes
	dynamic := make(map[dynamicMetricKey]dynamicMetric, len(m.dynamic))
	for key, value := range m.dynamic {
		dynamic[key] = value
	}
	m.mu.Unlock()
	dynamicKeys := make([]dynamicMetricKey, 0, len(dynamic))
	for key := range dynamic {
		dynamicKeys = append(dynamicKeys, key)
	}
	sort.Slice(dynamicKeys, func(i, j int) bool {
		if dynamicKeys[i].phase != dynamicKeys[j].phase {
			return dynamicKeys[i].phase < dynamicKeys[j].phase
		}
		return dynamicKeys[i].status < dynamicKeys[j].status
	})

	ready := 0
	if m.ready.Load() {
		ready = 1
	}
	uptime := m.now().Sub(m.started).Seconds()

	fmt.Fprintln(w, "# HELP mcp_hosting_up Process liveness.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_up gauge")
	fmt.Fprintln(w, "mcp_hosting_up 1")
	fmt.Fprintln(w, "# HELP mcp_hosting_site_db_queries_total Per-site database queries.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_site_db_queries_total counter")
	fmt.Fprintf(w, "mcp_hosting_site_db_queries_total %d\n", siteQueries)
	fmt.Fprintln(w, "# HELP mcp_hosting_site_db_query_duration_seconds_sum Total per-site query time.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_site_db_query_duration_seconds_sum counter")
	fmt.Fprintf(w, "mcp_hosting_site_db_query_duration_seconds_sum %.3f\n", siteQueryMs/1000)
	fmt.Fprintln(w, "# HELP mcp_hosting_site_db_query_failures_total Failed per-site queries.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_site_db_query_failures_total counter")
	fmt.Fprintf(w, "mcp_hosting_site_db_query_failures_total %d\n", siteQueryFails)
	fmt.Fprintln(w, "# HELP mcp_hosting_ready Whether storage and migrations are ready.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_ready gauge")
	fmt.Fprintf(w, "mcp_hosting_ready %d\n", ready)
	fmt.Fprintln(w, "# HELP mcp_hosting_uptime_seconds Process uptime.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_uptime_seconds gauge")
	fmt.Fprintf(w, "mcp_hosting_uptime_seconds %.3f\n", uptime)
	fmt.Fprintln(w, "# HELP mcp_hosting_http_requests_total HTTP requests by status.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_http_requests_total counter")
	for _, status := range statuses {
		fmt.Fprintf(w, "mcp_hosting_http_requests_total{status=\"%d\"} %d\n", status, byStatus[status])
	}
	fmt.Fprintf(w, "mcp_hosting_dynamic_cache_entries %d\n", cacheEntries)
	fmt.Fprintf(w, "mcp_hosting_dynamic_cache_bytes %d\n", cacheBytes)
	for _, key := range dynamicKeys {
		value := dynamic[key]
		labels := fmt.Sprintf("phase=%q,status=%q", key.phase, fmt.Sprint(key.status))
		fmt.Fprintf(w, "mcp_hosting_dynamic_operations_total{%s} %d\n", labels, value.count)
		fmt.Fprintf(w, "mcp_hosting_dynamic_duration_seconds_sum{%s} %.6f\n", labels, value.seconds)
		fmt.Fprintf(w, "mcp_hosting_dynamic_units_total{%s} %d\n", labels, value.units)
	}
	fmt.Fprintln(w, "# HELP mcp_hosting_http_request_duration_seconds_sum Total request time.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_http_request_duration_seconds_sum counter")
	fmt.Fprintf(w, "mcp_hosting_http_request_duration_seconds_sum %.3f\n", durationMs/1000)
	fmt.Fprintln(w, "# HELP mcp_hosting_http_request_duration_seconds_count Request count for the duration sum.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_http_request_duration_seconds_count counter")
	fmt.Fprintf(w, "mcp_hosting_http_request_duration_seconds_count %d\n", requests)
	fmt.Fprintln(w, "# HELP mcp_hosting_mcp_contract_calls_total Development contract calls by status.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_mcp_contract_calls_total counter")
	contractStatuses := make([]string, 0, len(mcpContractCalls))
	for status := range mcpContractCalls {
		contractStatuses = append(contractStatuses, status)
	}
	sort.Strings(contractStatuses)
	for _, status := range contractStatuses {
		fmt.Fprintf(w, "mcp_hosting_mcp_contract_calls_total{status=%q} %d\n", status, mcpContractCalls[status])
	}
	fmt.Fprintln(w, "# HELP mcp_hosting_mcp_contract_response_bytes_total Development contract response bytes.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_mcp_contract_response_bytes_total counter")
	fmt.Fprintf(w, "mcp_hosting_mcp_contract_response_bytes_total %d\n", mcpContractResponseBytes)
	fmt.Fprintln(w, "# HELP mcp_hosting_mcp_contract_unchanged_hits_total Development contract digest cache hits.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_mcp_contract_unchanged_hits_total counter")
	fmt.Fprintf(w, "mcp_hosting_mcp_contract_unchanged_hits_total %d\n", mcpContractUnchangedHits)
	fmt.Fprintln(w, "# HELP mcp_hosting_rate_limited_total Rejected management requests.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_rate_limited_total counter")
	fmt.Fprintf(w, "mcp_hosting_rate_limited_total %d\n", rateLimits)
	fmt.Fprintln(w, "# HELP mcp_hosting_uploads_total Accepted bundle uploads.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_uploads_total counter")
	fmt.Fprintf(w, "mcp_hosting_uploads_total %d\n", uploads)
	fmt.Fprintln(w, "# HELP mcp_hosting_upload_bytes_total Accepted bundle bytes.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_upload_bytes_total counter")
	fmt.Fprintf(w, "mcp_hosting_upload_bytes_total %d\n", uploadBytes)
	fmt.Fprintln(w, "# HELP mcp_hosting_upload_duration_seconds_sum Upload time.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_upload_duration_seconds_sum counter")
	fmt.Fprintf(w, "mcp_hosting_upload_duration_seconds_sum %.3f\n", uploadDuration)
	fmt.Fprintln(w, "# HELP mcp_hosting_deployments_total Deployment transitions by state.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_deployments_total counter")
	deploymentStates := make([]string, 0, len(deployments))
	for state := range deployments {
		deploymentStates = append(deploymentStates, state)
	}
	sort.Strings(deploymentStates)
	for _, state := range deploymentStates {
		fmt.Fprintf(w, "mcp_hosting_deployments_total{state=\"%s\"} %d\n", state, deployments[state])
	}
	fmt.Fprintln(w, "# HELP mcp_hosting_jobs_total Finished jobs by state.")
	fmt.Fprintln(w, "# TYPE mcp_hosting_jobs_total counter")
	jobStates := make([]string, 0, len(jobs))
	for state := range jobs {
		jobStates = append(jobStates, state)
	}
	sort.Strings(jobStates)
	for _, state := range jobStates {
		fmt.Fprintf(w, "mcp_hosting_jobs_total{state=\"%s\"} %d\n", state, jobs[state])
	}
}
