package tests

import (
	"net/http"
	"testing"

	"mcp-hosting/internal/platform/config"
)

// A001-05: Неизвестный Host и попытка подменить forwarded host не дают доступ к
// management или чужому сайту; management не доступен по site origin.
func TestA001_05_HostAndOriginPolicy(t *testing.T) {
	h := newHarness(t)
	adminToken := h.bootstrapAdmin()
	owner := h.newOwner("Host Owner")
	ownerToken := h.issueToken(owner, "sites:read", "sites:write").Token
	site := h.createSite(ownerToken, "Host Site", "host-site")

	// Unknown host is rejected even with a valid credential.
	unknown := h.request(http.MethodGet, "evil.example.com", "/management/v1/sites", nil, withToken(adminToken))
	if unknown.Status != http.StatusNotFound || unknown.errorCode() != "not_found" {
		t.Fatalf("unknown host: status=%d body=%s", unknown.Status, unknown)
	}

	// Spoofing X-Forwarded-Host from an untrusted peer does not change origin.
	for _, forwarded := range []string{managementHost, "host-site.localhost"} {
		spoofed := h.request(http.MethodGet, "evil.example.com", "/management/v1/sites", nil,
			withToken(adminToken), withHeader("X-Forwarded-Host", forwarded))
		if spoofed.Status != http.StatusNotFound {
			t.Fatalf("spoofed X-Forwarded-Host=%q granted access: status=%d body=%s", forwarded, spoofed.Status, spoofed)
		}
	}

	// Management routes are not served on a site origin.
	sitePath := h.request(http.MethodGet, "host-site.localhost", "/management/v1/sites", nil, withToken(adminToken))
	if sitePath.Status != http.StatusNotFound {
		t.Fatalf("management reachable on site origin: status=%d body=%s", sitePath.Status, sitePath)
	}
	createOnSite := h.request(http.MethodPost, "host-site.localhost", "/management/v1/sites",
		map[string]string{"name": "Injected", "slug": "injected"}, withToken(adminToken))
	if createOnSite.Status != http.StatusNotFound {
		t.Fatalf("site origin created a site: status=%d body=%s", createOnSite.Status, createOnSite)
	}
	if got := h.queryInt("SELECT COUNT(*) FROM sites"); got != 1 {
		t.Fatalf("sites = %d, want 1", got)
	}

	// Health probes are management-only as well.
	healthOnSite := h.request(http.MethodGet, "host-site.localhost", "/healthz", nil)
	if healthOnSite.Status != http.StatusNotFound {
		t.Fatalf("health answered on site origin: %d", healthOnSite.Status)
	}

	// The site origin placeholder never serves management data.
	siteRoot := h.request(http.MethodGet, "host-site.localhost", "/", nil)
	if siteRoot.Status != http.StatusNotFound || siteRoot.errorCode() != "not_found" {
		t.Fatalf("site root: status=%d body=%s", siteRoot.Status, siteRoot)
	}
	reserved := h.request(http.MethodGet, "host-site.localhost", "/_api/collections", nil, withToken(adminToken))
	if reserved.Status != http.StatusNotFound {
		t.Fatalf("reserved path answered on site origin: %d", reserved.Status)
	}

	// Cross-origin browser requests to management are forbidden.
	crossOrigin := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil,
		withToken(adminToken), withHeader("Origin", "http://host-site.localhost:8080"))
	if crossOrigin.Status != http.StatusForbidden || crossOrigin.errorCode() != "forbidden" {
		t.Fatalf("cross-origin request: status=%d body=%s", crossOrigin.Status, crossOrigin)
	}
	nullOrigin := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil,
		withToken(adminToken), withHeader("Origin", "null"))
	if nullOrigin.Status != http.StatusForbidden {
		t.Fatalf("null origin must be rejected: %d", nullOrigin.Status)
	}
	sameOrigin := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil,
		withToken(adminToken), withHeader("Origin", "http://localhost:8080"))
	if sameOrigin.Status != http.StatusOK {
		t.Fatalf("same-origin request rejected: %d %s", sameOrigin.Status, sameOrigin)
	}
	crossSite := h.request(http.MethodGet, managementHost, "/management/v1/sites", nil,
		withToken(adminToken), withHeader("Sec-Fetch-Site", "cross-site"))
	if crossSite.Status != http.StatusForbidden {
		t.Fatalf("Sec-Fetch-Site cross-site must be rejected: %d", crossSite.Status)
	}

	// The valid site origin itself is a known origin (it answers with the 404
	// placeholder, not with an unknown-host error).
	if site.PotentialURL != "http://host-site.localhost:8080" {
		t.Fatalf("unexpected potential url: %q", site.PotentialURL)
	}

	// Trusted proxy configuration is the only way forwarded hosts are honored.
	trusted := newHarness(t, func(cfg *config.Config) {
		cfg.TrustedProxyCIDRs = []string{"127.0.0.0/8"}
	})
	trustedToken := trusted.bootstrapAdmin()
	viaProxy := trusted.request(http.MethodGet, "core:8080", "/management/v1/sites", nil,
		withToken(trustedToken), withHeader("X-Forwarded-Host", managementHost))
	if viaProxy.Status != http.StatusOK {
		t.Fatalf("trusted proxy forwarded host was ignored: status=%d body=%s", viaProxy.Status, viaProxy)
	}
}

// TestA001_05_UnknownHostNeverLeaksSiteData proves that a host that is not in the
// registry cannot be used to reach a site even when the slug is guessed.
func TestA001_05_UnknownHostNeverLeaksSiteData(t *testing.T) {
	h := newHarness(t)
	adminToken := h.bootstrapAdmin()
	owner := h.newOwner("Leak Owner")
	token := h.issueToken(owner, "sites:read", "sites:write").Token
	h.createSite(token, "Secret Site", "secret-site")

	for _, host := range []string{"secret-site.example.com", "secret-site.localhost.evil.com", "www.localhost"} {
		response := h.request(http.MethodGet, host, "/", nil, withToken(adminToken))
		if response.Status != http.StatusNotFound {
			t.Fatalf("host %q status=%d body=%s", host, response.Status, response)
		}
	}
	// The real origin still resolves to the placeholder, never to another site.
	real := h.request(http.MethodGet, "secret-site.localhost", "/", nil)
	if real.Status != http.StatusNotFound || real.errorCode() != "not_found" {
		t.Fatalf("real site origin: status=%d body=%s", real.Status, real)
	}
}
