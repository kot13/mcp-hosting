package tests

import (
	"crypto/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/config"
)

// validateBadBundle prepares, uploads and validates an archive and returns the
// deployment plus its validation report.
func (h *harness) validateBadBundle(token, siteID string, data []byte) (deploymentJSON, validationReport) {
	h.t.Helper()
	deploymentID := h.prepareAndUpload(token, siteID, data)
	response := h.validateDeployment(token, siteID, deploymentID)
	if response.Status != http.StatusOK {
		h.t.Fatalf("validate: status=%d body=%s", response.Status, response)
	}
	var envelope validateEnvelope
	response.decode(h.t, &envelope)
	return envelope.Deployment, envelope.Validation
}

func hasIssueCode(issues []issueJSON, code string) bool {
	for _, issue := range issues {
		if issue.Code == code {
			return true
		}
	}
	return false
}

// A002-03: malicious or broken archives are rejected, the active release is not
// changed and nothing is written outside staging.
func TestA002_03_BundleSecurity(t *testing.T) {
	h := newHarness(t, func(cfg *config.Config) {
		cfg.BundleMaxCompressionRatio = 2
		cfg.BundleMaxExtractedBytes = 32 << 20
	})
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Security Site", "security")
	host := "security.localhost"
	h.deployBundle(admin, siteID, zipFixture(t, "plain"))
	activeBefore := h.activeDeployment(admin, siteID)

	manifest := `{"schema_version":1,"name":"Bad","public_dir":"public","routing":{"clean_urls":true,"not_found":"404.html"}}`
	index := `<!doctype html><h1>ok</h1>`
	notFound := `<!doctype html><h1>404</h1>`

	cases := []struct {
		name     string
		entries  []zipEntry
		wantCode string
	}{
		{
			name: "zip slip",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(manifest)},
				{Name: "public/index.html", Body: []byte(index)},
				{Name: "public/../../evil.html", Body: []byte("evil")},
			},
			wantCode: "zip_slip",
		},
		{
			name: "absolute path",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(manifest)},
				{Name: "public/index.html", Body: []byte(index)},
				{Name: "/etc/passwd", Body: []byte("root")},
			},
			wantCode: "zip_slip",
		},
		{
			name: "windows path",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(manifest)},
				{Name: "public/index.html", Body: []byte(index)},
				{Name: `public\..\evil.html`, Body: []byte("evil")},
			},
			wantCode: "zip_slip",
		},
		{
			name: "symlink",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(manifest)},
				{Name: "public/index.html", Body: []byte(index)},
				{Name: "public/link.html", Body: []byte("/etc/passwd"), Mode: os.ModeSymlink | 0o777},
			},
			wantCode: "symlink",
		},
		{
			name: "executable file",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(manifest)},
				{Name: "public/index.html", Body: []byte(index)},
				{Name: "public/run.sh", Body: []byte("#!/bin/sh"), Mode: 0o755},
			},
			wantCode: "executable_file",
		},
		{
			name: "unsupported type",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(manifest)},
				{Name: "public/index.html", Body: []byte(index)},
				{Name: "public/tool.exe", Body: []byte("MZ")},
			},
			wantCode: "unsupported_file_type",
		},
		{
			name: "nested archive",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(manifest)},
				{Name: "public/index.html", Body: []byte(index)},
				{Name: "public/assets/site.zip", Body: []byte("PK")},
			},
			wantCode: "unsupported_file_type",
		},
		{
			name: "reserved path",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(manifest)},
				{Name: "public/index.html", Body: []byte(index)},
				{Name: "public/_platform/evil.html", Body: []byte("evil")},
			},
			wantCode: "reserved_path",
		},
		{
			name: "hidden file",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(manifest)},
				{Name: "public/index.html", Body: []byte(index)},
				{Name: "public/.env", Body: []byte("SECRET=1")},
			},
			wantCode: "hidden_path",
		},
		{
			name: "duplicate path",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(manifest)},
				{Name: "public/index.html", Body: []byte(index)},
				{Name: "public/INDEX.html", Body: []byte("other")},
			},
			wantCode: "duplicate_path",
		},
		{
			// Stage 003 accepts collections; forms stay reserved for 005.
			name: "forms declaration missing",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(`{"schema_version":1,"name":"x","backend":{"forms":"backend/forms.json"}}`)},
				{Name: "public/index.html", Body: []byte(index)},
			},
			wantCode: "backend_missing",
		},
		{
			name: "unknown backend file",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(manifest)},
				{Name: "public/index.html", Body: []byte(index)},
				{Name: "backend/secrets.json", Body: []byte(`{}`)},
			},
			wantCode: "unexpected_path",
		},
		{
			name: "forbidden field",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(`{"schema_version":1,"name":"x","build_command":"npm run build"}`)},
				{Name: "public/index.html", Body: []byte(index)},
			},
			wantCode: "unsupported_field",
		},
		{
			name: "unknown schema version",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(`{"schema_version":2,"name":"x"}`)},
				{Name: "public/index.html", Body: []byte(index)},
			},
			wantCode: "unsupported_schema_version",
		},
		{
			name: "missing index",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(manifest)},
				{Name: "public/other.html", Body: []byte(index)},
			},
			wantCode: "missing_index",
		},
		{
			name: "missing not found page",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(manifest)},
				{Name: "public/index.html", Body: []byte(index)},
			},
			wantCode: "not_found_page_missing",
		},
		{
			name: "unexpected root file",
			entries: []zipEntry{
				{Name: "manifest.json", Body: []byte(manifest)},
				{Name: "public/index.html", Body: []byte(index)},
				{Name: "README.md", Body: []byte("x")},
			},
			wantCode: "unexpected_path",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			// Add a valid 404 page unless the case intentionally omits it.
			entries := testCase.entries
			if testCase.wantCode != "not_found_page_missing" {
				entries = append(append([]zipEntry{}, entries...), zipEntry{Name: "public/404.html", Body: []byte(notFound)})
			}
			deployment, report := h.validateBadBundle(admin, siteID, makeZip(t, entries))
			if report.Valid {
				t.Fatalf("bundle was accepted")
			}
			if !hasIssueCode(report.Errors, testCase.wantCode) {
				t.Fatalf("expected %q, got %+v", testCase.wantCode, report.Errors)
			}
			if deployment.State != "failed" {
				t.Fatalf("deployment state = %q", deployment.State)
			}
		})
	}

	// Compression bomb: highly compressible data with a strict ratio limit.
	bomb := makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(manifest)},
		{Name: "public/index.html", Body: []byte(index)},
		{Name: "public/404.html", Body: []byte(notFound)},
		{Name: "public/bomb.txt", Body: make([]byte, 2<<20)},
	})
	if _, report := h.validateBadBundle(admin, siteID, bomb); !hasIssueCode(report.Errors, "compression_ratio") {
		t.Fatalf("bomb not rejected: %+v", report.Errors)
	}

	// File count limit.
	limited := newHarness(t, func(cfg *config.Config) {
		cfg.BundleMaxFiles = 3
	})
	limitedAdmin := limited.bootstrapAdmin()
	limitedSite := limited.newSite(limitedAdmin, "Small Site", "small")
	if _, report := limited.validateBadBundle(limitedAdmin, limitedSite, zipFixture(t, "plain")); !hasIssueCode(report.Errors, "quota_exceeded") {
		t.Fatalf("file count limit not enforced: %+v", report.Errors)
	}

	// Extracted size limit.
	sizeLimited := newHarness(t, func(cfg *config.Config) {
		cfg.BundleMaxExtractedBytes = 512
	})
	sizeAdmin := sizeLimited.bootstrapAdmin()
	sizeSite := sizeLimited.newSite(sizeAdmin, "Tiny Site", "tiny")
	if _, report := sizeLimited.validateBadBundle(sizeAdmin, sizeSite, zipFixture(t, "plain")); !hasIssueCode(report.Errors, "quota_exceeded") {
		t.Fatalf("extracted size limit not enforced: %+v", report.Errors)
	}

	// Upload hash mismatch and oversized upload.
	digest, size := bundleDigest(zipFixture(t, "plain"))
	prepared := h.prepare(admin, siteID, zipFixture(t, "plain"))
	if prepared.Status != http.StatusCreated {
		t.Fatalf("prepare: %d %s", prepared.Status, prepared)
	}
	var prepareBody prepareEnvelope
	prepared.decode(t, &prepareBody)
	tampered := append([]byte{}, zipFixture(t, "plain")...)
	tampered[len(tampered)-1] ^= 0xff
	mismatch := h.uploadBundle(prepareBody.UploadToken, tampered)
	if mismatch.Status != http.StatusConflict || mismatch.errorCode() != "checksum_mismatch" {
		t.Fatalf("hash mismatch: status=%d body=%s", mismatch.Status, mismatch)
	}
	if size <= 0 || digest == "" {
		t.Fatal("unexpected digest")
	}

	// Foreign actor cannot see or operate another tenant's deployment.
	owner := h.newOwner("Other Owner")
	ownerToken := h.issueToken(owner, "sites:read", "sites:write").Token
	foreignPrepare := h.prepare(ownerToken, siteID, zipFixture(t, "plain"))
	if foreignPrepare.Status != http.StatusNotFound {
		t.Fatalf("foreign prepare: %d %s", foreignPrepare.Status, foreignPrepare)
	}
	// Deploy one valid deployment to attempt cross-tenant validate/publish.
	foreignDeploymentID := h.prepareAndUpload(admin, siteID, zipFixture(t, "plain"))
	for _, call := range []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{name: "validate", method: http.MethodPost, path: "/validate"},
		{name: "publish", method: http.MethodPost, path: "/publish", body: map[string]any{"expected_active_deployment_id": nil}},
		{name: "preview", method: http.MethodGet, path: "/preview"},
		{name: "get", method: http.MethodGet, path: ""},
	} {
		response := h.request(call.method, managementHost,
			"/management/v1/sites/"+siteID+"/deployments/"+foreignDeploymentID+call.path,
			call.body, withToken(ownerToken))
		if response.Status != http.StatusNotFound {
			t.Fatalf("foreign %s: status=%d body=%s", call.name, response.Status, response)
		}
	}

	// Nothing escaped the staging area and the active release is unchanged.
	var escaped []string
	_ = filepath.WalkDir(h.cfg.DataDir, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(entry.Name(), "evil.html") {
			escaped = append(escaped, path)
		}
		return nil
	})
	if len(escaped) > 0 {
		t.Fatalf("archive wrote outside staging: %v", escaped)
	}
	if active := h.activeDeployment(admin, siteID); active != activeBefore {
		t.Fatalf("active deployment changed to %s", active)
	}
	root := h.request(http.MethodGet, host, "/", nil)
	if root.Status != http.StatusOK || !contains(root.Body, `data-fixture="plain"`) {
		t.Fatalf("active site changed: status=%d body=%s", root.Status, root)
	}
}

// TestA002_03_UploadExpiryAndLimits covers the scoped credential lifetime and
// the request size limit.
func TestA002_03_UploadExpiryAndLimits(t *testing.T) {
	limited := newHarness(t, func(cfg *config.Config) {
		cfg.BundleMaxBytes = 4096
	})
	limitedAdmin := limited.bootstrapAdmin()
	limitedSite := limited.newSite(limitedAdmin, "Upload Site", "upload")

	noise := make([]byte, 8192)
	if _, err := rand.Read(noise); err != nil {
		t.Fatal(err)
	}
	oversized := makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(`{"schema_version":1,"name":"big","public_dir":"public"}`)},
		{Name: "public/index.html", Body: []byte("<!doctype html><h1>big</h1>")},
		{Name: "public/big.bin", Body: noise},
	})
	if int64(len(oversized)) <= limited.cfg.BundleMaxBytes {
		t.Fatalf("oversized bundle is %d bytes", len(oversized))
	}
	tooLarge := limited.prepare(limitedAdmin, limitedSite, oversized)
	if tooLarge.Status != http.StatusBadRequest {
		t.Fatalf("oversized prepare: status=%d body=%s", tooLarge.Status, tooLarge)
	}

	expiring := newHarness(t, func(cfg *config.Config) {
		cfg.UploadTTL = 10 * time.Millisecond
	})
	expiringAdmin := expiring.bootstrapAdmin()
	expiringSite := expiring.newSite(expiringAdmin, "Expiry Site", "expiry")
	prepared := expiring.prepare(expiringAdmin, expiringSite, zipFixture(t, "vite"))
	if prepared.Status != http.StatusCreated {
		t.Fatalf("prepare: %d %s", prepared.Status, prepared)
	}
	var envelope prepareEnvelope
	prepared.decode(t, &envelope)
	time.Sleep(40 * time.Millisecond)
	expired := expiring.uploadBundle(envelope.UploadToken, zipFixture(t, "vite"))
	if expired.Status != http.StatusUnauthorized {
		t.Fatalf("expired upload: status=%d body=%s", expired.Status, expired)
	}
}

// TestA002_03_InsufficientStorage proves the disk preflight rejects uploads
// before any bytes are accepted (FR-032).
func TestA002_03_InsufficientStorage(t *testing.T) {
	h := newHarnessWithOptions(t, app.Options{
		DiskFree: func(string) (uint64, error) { return 1024, nil },
	})
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Disk Site", "disk-site")

	response := h.prepare(admin, siteID, zipFixture(t, "plain"))
	if response.Status != http.StatusServiceUnavailable {
		t.Fatalf("prepare with low disk: status=%d body=%s", response.Status, response)
	}
	if response.errorCode() != "unavailable" {
		t.Fatalf("error code = %q", response.errorCode())
	}
}

// TestA002_03_WriteFailureKeepsActiveRelease injects a filesystem conflict during
// materialization and proves the active site is unaffected.
func TestA002_03_WriteFailureKeepsActiveRelease(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Write Fault", "write-fault")
	h.deployBundle(admin, siteID, zipFixture(t, "plain"))
	active := h.activeDeployment(admin, siteID)

	deploymentID := h.prepareAndUpload(admin, siteID, zipFixture(t, "vite"))
	// Occupy the release directory path with a regular file: materialization
	// must fail cleanly.
	conflict := filepath.Join(h.cfg.DataDir, "sites", siteID, "deployments", deploymentID)
	if err := os.MkdirAll(filepath.Dir(conflict), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(conflict, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}

	response := h.validateDeployment(admin, siteID, deploymentID)
	if response.Status < 500 {
		t.Fatalf("write failure status = %d body=%s", response.Status, response)
	}
	if got := h.getDeployment(admin, siteID, deploymentID).State; got != "failed" {
		t.Fatalf("deployment state = %q", got)
	}
	if got := h.activeDeployment(admin, siteID); got != active {
		t.Fatalf("active changed to %s", got)
	}
	if root := h.siteGet("write-fault", "/"); root.Status != http.StatusOK || !contains(root.Body, `data-fixture="plain"`) {
		t.Fatalf("active site damaged: status=%d", root.Status)
	}
}
