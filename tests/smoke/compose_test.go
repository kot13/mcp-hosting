//go:build smoke

// Package smoke contains the end-to-end acceptance test for A001-01: a real
// Docker Compose environment (Core + Caddy) with no external services.
package smoke

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestComposeSmoke(t *testing.T) {
	if os.Getenv("MCP_HOSTING_SMOKE") != "1" {
		t.Skip("set MCP_HOSTING_SMOKE=1 to run the Docker Compose smoke test")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not available")
	}

	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	port := freePort(t)
	project := fmt.Sprintf("mcphosting-smoke-%d", time.Now().UnixNano())
	environment := append(os.Environ(),
		fmt.Sprintf("MCP_HOSTING_HTTP_PORT=%d", port),
		"CORE_VERSION=smoke",
	)
	composeFile := filepath.Join(root, "deploy", "compose.yaml")

	compose := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		fullArgs := append([]string{"compose", "-p", project, "-f", composeFile}, args...)
		command := exec.CommandContext(ctx, "docker", fullArgs...)
		command.Dir = root
		command.Env = environment
		var output bytes.Buffer
		command.Stdout = &output
		command.Stderr = &output
		err := command.Run()
		return output.String(), err
	}
	mustCompose := func(args ...string) string {
		t.Helper()
		output, err := compose(args...)
		if err != nil {
			t.Fatalf("docker compose %s: %v\n%s", strings.Join(args, " "), err, output)
		}
		return output
	}

	t.Cleanup(func() {
		if output, err := compose("down", "-v", "--remove-orphans"); err != nil {
			t.Logf("compose down failed: %v\n%s", err, output)
		}
	})

	// A001-01: one command brings the platform up and both probes answer.
	up := mustCompose("up", "-d", "--build", "--wait")
	t.Logf("compose up completed: %s", strings.TrimSpace(up))

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	if status, body := request(t, baseURL, "localhost", http.MethodGet, "/healthz", nil, nil); status != http.StatusOK {
		t.Fatalf("healthz = %d %s", status, body)
	}
	if status, body := request(t, baseURL, "localhost", http.MethodGet, "/readyz", nil, nil); status != http.StatusOK {
		t.Fatalf("readyz = %d %s", status, body)
	}
	if status, _ := request(t, baseURL, "localhost", http.MethodGet, "/metrics", nil, nil); status != http.StatusNotFound {
		t.Fatalf("metrics must not be published, got %d", status)
	}
	if status, _ := request(t, baseURL, "unknown.example.com", http.MethodGet, "/management/v1/sites", nil, nil); status != http.StatusNotFound {
		t.Fatalf("unknown host = %d", status)
	}
	if status, _ := request(t, baseURL, "smoke.localhost", http.MethodGet, "/", nil, nil); status != http.StatusNotFound {
		t.Fatalf("site origin placeholder = %d", status)
	}

	// Only Caddy publishes a port, and only on loopback.
	caddyPort := strings.TrimSpace(mustCompose("port", "caddy", "8080"))
	if !strings.HasPrefix(caddyPort, "127.0.0.1:"+fmt.Sprint(port)) {
		t.Fatalf("caddy published port = %q, want 127.0.0.1:%d", caddyPort, port)
	}
	if output, err := compose("port", "core", "8080"); err == nil && strings.TrimSpace(output) != "" && !strings.Contains(output, "invalid IP") {
		t.Fatalf("core must not publish a port, got %q", output)
	}

	// Bootstrap is one-shot.
	bootstrapOutput := mustCompose("exec", "-T", "core", "/hosting", "bootstrap", "--json")
	var bootstrapped struct {
		AccountID string `json:"account_id"`
		Token     string `json:"token"`
	}
	if err := json.Unmarshal([]byte(bootstrapOutput), &bootstrapped); err != nil {
		t.Fatalf("bootstrap output is not JSON: %v\n%s", err, bootstrapOutput)
	}
	if !strings.HasPrefix(bootstrapped.Token, "mch_") {
		t.Fatalf("bootstrap token = %q", bootstrapped.Token)
	}
	second := mustComposeExpectFailure(t, compose, "exec", "-T", "core", "/hosting", "bootstrap")
	if !strings.Contains(second, "already bootstrapped") {
		t.Fatalf("second bootstrap output = %q", second)
	}

	adminSite := createSite(t, baseURL, bootstrapped.Token, "Smoke Site", "smoke-site", "smoke-1")
	replayed := createSite(t, baseURL, bootstrapped.Token, "Smoke Site", "smoke-site", "smoke-1")
	if replayed != adminSite {
		t.Fatalf("idempotent replay returned %s, want %s", replayed, adminSite)
	}
	if status, body := request(t, baseURL, "localhost", http.MethodPost, "/management/v1/sites",
		map[string]string{"name": "Conflict", "slug": "conflict"},
		map[string]string{"Authorization": "Bearer " + bootstrapped.Token, "Idempotency-Key": "smoke-1"}); status != http.StatusConflict {
		t.Fatalf("idempotency conflict = %d %s", status, body)
	}

	// Deploy, serve, replace and roll back a real static site through Caddy.
	deploymentOne := deployBundle(t, baseURL, bootstrapped.Token, adminSite, "smoke-v1")
	if status, body := request(t, baseURL, "smoke-site.localhost", http.MethodGet, "/", nil, nil); status != http.StatusOK || !strings.Contains(body, "smoke-v1") {
		t.Fatalf("deployed site: status=%d body=%s", status, body)
	}
	deploymentTwo := deployBundle(t, baseURL, bootstrapped.Token, adminSite, "smoke-v2")
	if status, body := request(t, baseURL, "smoke-site.localhost", http.MethodGet, "/", nil, nil); status != http.StatusOK || !strings.Contains(body, "smoke-v2") {
		t.Fatalf("second release: status=%d body=%s", status, body)
	}
	rollbackDeployment(t, baseURL, bootstrapped.Token, adminSite, deploymentOne, deploymentTwo)
	if status, body := request(t, baseURL, "smoke-site.localhost", http.MethodGet, "/", nil, nil); status != http.StatusOK || !strings.Contains(body, "smoke-v1") {
		t.Fatalf("rollback: status=%d body=%s", status, body)
	}

	// Stage 004: MCP discovery and the development contract through Caddy.
	mcpPost := func(body string) (int, string) {
		request, err := http.NewRequest(http.MethodPost, baseURL+"/mcp", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Host = "localhost"
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("Authorization", "Bearer "+bootstrapped.Token)
		response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		payload, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		return response.StatusCode, string(payload)
	}
	if status, body := mcpPost(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`); status != http.StatusOK || !strings.Contains(body, "prepare_deployment") {
		t.Fatalf("mcp tools/list: status=%d body=%s", status, body)
	}
	if status, body := mcpPost(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_development_contract","arguments":{}}}`); status != http.StatusOK || !strings.Contains(body, "streamable-http") {
		t.Fatalf("mcp development contract: status=%d body=%s", status, body)
	}

	// Stage 003: collections, a record and a public read through Caddy.
	applySchemaOverHTTP(t, baseURL, bootstrapped.Token, adminSite)
	if status, body := request(t, baseURL, "smoke-site.localhost", http.MethodGet, "/_api/v1/collections/products", nil, nil); status != http.StatusOK || !strings.Contains(body, "smoke-bike") {
		t.Fatalf("public data read: status=%d body=%s", status, body)
	}
	if status, body := request(t, baseURL, "smoke-site.localhost", http.MethodGet, "/_api/v1/collections/products?body=secret", nil, nil); status != http.StatusBadRequest {
		t.Fatalf("private filter accepted: status=%d body=%s", status, body)
	}

	// A second account cannot see the admin's site.
	ownerOutput := mustCompose("exec", "-T", "core", "/hosting", "account", "create", "--name", "Smoke Owner", "--json")
	var owner struct {
		AccountID string `json:"account_id"`
	}
	if err := json.Unmarshal([]byte(ownerOutput), &owner); err != nil {
		t.Fatalf("account output: %v\n%s", err, ownerOutput)
	}
	tokenOutput := mustCompose("exec", "-T", "core", "/hosting", "token", "create",
		"--account", owner.AccountID, "--scope", "sites:read,sites:write", "--json")
	var ownerToken struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(tokenOutput), &ownerToken); err != nil {
		t.Fatalf("token output: %v\n%s", err, tokenOutput)
	}
	createSite(t, baseURL, ownerToken.Token, "Owner Site", "owner-site", "owner-1")
	if status, _ := request(t, baseURL, "localhost", http.MethodGet, "/management/v1/sites/"+adminSite,
		nil, map[string]string{"Authorization": "Bearer " + ownerToken.Token}); status != http.StatusNotFound {
		t.Fatalf("cross-tenant read = %d", status)
	}

	// Restart keeps accounts, scopes, sites and idempotency keys.
	mustCompose("restart", "core", "caddy")
	waitReady(t, baseURL)
	status, body := request(t, baseURL, "localhost", http.MethodGet, "/management/v1/sites",
		nil, map[string]string{"Authorization": "Bearer " + bootstrapped.Token})
	if status != http.StatusOK {
		t.Fatalf("list after restart = %d %s", status, body)
	}
	var listed struct {
		Sites []struct {
			ID string `json:"id"`
		} `json:"sites"`
	}
	if err := json.Unmarshal([]byte(body), &listed); err != nil {
		t.Fatal(err)
	}
	// Multi-tenancy: the installation admin credential lists only the sites of
	// its own account, never the owner's site.
	if len(listed.Sites) != 1 || listed.Sites[0].ID != adminSite {
		t.Fatalf("admin sites after restart = %+v, want only %s", listed.Sites, adminSite)
	}
	ownerStatus, ownerBody := request(t, baseURL, "localhost", http.MethodGet, "/management/v1/sites",
		nil, map[string]string{"Authorization": "Bearer " + ownerToken.Token})
	if ownerStatus != http.StatusOK {
		t.Fatalf("owner list after restart = %d %s", ownerStatus, ownerBody)
	}
	var ownerListed struct {
		Sites []struct {
			ID string `json:"id"`
		} `json:"sites"`
	}
	if err := json.Unmarshal([]byte(ownerBody), &ownerListed); err != nil {
		t.Fatal(err)
	}
	if len(ownerListed.Sites) != 1 {
		t.Fatalf("owner sites after restart = %+v, want 1", ownerListed.Sites)
	}
	if replayAfterRestart := createSite(t, baseURL, bootstrapped.Token, "Smoke Site", "smoke-site", "smoke-1"); replayAfterRestart != adminSite {
		t.Fatalf("idempotent replay after restart = %s", replayAfterRestart)
	}
	if status, body := request(t, baseURL, "smoke-site.localhost", http.MethodGet, "/", nil, nil); status != http.StatusOK || !strings.Contains(body, "smoke-v1") {
		t.Fatalf("release after restart: status=%d body=%s", status, body)
	}

	t.Log("compose smoke scenario passed: health, bootstrap, MCP discovery/contract, site CRUD, deploy/serve/rollback, data CRUD/public read, isolation, restart, idempotency")
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	return listener.Addr().(*net.TCPAddr).Port
}

func request(t *testing.T, baseURL, host, method, path string, body any, headers map[string]string) (int, string) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(method, baseURL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = host
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	client := &http.Client{Timeout: 15 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = response.Body.Close() }()
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(responseBody)
}

func createSite(t *testing.T, baseURL, token, name, slug, idempotencyKey string) string {
	t.Helper()
	status, body := request(t, baseURL, "localhost", http.MethodPost, "/management/v1/sites",
		map[string]string{"name": name, "slug": slug},
		map[string]string{"Authorization": "Bearer " + token, "Idempotency-Key": idempotencyKey})
	if status != http.StatusCreated {
		t.Fatalf("create site %q = %d %s", slug, status, body)
	}
	var envelope struct {
		Site struct {
			ID string `json:"id"`
		} `json:"site"`
	}
	if err := json.Unmarshal([]byte(body), &envelope); err != nil {
		t.Fatalf("decode site: %v\n%s", err, body)
	}
	if envelope.Site.ID == "" {
		t.Fatalf("site id is empty: %s", body)
	}
	return envelope.Site.ID
}

func waitReady(t *testing.T, baseURL string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	var lastErr error
	for time.Now().Before(deadline) {
		status, err := probe(baseURL, "/readyz")
		if err == nil && status == http.StatusOK {
			return
		}
		lastErr = err
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("platform did not become ready after restart: %v", lastErr)
}

// probe performs a non-fatal readiness request; containers may briefly refuse
// connections while restarting.
func probe(baseURL, path string) (int, error) {
	request, err := http.NewRequest(http.MethodGet, baseURL+path, nil)
	if err != nil {
		return 0, err
	}
	request.Host = "localhost"
	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, response.Body)
	return response.StatusCode, nil
}

func mustComposeExpectFailure(t *testing.T, compose func(args ...string) (string, error), args ...string) string {
	t.Helper()
	output, err := compose(args...)
	if err == nil {
		t.Fatalf("docker compose %s unexpectedly succeeded: %s", strings.Join(args, " "), output)
	}
	return output
}

func createBundle(marker string) []byte {
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	files := map[string]string{
		"manifest.json":     `{"schema_version":1,"name":"Smoke Site","public_dir":"public","routing":{"clean_urls":true,"not_found":"404.html"}}`,
		"public/index.html": `<!doctype html><html><body><h1 data-smoke="` + marker + `">` + marker + `</h1></body></html>`,
		"public/404.html":   `<!doctype html><html><body><h1>not found</h1></body></html>`,
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetMode(0o644)
		entry, err := writer.CreateHeader(header)
		if err != nil {
			panic(err)
		}
		if _, err := entry.Write([]byte(files[name])); err != nil {
			panic(err)
		}
	}
	if err := writer.Close(); err != nil {
		panic(err)
	}
	return buffer.Bytes()
}

func requestBytes(t *testing.T, baseURL, host, method, path string, payload []byte) (int, string) {
	t.Helper()
	request, err := http.NewRequest(method, baseURL+path, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	request.Host = host
	request.Header.Set("Content-Type", "application/zip")
	client := &http.Client{Timeout: 60 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = response.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	return response.StatusCode, string(body)
}

// deployBundle runs prepare → upload → validate → publish and returns the
// deployment ID.
func deployBundle(t *testing.T, baseURL, token, siteID, marker string) string {
	t.Helper()
	data := createBundle(marker)
	sum := sha256.Sum256(data)
	status, body := request(t, baseURL, "localhost", http.MethodPost,
		"/management/v1/sites/"+siteID+"/deployments",
		map[string]any{"size_bytes": len(data), "sha256": hex.EncodeToString(sum[:])},
		map[string]string{"Authorization": "Bearer " + token})
	if status != http.StatusCreated {
		t.Fatalf("prepare: %d %s", status, body)
	}
	var prepared struct {
		Deployment struct {
			ID string `json:"id"`
		} `json:"deployment"`
		UploadToken string `json:"upload_token"`
	}
	if err := json.Unmarshal([]byte(body), &prepared); err != nil {
		t.Fatal(err)
	}
	if status, body := requestBytes(t, baseURL, "localhost", http.MethodPut,
		"/management/v1/uploads/"+prepared.UploadToken, data); status != http.StatusOK {
		t.Fatalf("upload: %d %s", status, body)
	}
	if status, body := request(t, baseURL, "localhost", http.MethodPost,
		"/management/v1/sites/"+siteID+"/deployments/"+prepared.Deployment.ID+"/validate", nil,
		map[string]string{"Authorization": "Bearer " + token}); status != http.StatusOK {
		t.Fatalf("validate: %d %s", status, body)
	}
	expected := activeDeployment(t, baseURL, token, siteID)
	var expectedValue any
	if expected != "" {
		expectedValue = expected
	}
	if status, body := request(t, baseURL, "localhost", http.MethodPost,
		"/management/v1/sites/"+siteID+"/deployments/"+prepared.Deployment.ID+"/publish",
		map[string]any{"expected_active_deployment_id": expectedValue},
		map[string]string{"Authorization": "Bearer " + token}); status != http.StatusOK {
		t.Fatalf("publish: %d %s", status, body)
	}
	return prepared.Deployment.ID
}

func activeDeployment(t *testing.T, baseURL, token, siteID string) string {
	t.Helper()
	status, body := request(t, baseURL, "localhost", http.MethodGet, "/management/v1/sites/"+siteID, nil,
		map[string]string{"Authorization": "Bearer " + token})
	if status != http.StatusOK {
		t.Fatalf("get site: %d %s", status, body)
	}
	var site struct {
		Site struct {
			ActiveDeploymentID string `json:"active_deployment_id"`
		} `json:"site"`
	}
	if err := json.Unmarshal([]byte(body), &site); err != nil {
		t.Fatal(err)
	}
	return site.Site.ActiveDeploymentID
}

func rollbackDeployment(t *testing.T, baseURL, token, siteID, target, expected string) {
	t.Helper()
	status, body := request(t, baseURL, "localhost", http.MethodPost,
		"/management/v1/sites/"+siteID+"/deployments/"+target+"/rollback",
		map[string]any{"expected_active_deployment_id": expected},
		map[string]string{"Authorization": "Bearer " + token})
	if status != http.StatusOK {
		t.Fatalf("rollback: %d %s", status, body)
	}
}

// applySchemaOverHTTP plans and applies a collections schema, then writes one
// record, exercising the stage 003 management path end to end.
func applySchemaOverHTTP(t *testing.T, baseURL, token, siteID string) {
	t.Helper()
	declaration := `{"schema_version":1,"collections":[{
		"name":"products",
		"fields":{"title":{"type":"string","required":true},"slug":{"type":"string","required":true,"unique":true},"published":{"type":"boolean","default":false}},
		"access":{"public_read":{"fields":["title","slug"],"where":{"published":true},"filterable":["slug"],"sortable":["title"]},"public_write":false}
	}]}`
	headers := map[string]string{"Authorization": "Bearer " + token}
	status, body := request(t, baseURL, "localhost", http.MethodPost,
		"/management/v1/sites/"+siteID+"/schema/plan",
		map[string]any{"expected_revision": 1, "schema": json.RawMessage(declaration)}, headers)
	if status != http.StatusOK {
		t.Fatalf("schema plan: %d %s", status, body)
	}
	var plan struct {
		PlanID string `json:"plan_id"`
	}
	if err := json.Unmarshal([]byte(body), &plan); err != nil {
		t.Fatal(err)
	}
	if status, body := request(t, baseURL, "localhost", http.MethodPost,
		"/management/v1/sites/"+siteID+"/schema/apply",
		map[string]any{"plan_id": plan.PlanID, "expected_revision": 1}, headers); status != http.StatusOK {
		t.Fatalf("schema apply: %d %s", status, body)
	}
	if status, body := request(t, baseURL, "localhost", http.MethodPost,
		"/management/v1/sites/"+siteID+"/collections/products/records:upsert",
		map[string]any{"records": []map[string]any{
			{"title": "Smoke Bike", "slug": "smoke-bike", "published": true},
			{"title": "Hidden Bike", "slug": "hidden-bike", "published": false},
		}}, headers); status != http.StatusOK {
		t.Fatalf("records upsert: %d %s", status, body)
	}
}
