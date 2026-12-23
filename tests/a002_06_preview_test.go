package tests

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"mcp-hosting/internal/platform/config"
)

// A002-06: preview requires authorization, expires, is not indexed or cached and
// does not expose production write endpoints.
func TestA002_06_Preview(t *testing.T) {
	h := newHarness(t, func(cfg *config.Config) {
		cfg.PreviewTTL = 2 * time.Second
	})
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Preview Site", "preview")
	host := "preview.localhost"

	deploymentID := h.prepareAndUpload(admin, siteID, zipFixture(t, "vite"))
	if validated := h.validateDeployment(admin, siteID, deploymentID); validated.Status != http.StatusOK {
		t.Fatalf("validate: %s", validated)
	}
	// The ready release is not production yet.
	if root := h.siteGet("preview", "/"); root.Status != http.StatusNotFound {
		t.Fatalf("unpublished site root = %d", root.Status)
	}
	if active := h.activeDeployment(admin, siteID); active != "" {
		t.Fatalf("active before publish = %q", active)
	}

	// Issuing a preview requires a management credential.
	unauthenticated := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/deployments/"+deploymentID+"/preview", nil)
	if unauthenticated.Status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated preview issue = %d", unauthenticated.Status)
	}
	owner := h.newOwner("Preview Stranger")
	ownerToken := h.issueToken(owner, "sites:read").Token
	foreign := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/deployments/"+deploymentID+"/preview", nil, withToken(ownerToken))
	if foreign.Status != http.StatusNotFound {
		t.Fatalf("foreign preview issue = %d body=%s", foreign.Status, foreign)
	}

	issued := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/deployments/"+deploymentID+"/preview", nil, withToken(admin))
	if issued.Status != http.StatusOK {
		t.Fatalf("preview issue: status=%d body=%s", issued.Status, issued)
	}
	var link previewEnvelope
	issued.decode(t, &link)
	if !strings.Contains(link.PreviewURL, "/_platform/preview/") {
		t.Fatalf("preview URL = %q", link.PreviewURL)
	}
	parsed, err := url.Parse(link.PreviewURL)
	if err != nil {
		t.Fatal(err)
	}

	preview := h.request(http.MethodGet, host, parsed.Path, nil)
	if preview.Status != http.StatusOK {
		t.Fatalf("preview root: status=%d body=%s", preview.Status, preview)
	}
	credential := strings.Trim(strings.TrimPrefix(parsed.Path, "/_platform/preview/"), "/")
	if credential == "" || strings.Contains(h.logBuf.String(), credential) {
		t.Fatal("preview credential was recorded in the request log")
	}
	if !contains(preview.Body, `data-fixture="vite"`) {
		t.Fatalf("preview did not serve the new release: %s", preview)
	}
	if robots := preview.Header.Get("X-Robots-Tag"); !strings.Contains(robots, "noindex") {
		t.Fatalf("preview X-Robots-Tag = %q", robots)
	}
	if cache := preview.Header.Get("Cache-Control"); cache != "no-store" {
		t.Fatalf("preview Cache-Control = %q", cache)
	}
	if csp := preview.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") || strings.Contains(csp, "allow-same-origin") {
		t.Fatalf("preview must be an opaque sandbox: %q", csp)
	}

	// Preview clean URLs and assets work under the signed prefix.
	base := strings.TrimSuffix(parsed.Path, "/")
	if !contains(preview.Body, base+`/assets/index-2f3a4b5c.js"`) {
		t.Fatal("the Vite module must resolve to the preview release")
	}
	asset := h.request(http.MethodGet, host, base+"/assets/index-2f3a4b5c.js", nil, withHeader("Origin", "null"))
	if asset.Status != http.StatusOK || !contains(asset.Body, "vite") {
		t.Fatalf("preview asset: status=%d body=%s", asset.Status, asset)
	}
	if asset.Header.Get("Access-Control-Allow-Origin") != "*" || asset.Header.Get("Access-Control-Allow-Credentials") != "" {
		t.Fatal("the sandboxed module must load through credentialless CORS")
	}

	// A token is bound to its site host.
	otherSite := h.newSite(admin, "Other Preview", "other-preview")
	_ = otherSite
	crossSite := h.request(http.MethodGet, "other-preview.localhost", parsed.Path, nil)
	if crossSite.Status != http.StatusForbidden {
		t.Fatalf("cross-site preview = %d", crossSite.Status)
	}

	// Forged tokens and previews of non-materialized deployments are rejected.
	forged := h.request(http.MethodGet, host, "/_platform/preview/forged.token/", nil)
	if forged.Status != http.StatusForbidden {
		t.Fatalf("forged preview = %d", forged.Status)
	}
	pendingID := h.prepareAndUpload(admin, siteID, zipFixture(t, "plain"))
	pendingIssue := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/deployments/"+pendingID+"/preview", nil, withToken(admin))
	if pendingIssue.Status != http.StatusConflict {
		t.Fatalf("preview of pending deployment = %d body=%s", pendingIssue.Status, pendingIssue)
	}

	// Preview cannot be used for writes and did not publish the site.
	writeAttempt := h.request(http.MethodPost, host, parsed.Path, map[string]string{"x": "1"})
	if writeAttempt.Status != http.StatusNotFound {
		t.Fatalf("preview write attempt = %d", writeAttempt.Status)
	}
	if active := h.activeDeployment(admin, siteID); active != "" {
		t.Fatalf("preview published the site: %s", active)
	}

	// The capability expires.
	time.Sleep(2200 * time.Millisecond)
	expired := h.request(http.MethodGet, host, parsed.Path, nil)
	if expired.Status != http.StatusForbidden {
		t.Fatalf("expired preview = %d body=%s", expired.Status, expired)
	}
}
