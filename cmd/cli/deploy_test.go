package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// bundleZip builds a minimal valid Website Bundle for CLI tests.
func bundleZip(t *testing.T) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	files := map[string]string{
		"manifest.json":        `{"schema_version":1,"name":"CLI Site","public_dir":"public","routing":{"clean_urls":true,"not_found":"404.html"}}`,
		"public/index.html":    `<!doctype html><h1>cli</h1>`,
		"public/404.html":      `<!doctype html><h1>404</h1>`,
		"public/assets/app.js": `console.log("cli")`,
	}
	for name, body := range files {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetMode(0o644)
		entry, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

type stubAPI struct {
	mu             sync.Mutex
	deploymentID   string
	expectedSize   int64
	expectedSHA    string
	uploaded       []byte
	validReport    bool
	published      bool
	receivedAuth   string
	validationBody []byte
	publishExpect  string
}

func newStubAPI(t *testing.T) (*stubAPI, *httptest.Server) {
	t.Helper()
	stub := &stubAPI{deploymentID: "dep_clitest000000000000000", validReport: true}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /management/v1/sites/{site}/deployments", func(w http.ResponseWriter, r *http.Request) {
		stub.receivedAuth = r.Header.Get("Authorization")
		var body struct {
			SizeBytes int64  `json:"size_bytes"`
			SHA256    string `json:"sha256"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("prepare body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		stub.mu.Lock()
		stub.expectedSize = body.SizeBytes
		stub.expectedSHA = body.SHA256
		stub.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"deployment":{"id":"` + stub.deploymentID + `","state":"pending_upload"},"upload_token":"upload-token","max_bytes":100000,"expires_at":"2026-11-25T12:00:00Z"}`))
	})
	mux.HandleFunc("PUT /management/v1/uploads/{token}", func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		defer stub.mu.Unlock()
		if r.PathValue("token") != "upload-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		stub.uploaded = body
		_, _ = w.Write([]byte(`{"deployment":{"id":"` + stub.deploymentID + `","state":"uploaded"}}`))
	})
	mux.HandleFunc("POST /management/v1/sites/{site}/deployments/{dep}/validate", func(w http.ResponseWriter, r *http.Request) {
		report := map[string]any{"valid": stub.validReport, "errors": []any{}, "warnings": []any{}}
		if !stub.validReport {
			report["errors"] = []map[string]any{{"code": "missing_index", "path": "public/index.html", "message": "public/index.html is required", "severity": "error"}}
		}
		state := "ready"
		if !stub.validReport {
			state = "failed"
		}
		payload, _ := json.Marshal(map[string]any{
			"deployment": map[string]any{"id": stub.deploymentID, "state": state, "file_count": 3},
			"validation": report,
		})
		stub.validationBody = payload
		_, _ = w.Write(payload)
	})
	mux.HandleFunc("GET /management/v1/sites/{site}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"site":{"id":"site_clitest0000000000000","slug":"cli-site","active_deployment_id":"","potential_url":"http://cli-site.localhost:8080"}}`))
	})
	mux.HandleFunc("POST /management/v1/sites/{site}/deployments/{dep}/publish", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Expected any `json:"expected_active_deployment_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		stub.publishExpect = "null"
		if body.Expected != nil {
			stub.publishExpect = body.Expected.(string)
		}
		stub.mu.Lock()
		stub.published = true
		stub.mu.Unlock()
		_, _ = w.Write([]byte(`{"deployment":{"id":"` + stub.deploymentID + `","state":"active"},"site":{"slug":"cli-site","status":"published","potential_url":"http://cli-site.localhost:8080"}}`))
	})
	mux.HandleFunc("GET /management/v1/sites/{site}/deployments", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"deployments":[{"id":"dep_clitest000000000000000","state":"active","file_count":3,"total_bytes":12}]}`))
	})
	mux.HandleFunc("POST /management/v1/sites/{site}/deployments/{dep}/rollback", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"deployment":{"id":"dep_clitest000000000000000","state":"active"},"site":{"potential_url":"http://cli-site.localhost:8080"}}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return stub, server
}

func writeBundleFile(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "website.zip")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDeployCommand(t *testing.T) {
	stub, server := newStubAPI(t)
	data := bundleZip(t)
	path := writeBundleFile(t, data)

	result := runCLI(t, map[string]string{
		"HOSTING_API_URL":   server.URL,
		"HOSTING_API_TOKEN": "cli-token",
	}, "deploy", path, "--site", "site_clitest0000000000000", "--json")
	if result.code != 0 {
		t.Fatalf("deploy failed: code=%d stderr=%s stdout=%s", result.code, result.stderr, result.stdout)
	}
	var output struct {
		DeploymentID string `json:"deployment_id"`
		State        string `json:"state"`
		URL          string `json:"url"`
	}
	if err := json.Unmarshal([]byte(result.stdout), &output); err != nil {
		t.Fatalf("deploy output: %v\n%s", err, result.stdout)
	}
	if output.DeploymentID != stub.deploymentID || output.State != "active" {
		t.Fatalf("deploy output = %+v", output)
	}
	if output.URL != "http://cli-site.localhost:8080" {
		t.Fatalf("url = %q", output.URL)
	}
	if stub.receivedAuth != "Bearer cli-token" {
		t.Fatalf("authorization = %q", stub.receivedAuth)
	}
	sum := sha256.Sum256(data)
	if stub.expectedSize != int64(len(data)) || stub.expectedSHA != hex.EncodeToString(sum[:]) {
		t.Fatalf("prepare digest mismatch: size=%d sha=%s", stub.expectedSize, stub.expectedSHA)
	}
	if !bytes.Equal(stub.uploaded, data) {
		t.Fatalf("uploaded bytes differ: %d vs %d", len(stub.uploaded), len(data))
	}
	if !stub.published || stub.publishExpect != "null" {
		t.Fatalf("publish expectation = %q published=%v", stub.publishExpect, stub.published)
	}

	// --no-publish stops after validation.
	stub.published = false
	noPublish := runCLI(t, map[string]string{
		"HOSTING_API_URL":   server.URL,
		"HOSTING_API_TOKEN": "cli-token",
	}, "deploy", path, "--site", "site_clitest0000000000000", "--no-publish", "--json")
	if noPublish.code != 0 {
		t.Fatalf("no-publish deploy: %s", noPublish.stderr)
	}
	if stub.published {
		t.Fatal("--no-publish published the deployment")
	}
}

func TestDeployCommandRejectsInvalidBundle(t *testing.T) {
	stub, server := newStubAPI(t)
	stub.validReport = false
	path := writeBundleFile(t, bundleZip(t))
	result := runCLI(t, map[string]string{
		"HOSTING_API_URL":   server.URL,
		"HOSTING_API_TOKEN": "cli-token",
	}, "deploy", path, "--site", "site_clitest0000000000000")
	if result.code != 1 {
		t.Fatalf("invalid bundle exit code = %d", result.code)
	}
	if !strings.Contains(result.stderr, "missing_index") {
		t.Fatalf("stderr = %s", result.stderr)
	}
	if stub.published {
		t.Fatal("invalid bundle was published")
	}
}

func TestBundleValidateCommand(t *testing.T) {
	path := writeBundleFile(t, bundleZip(t))
	valid := runCLI(t, nil, "bundle", "validate", path, "--json")
	if valid.code != 0 {
		t.Fatalf("valid bundle: code=%d stderr=%s", valid.code, valid.stderr)
	}
	var report struct {
		Valid     bool `json:"valid"`
		FileCount int  `json:"file_count"`
	}
	if err := json.Unmarshal([]byte(valid.stdout), &report); err != nil {
		t.Fatalf("report: %v\n%s", err, valid.stdout)
	}
	if !report.Valid || report.FileCount != 3 {
		t.Fatalf("report = %+v", report)
	}

	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	entry, _ := writer.Create("manifest.json")
	_, _ = entry.Write([]byte(`{"schema_version":1,"name":"x","build_command":"npm build"}`))
	_ = writer.Close()
	invalid := runCLI(t, nil, "bundle", "validate", writeBundleFile(t, buffer.Bytes()))
	if invalid.code != 1 {
		t.Fatalf("invalid bundle exit code = %d", invalid.code)
	}
	if !strings.Contains(invalid.stdout, "unsupported_field") {
		t.Fatalf("stdout = %s", invalid.stdout)
	}
}

func TestDeploymentsListAndRollback(t *testing.T) {
	_, server := newStubAPI(t)
	environment := map[string]string{"HOSTING_API_URL": server.URL, "HOSTING_API_TOKEN": "cli-token"}

	list := runCLI(t, environment, "deployments", "list", "--site", "site_clitest0000000000000", "--json")
	if list.code != 0 {
		t.Fatalf("list: code=%d stderr=%s", list.code, list.stderr)
	}
	if !strings.Contains(list.stdout, "dep_clitest000000000000000") {
		t.Fatalf("list output = %s", list.stdout)
	}

	rollback := runCLI(t, environment, "rollback", "--site", "site_clitest0000000000000",
		"--deployment", "dep_clitest000000000000000", "--json")
	if rollback.code != 0 {
		t.Fatalf("rollback: code=%d stderr=%s", rollback.code, rollback.stderr)
	}
	if !strings.Contains(rollback.stdout, "rolled back") && !strings.Contains(rollback.stdout, "deployment_id") {
		t.Fatalf("rollback output = %s", rollback.stdout)
	}
}

func TestDeployRequiresToken(t *testing.T) {
	path := writeBundleFile(t, bundleZip(t))
	result := runCLI(t, map[string]string{"HOSTING_API_URL": "http://127.0.0.1:1"}, "deploy", path, "--site", "site_x")
	if result.code != 1 || !strings.Contains(result.stderr, "token") {
		t.Fatalf("missing token: code=%d stderr=%s", result.code, result.stderr)
	}
}

// dataStub extends the stub API with the stage 003 endpoints.
func dataStub(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var calls []string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /management/v1/sites/{site}/collections", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, "collections")
		_, _ = w.Write([]byte(`{"revision":2,"items":[{"name":"products","fields":["id","title"],"public_read":true}]}`))
	})
	mux.HandleFunc("GET /management/v1/sites/{site}/schema", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, "schema")
		_, _ = w.Write([]byte(`{"revision":2,"source":"management","collections":[]}`))
	})
	mux.HandleFunc("POST /management/v1/sites/{site}/schema/plan", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, "plan")
		_, _ = w.Write([]byte(`{"plan_id":"plan_abc","base_revision":2,"target_revision":3,"status":"pending","diff":{"changes":[{"kind":"field_added","collection":"products","field":"sku"}]}}`))
	})
	mux.HandleFunc("POST /management/v1/sites/{site}/schema/apply", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, "apply")
		_, _ = w.Write([]byte(`{"applied":true,"revision":3}`))
	})
	mux.HandleFunc("GET /management/v1/sites/{site}/collections/{collection}/records", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, "records.list")
		_, _ = w.Write([]byte(`{"items":[{"id":"rec_1","title":"Bike"}],"pagination":{"total":1}}`))
	})
	mux.HandleFunc("POST /management/v1/sites/{site}/collections/{collection}/records:upsert", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, "records.upsert")
		_, _ = w.Write([]byte(`{"items":[{"id":"rec_1"}],"count":1}`))
	})
	mux.HandleFunc("POST /management/v1/sites/{site}/collections/{collection}/records:delete", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, "records.delete")
		_, _ = w.Write([]byte(`{"deleted":1}`))
	})
	mux.HandleFunc("POST /management/v1/sites/{site}/media", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, "media.prepare")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"media_id":"med_1","upload_token":"media-token","max_bytes":1000,"expires_at":"2026-11-25T12:00:00Z"}`))
	})
	mux.HandleFunc("PUT /management/v1/media-uploads/{token}", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, "media.upload")
		_, _ = w.Write([]byte(`{"media":{"id":"med_1","public":false}}`))
	})
	mux.HandleFunc("POST /management/v1/sites/{site}/media/{id}/publish", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, "media.publish")
		_, _ = w.Write([]byte(`{"media":{"id":"med_1","public":true}}`))
	})
	mux.HandleFunc("GET /management/v1/sites/{site}/media", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, "media.list")
		_, _ = w.Write([]byte(`{"items":[{"id":"med_1","mime":"image/png","size":10,"public":true}]}`))
	})
	mux.HandleFunc("DELETE /management/v1/sites/{site}/media/{id}", func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, "media.delete")
		_, _ = w.Write([]byte(`{"deleted":true}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, &calls
}

func TestDataCommands(t *testing.T) {
	server, calls := dataStub(t)
	environment := map[string]string{"HOSTING_API_URL": server.URL, "HOSTING_API_TOKEN": "cli-token"}
	site := "site_clitest0000000000000"

	steps := []struct {
		args []string
		want string
	}{
		{[]string{"collections", "list", "--site", site}, "products"},
		{[]string{"schema", "show", "--site", site}, `"revision":2`},
		{[]string{"schema", "apply", "--site", site, "--plan-id", "plan_abc"}, "applied, revision 3"},
		{[]string{"records", "list", "--site", site, "--collection", "products"}, "Bike"},
		{[]string{"media", "list", "--site", site}, "med_1"},
		{[]string{"media", "publish", "--site", site, "--id", "med_1"}, "published"},
		{[]string{"media", "delete", "--site", site, "--id", "med_1"}, "deleted med_1"},
	}
	for _, step := range steps {
		result := runCLI(t, environment, step.args...)
		if result.code != 0 {
			t.Fatalf("%v failed: %s", step.args, result.stderr)
		}
		if !strings.Contains(result.stdout, step.want) {
			t.Fatalf("%v output %q does not contain %q", step.args, result.stdout, step.want)
		}
	}

	// Records upsert reads a JSON file; deletion requires --confirm.
	recordsFile := filepath.Join(t.TempDir(), "records.json")
	if err := os.WriteFile(recordsFile, []byte(`[{"title":"Bike","slug":"bike"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if result := runCLI(t, environment, "records", "upsert", "--site", site,
		"--collection", "products", "--file", recordsFile); result.code != 0 {
		t.Fatalf("records upsert: %s", result.stderr)
	}
	if result := runCLI(t, environment, "records", "delete", "--site", site,
		"--collection", "products", "--ids", "rec_1"); result.code != 2 {
		t.Fatalf("delete without --confirm exit code = %d", result.code)
	}
	if result := runCLI(t, environment, "records", "delete", "--site", site,
		"--collection", "products", "--ids", "rec_1", "--confirm"); result.code != 0 {
		t.Fatalf("records delete: %s", result.stderr)
	}

	// Media upload requires an explicit MIME type.
	imagePath := filepath.Join(t.TempDir(), "image.png")
	if err := os.WriteFile(imagePath, []byte("image-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if result := runCLI(t, environment, "media", "upload", "--site", site, "--file", imagePath); result.code != 2 {
		t.Fatalf("upload without mime exit code = %d", result.code)
	}
	if result := runCLI(t, environment, "media", "upload", "--site", site,
		"--file", imagePath, "--mime", "image/png"); result.code != 0 {
		t.Fatalf("media upload: %s", result.stderr)
	}

	// Schema plan with a file.
	schemaFile := filepath.Join(t.TempDir(), "collections.json")
	if err := os.WriteFile(schemaFile, []byte(`{"schema_version":1,"collections":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if result := runCLI(t, environment, "schema", "plan", "--site", site, "--file", schemaFile); result.code != 0 {
		t.Fatalf("schema plan: %s", result.stderr)
	}
	if !strings.Contains(strings.Join(*calls, ","), "plan") {
		t.Fatalf("plan was not called: %v", *calls)
	}
}

// TestMCPServeBridge proves the stdio bridge forwards JSON-RPC messages to the
// Core MCP endpoint with the bearer token from the environment.
func TestMCPServeBridge(t *testing.T) {
	var received int
	var authorization string
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		received++
		authorization = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2026-07-28"}}`))
	}))
	t.Cleanup(server.Close)

	stdin := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}
{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}
`)
	var stdout, stderr bytes.Buffer
	code := runWithInput([]string{"mcp", "serve", "--api", server.URL}, stdin, &stdout, &stderr,
		func(key string) (string, bool) {
			if key == "HOSTING_API_TOKEN" {
				return "bridge-token", true
			}
			return "", false
		})
	if code != 0 {
		t.Fatalf("bridge exit code = %d stderr=%s", code, stderr.String())
	}
	if received != 2 {
		t.Fatalf("forwarded %d messages, want 2", received)
	}
	if authorization != "Bearer bridge-token" {
		t.Fatalf("authorization = %q", authorization)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("bridge output lines = %d: %q", len(lines), stdout.String())
	}
	for _, line := range lines {
		if !strings.Contains(line, "protocolVersion") {
			t.Fatalf("response not forwarded: %s", line)
		}
	}
	if strings.Contains(stderr.String(), "bridge-token") {
		t.Fatal("bridge token leaked to stderr")
	}

	// A core failure produces a JSON-RPC error rather than silence.
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	}))
	t.Cleanup(failing.Close)
	var errOut, out bytes.Buffer
	code = runWithInput([]string{"mcp", "serve", "--api", failing.URL},
		strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/list"}`+"\n"),
		&out, &errOut, func(string) (string, bool) { return "token", true })
	if code != 0 {
		t.Fatalf("bridge with failing core exit code = %d", code)
	}
	if !strings.Contains(out.String(), `"error"`) || !strings.Contains(out.String(), `"id":7`) {
		t.Fatalf("bridge did not emit a JSON-RPC error: %q", out.String())
	}
}

// TestMCPServeRequiresToken proves the bridge refuses to start without a
// credential instead of sending unauthenticated requests.
func TestMCPServeRequiresToken(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runWithInput([]string{"mcp", "serve", "--api", "http://127.0.0.1:1"},
		strings.NewReader(""), &stdout, &stderr, func(string) (string, bool) { return "", false })
	if code != 1 {
		t.Fatalf("bridge exit code = %d", code)
	}
	if !strings.Contains(stderr.String(), "token") {
		t.Fatalf("stderr = %s", stderr.String())
	}
}
