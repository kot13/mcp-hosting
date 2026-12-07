package tests

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"mcp-hosting/internal/platform/account"
	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/security"
)

// managementHost is the default management origin host used by tests.
const managementHost = "localhost"

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type harness struct {
	t          *testing.T
	cfg        config.Config
	logBuf     *syncBuffer
	appOptions app.Options
	app        *app.App
	server     *httptest.Server
	operator   *httptest.Server
	closed     bool
}

// newHarness starts a real platform stack (SQLite, migrations, services, HTTP)
// against a temporary data directory.
func newHarness(t *testing.T, mutate ...func(*config.Config)) *harness {
	t.Helper()
	return newHarnessWith(t, nil, mutate...)
}

// newHarnessWithMigrations starts the stack with an injected migration set so
// migration failures can be simulated (A001-06).
func newHarnessWithMigrations(t *testing.T, migrationsFS fs.FS, mutate ...func(*config.Config)) *harness {
	t.Helper()
	return newHarnessWith(t, migrationsFS, mutate...)
}

func newHarnessWith(t *testing.T, migrationsFS fs.FS, mutate ...func(*config.Config)) *harness {
	t.Helper()
	return newHarnessWithOptions(t, app.Options{Migrations: migrationsFS}, mutate...)
}

// newHarnessWithOptions allows fault injection through app.Options.
func newHarnessWithOptions(t *testing.T, options app.Options, mutate ...func(*config.Config)) *harness {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.ManagementHosts = []string{"localhost", "127.0.0.1"}
	cfg.SiteBaseDomain = "localhost"
	cfg.RateLimitPerMinute = 10000
	cfg.JobsWorkers = 1
	cfg.JobsPollInterval = 5 * time.Millisecond
	for _, apply := range mutate {
		apply(&cfg)
	}
	h := &harness{t: t, cfg: cfg, logBuf: &syncBuffer{}, appOptions: options}
	h.start(options.Migrations)
	t.Cleanup(h.close)
	return h
}

func (h *harness) start(migrationsFS fs.FS) {
	h.t.Helper()
	options := h.appOptions
	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(h.logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	options.AllowInProcessRenderForTests = true
	options.AllowManagementMCPForTests = true
	options.Logger = logger
	options.Migrations = migrationsFS
	application, err := app.Open(context.Background(), h.cfg, options)
	if err != nil {
		h.t.Fatalf("app.Open: %v", err)
	}
	h.app = application
	h.server = httptest.NewServer(application.Handler())
	h.operator = httptest.NewServer(application.OperatorHandler())
	h.closed = false
}

// restart closes and reopens the whole stack on the same data directory,
// proving persistence (A001-04).
// cfgStore is the platform store of the running app, used by upgrade tests to
// rewrite rows into shapes produced by earlier releases.
func (h *harness) cfgStore() *sql.DB { return h.app.Store.DB() }

func (h *harness) restart() {
	h.t.Helper()
	h.server.Close()
	h.operator.Close()
	if err := h.app.Close(); err != nil {
		h.t.Fatalf("close app: %v", err)
	}
	h.start(nil)
}

func (h *harness) close() {
	if h.closed {
		return
	}
	h.closed = true
	if h.server != nil {
		h.server.Close()
	}
	if h.operator != nil {
		h.operator.Close()
	}
	if h.app != nil {
		_ = h.app.Close()
	}
}

type requestOption func(*http.Request)

func withToken(token string) requestOption {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}

func withRawAuthorization(value string) requestOption {
	return func(r *http.Request) { r.Header.Set("Authorization", value) }
}

func withHeader(key, value string) requestOption {
	return func(r *http.Request) { r.Header.Set(key, value) }
}

func withHostHeader(host string) requestOption {
	return func(r *http.Request) { r.Host = host }
}

type apiResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

func (r apiResponse) String() string { return strings.TrimSpace(string(r.Body)) }

func (r apiResponse) errorCode() string {
	var envelope errorBody
	if err := json.Unmarshal(r.Body, &envelope); err != nil {
		return ""
	}
	return envelope.Error.Code
}

func (r apiResponse) decode(t *testing.T, dst any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, dst); err != nil {
		t.Fatalf("decode response %s: %v", r.Body, err)
	}
}

// request performs an HTTP call with an explicitly chosen Host header, which is
// how origin policy is exercised without DNS.
func (h *harness) request(method, host, path string, body any, options ...requestOption) apiResponse {
	h.t.Helper()
	status, responseBody, header, err := h.rawRequest(method, host, path, body, options...)
	if err != nil {
		h.t.Fatalf("request %s %s: %v", method, path, err)
	}
	return apiResponse{Status: status, Header: header, Body: responseBody}
}

// rawRequest is the goroutine-safe variant of request: it returns errors instead
// of calling t.Fatalf, so concurrency tests can collect results safely.
func (h *harness) rawRequest(method, host, path string, body any, options ...requestOption) (int, []byte, http.Header, error) {
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
		payload = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(method, h.server.URL+path, payload)
	if err != nil {
		return 0, nil, nil, err
	}
	if host != "" {
		request.Host = host
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	for _, option := range options {
		option(request)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return 0, nil, nil, err
	}
	return response.StatusCode, responseBody, response.Header, nil
}

type errorBody struct {
	Error struct {
		Code      string         `json:"code"`
		Message   string         `json:"message"`
		RequestID string         `json:"request_id"`
		Details   map[string]any `json:"details"`
	} `json:"error"`
}

type siteJSON struct {
	ID                 string `json:"id"`
	Slug               string `json:"slug"`
	Name               string `json:"name"`
	OwnerAccountID     string `json:"owner_account_id"`
	Status             string `json:"status"`
	ActiveDeploymentID string `json:"active_deployment_id"`
	PotentialURL       string `json:"potential_url"`
	CreatedAt          string `json:"created_at"`
	UpdatedAt          string `json:"updated_at"`
}

type siteEnvelope struct {
	Site siteJSON `json:"site"`
}

type sitesEnvelope struct {
	Sites []siteJSON `json:"sites"`
}

// bootstrapAdmin creates the first installation administrator and returns its
// plaintext credential exactly as the operator would receive it.
func (h *harness) bootstrapAdmin() string {
	h.t.Helper()
	result, err := h.app.Accounts.Bootstrap(context.Background(), account.DefaultAdminName)
	if err != nil {
		h.t.Fatalf("bootstrap: %v", err)
	}
	return result.Token
}

func (h *harness) adminAccountID() string {
	h.t.Helper()
	admin, err := h.app.Accounts.Admin(context.Background())
	if err != nil {
		h.t.Fatalf("admin account: %v", err)
	}
	return admin.ID
}

// newOwner creates an owner account and returns its ID.
func (h *harness) newOwner(name string) string {
	h.t.Helper()
	created, _, err := h.app.Accounts.Create(context.Background(), security.OperatorPrincipal(), name)
	if err != nil {
		h.t.Fatalf("create owner %q: %v", name, err)
	}
	return created.ID
}

type issued struct {
	TokenID string
	Token   string
}

// issueToken issues a credential with the given scopes and no expiry.
func (h *harness) issueToken(accountID string, scopes ...string) issued {
	h.t.Helper()
	return h.issueTokenWith(accountID, "", 0, scopes...)
}

// issueTTLToken issues a credential that expires after ttl.
func (h *harness) issueTTLToken(accountID string, ttl time.Duration, scopes ...string) issued {
	h.t.Helper()
	return h.issueTokenWith(accountID, "", ttl, scopes...)
}

// issueSiteToken issues a credential restricted to a single site.
func (h *harness) issueSiteToken(accountID, siteID string, scopes ...string) issued {
	h.t.Helper()
	return h.issueTokenWith(accountID, siteID, 0, scopes...)
}

func (h *harness) issueTokenWith(accountID, siteID string, ttl time.Duration, scopes ...string) issued {
	h.t.Helper()
	result, err := h.app.Accounts.IssueToken(context.Background(), security.OperatorPrincipal(), account.IssueTokenInput{
		AccountID: accountID,
		SiteID:    siteID,
		Scopes:    scopes,
		TTL:       ttl,
		RequestID: "test:issue-token",
	})
	if err != nil {
		h.t.Fatalf("issue token: %v", err)
	}
	return issued{TokenID: result.Token.ID, Token: result.Plaintext}
}

// createSite creates a site over the HTTP API and returns it.
func (h *harness) createSite(token, name, slug string, options ...requestOption) siteJSON {
	h.t.Helper()
	response := h.request(http.MethodPost, managementHost, "/management/v1/sites",
		map[string]string{"name": name, "slug": slug}, append([]requestOption{withToken(token)}, options...)...)
	if response.Status != http.StatusCreated {
		h.t.Fatalf("create site %q: status=%d body=%s", slug, response.Status, response)
	}
	var envelope siteEnvelope
	response.decode(h.t, &envelope)
	return envelope.Site
}

func (h *harness) execSQL(query string, args ...any) {
	h.t.Helper()
	if _, err := h.app.Store.DB().ExecContext(context.Background(), query, args...); err != nil {
		h.t.Fatalf("exec sql: %v", err)
	}
}

func (h *harness) queryInt(query string, args ...any) int {
	h.t.Helper()
	var value int
	if err := h.app.Store.DB().QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		h.t.Fatalf("query int: %v", err)
	}
	return value
}
