package tests

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type deploymentJSON struct {
	ID                 string            `json:"id"`
	SiteID             string            `json:"site_id"`
	State              string            `json:"state"`
	RequestedSizeBytes int64             `json:"requested_size_bytes"`
	RequestedSHA256    string            `json:"requested_sha256"`
	UploadedSizeBytes  int64             `json:"uploaded_size_bytes"`
	ManifestName       string            `json:"manifest_name"`
	FileCount          int               `json:"file_count"`
	TotalBytes         int64             `json:"total_bytes"`
	CreatedAt          string            `json:"created_at"`
	UpdatedAt          string            `json:"updated_at"`
	Error              *deploymentError  `json:"error"`
	Validation         *validationReport `json:"validation"`
}

type deploymentEnvelope struct {
	Deployment deploymentJSON `json:"deployment"`
}

type deploymentError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type validationReport struct {
	Valid    bool        `json:"valid"`
	Errors   []issueJSON `json:"errors"`
	Warnings []issueJSON `json:"warnings"`
}

type issueJSON struct {
	Code     string `json:"code"`
	Path     string `json:"path"`
	Message  string `json:"message"`
	Severity string `json:"severity"`
}

type prepareEnvelope struct {
	Deployment  deploymentJSON `json:"deployment"`
	UploadURL   string         `json:"upload_url"`
	UploadToken string         `json:"upload_token"`
	MaxBytes    int64          `json:"max_bytes"`
	ExpiresAt   string         `json:"expires_at"`
}

type validateEnvelope struct {
	Deployment deploymentJSON   `json:"deployment"`
	Validation validationReport `json:"validation"`
}

type publishEnvelope struct {
	Deployment deploymentJSON `json:"deployment"`
	Site       siteJSON       `json:"site"`
}

type previewEnvelope struct {
	PreviewURL   string `json:"preview_url"`
	DeploymentID string `json:"deployment_id"`
	ExpiresAt    string `json:"expires_at"`
}

// zipFixture packages a prebuilt fixture directory into a Website Bundle.
// Nothing is built or installed here: files are copied as-is.
func zipFixture(t *testing.T, fixture string) []byte {
	t.Helper()
	root := filepath.Join("fixtures", fixture)
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(relative)
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetMode(0o644)
		entry, err := writer.CreateHeader(header)
		if err != nil {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		_, err = entry.Write(body)
		return err
	})
	if err != nil {
		t.Fatalf("zip fixture %s: %v", fixture, err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buffer.Bytes()
}

type zipEntry struct {
	Name   string
	Body   []byte
	Mode   os.FileMode
	Method uint16
}

func makeZip(t *testing.T, entries []zipEntry) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for _, entry := range entries {
		method := entry.Method
		if method == 0 {
			method = zip.Deflate
		}
		mode := entry.Mode
		if mode == 0 {
			mode = 0o644
		}
		header := &zip.FileHeader{Name: entry.Name, Method: method}
		header.SetMode(mode)
		if mode&os.ModeSymlink != 0 {
			header.SetMode(os.ModeSymlink | 0o777)
		}
		target, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatalf("zip entry %s: %v", entry.Name, err)
		}
		if _, err := target.Write(entry.Body); err != nil {
			t.Fatalf("zip entry %s: %v", entry.Name, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buffer.Bytes()
}

// sendRaw performs a request with an arbitrary body (used for binary uploads).
func (h *harness) sendRaw(method, host, path string, payload []byte, contentType string, options ...requestOption) apiResponse {
	h.t.Helper()
	request, err := http.NewRequest(method, h.server.URL+path, bytes.NewReader(payload))
	if err != nil {
		h.t.Fatalf("build request: %v", err)
	}
	request.Host = host
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	for _, option := range options {
		option(request)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		h.t.Fatalf("raw request %s %s: %v", method, path, err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		h.t.Fatalf("read response: %v", err)
	}
	return apiResponse{Status: response.StatusCode, Header: response.Header, Body: body}
}

func bundleDigest(data []byte) (string, int64) {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), int64(len(data))
}

func (h *harness) prepare(token, siteID string, data []byte, options ...requestOption) apiResponse {
	h.t.Helper()
	digest, size := bundleDigest(data)
	return h.request(http.MethodPost, managementHost, "/management/v1/sites/"+siteID+"/deployments",
		map[string]any{"size_bytes": size, "sha256": digest},
		append([]requestOption{withToken(token)}, options...)...)
}

// uploadBundle uploads bytes using the scoped credential.
func (h *harness) uploadBundle(uploadToken string, data []byte) apiResponse {
	h.t.Helper()
	return h.sendRaw(http.MethodPut, managementHost, "/management/v1/uploads/"+uploadToken, data, "application/zip")
}

// prepareAndUpload runs prepare + upload and returns the deployment ID.
func (h *harness) prepareAndUpload(token, siteID string, data []byte) string {
	h.t.Helper()
	prepared := h.prepare(token, siteID, data)
	if prepared.Status != http.StatusCreated {
		h.t.Fatalf("prepare: status=%d body=%s", prepared.Status, prepared)
	}
	var envelope prepareEnvelope
	prepared.decode(h.t, &envelope)
	if envelope.UploadToken == "" {
		h.t.Fatalf("prepare returned no upload token: %s", prepared)
	}
	uploaded := h.uploadBundle(envelope.UploadToken, data)
	if uploaded.Status != http.StatusOK {
		h.t.Fatalf("upload: status=%d body=%s", uploaded.Status, uploaded)
	}
	return envelope.Deployment.ID
}

func (h *harness) validateDeployment(token, siteID, deploymentID string) apiResponse {
	h.t.Helper()
	return h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/deployments/"+deploymentID+"/validate", nil, withToken(token))
}

func (h *harness) publishDeployment(token, siteID, deploymentID, expected string) apiResponse {
	h.t.Helper()
	var expectedValue any
	if expected != "" {
		expectedValue = expected
	}
	return h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/deployments/"+deploymentID+"/publish",
		map[string]any{"expected_active_deployment_id": expectedValue}, withToken(token))
}

func (h *harness) rollbackDeployment(token, siteID, deploymentID, expected string) apiResponse {
	h.t.Helper()
	return h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/deployments/"+deploymentID+"/rollback",
		map[string]any{"expected_active_deployment_id": expected}, withToken(token))
}

// deployBundle performs the complete pipeline and returns the deployment and
// publish responses. It fails the test on any unexpected status.
func (h *harness) deployBundle(token, siteID string, data []byte) (deploymentJSON, publishEnvelope) {
	h.t.Helper()
	deploymentID := h.prepareAndUpload(token, siteID, data)
	validated := h.validateDeployment(token, siteID, deploymentID)
	if validated.Status != http.StatusOK {
		h.t.Fatalf("validate: status=%d body=%s", validated.Status, validated)
	}
	var validation validateEnvelope
	validated.decode(h.t, &validation)
	if !validation.Validation.Valid {
		h.t.Fatalf("bundle is invalid: %+v", validation.Validation.Errors)
	}
	expected := h.activeDeployment(token, siteID)
	published := h.publishDeployment(token, siteID, deploymentID, expected)
	if published.Status != http.StatusOK {
		h.t.Fatalf("publish: status=%d body=%s", published.Status, published)
	}
	var envelope publishEnvelope
	published.decode(h.t, &envelope)
	return envelope.Deployment, envelope
}

// activeDeployment returns the current active deployment ID of a site.
func (h *harness) activeDeployment(token, siteID string) string {
	h.t.Helper()
	response := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteID, nil, withToken(token))
	if response.Status != http.StatusOK {
		h.t.Fatalf("get site: status=%d body=%s", response.Status, response)
	}
	var envelope siteEnvelope
	response.decode(h.t, &envelope)
	return envelope.Site.ActiveDeploymentID
}

// siteGet fetches a site-origin path with an explicit Host.
func (h *harness) siteGet(slug, path string, options ...requestOption) apiResponse {
	h.t.Helper()
	return h.request(http.MethodGet, slug+".localhost", path, nil, options...)
}

// newSite creates a site for the given token and returns its ID.
func (h *harness) newSite(token, name, slug string) string {
	h.t.Helper()
	return h.createSite(token, name, slug).ID
}

// getNoRedirect performs a GET without following redirects.
func (h *harness) getNoRedirect(host, path string) apiResponse {
	h.t.Helper()
	return h.sendNoRedirect(http.MethodGet, host, path)
}

// sendNoRedirect performs a request with an explicit Host and method without
// following redirects.
func (h *harness) sendNoRedirect(method, host, path string) apiResponse {
	h.t.Helper()
	return h.sendNoRedirectWithHeaders(method, host, path, nil)
}

// sendNoRedirectWithHeaders is sendNoRedirect with extra request headers.
func (h *harness) sendNoRedirectWithHeaders(method, host, path string, headers map[string]string) apiResponse {
	h.t.Helper()
	request, err := http.NewRequest(method, h.server.URL+path, nil)
	if err != nil {
		h.t.Fatalf("build request: %v", err)
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	request.Host = host
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	response, err := client.Do(request)
	if err != nil {
		h.t.Fatalf("request: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		h.t.Fatalf("read response: %v", err)
	}
	return apiResponse{Status: response.StatusCode, Header: response.Header, Body: body}
}

func decodeJSON(t *testing.T, body []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(body, dst); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
}

func contains(data []byte, needle string) bool {
	return strings.Contains(string(data), needle)
}
