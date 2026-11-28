package tests

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/platform/domain"
)

// tlsTerminator models the production topology: a public hostname on :443
// presents a valid certificate and forwards the request to the core with the
// Host header preserved. The core answers through its real handler, so custom
// host routing is exercised end to end without DNS.
type tlsTerminator struct {
	core   *httptest.Server
	server *httptest.Server
	host   string
	port   int
	pool   *x509.CertPool
}

func newTLSTerminator(t *testing.T, core *httptest.Server) *tlsTerminator {
	t.Helper()
	term := &tlsTerminator{core: core}
	term.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream := fmt.Sprintf("http://%s/", strings.TrimPrefix(term.core.URL, "http://"))
		request, err := http.NewRequestWithContext(r.Context(), r.Method, upstream, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		// A TLS terminator forwards the original Host; only the scheme changes.
		request.Host = r.Host
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = response.Body.Close() }()
		for key, values := range response.Header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, response.Body)
	}))
	t.Cleanup(term.server.Close)
	term.pool = x509.NewCertPool()
	term.pool.AddCert(term.server.Certificate())
	term.host, term.port = splitURL(t, term.server.URL)
	return term
}

func splitURL(t *testing.T, rawURL string) (string, int) {
	t.Helper()
	withoutScheme := strings.TrimPrefix(strings.TrimPrefix(rawURL, "https://"), "http://")
	host, portText, err := net.SplitHostPort(withoutScheme)
	if err != nil {
		t.Fatalf("split %q: %v", rawURL, err)
	}
	var port int
	if _, err := fmt.Sscanf(portText, "%d", &port); err != nil {
		t.Fatalf("parse port %q: %v", portText, err)
	}
	return host, port
}

// recordingProbe runs the real HTTPS probe and keeps the failure reason so the
// reported last_error can be asserted, not just the status.
type recordingProbe struct {
	probe   domain.HTTPSTLSProbe
	lastErr atomic.Pointer[string]
	calls   atomic.Int64
}

func newRecordingProbe(pool *x509.CertPool, port int) *recordingProbe {
	return &recordingProbe{probe: domain.HTTPSTLSProbe{Timeout: 3 * time.Second, Port: port, RootCAs: pool}}
}

func (p *recordingProbe) Probe(ctx context.Context, hostname string) error {
	p.calls.Add(1)
	err := p.probe.Probe(ctx, hostname)
	reason := ""
	if err != nil {
		reason = err.Error()
	}
	p.lastErr.Store(&reason)
	return err
}

// TestA011_TLSValidButSite404IsActive is the regression for the talumi.ru
// report: the certificate is already valid on :443, but / answers HTTP 404
// "site is not published" because the domain is not active yet. Activation must
// follow the handshake and certificate, never the reachability of a route that
// is only enabled by activation itself.
func TestA011_TLSValidButSite404IsActive(t *testing.T) {
	probe := newRecordingProbe(nil, 0) // port filled in after the stack starts
	resolver := &fakeResolver{values: map[string][]string{}}
	h := newHarnessWithOptions(t, app.Options{DomainResolver: resolver, DomainTLS: probe}, func(cfg *config.Config) {
		// The site is reached over HTTPS; default ports keep generated URLs free
		// of a :443 suffix, matching production.
		cfg.PublicScheme = "https"
		cfg.PublicPort = 443
	})
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "TLS Custom", "tls-custom")
	depID := h.prepareAndUpload(admin, siteID, makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(`{"schema_version":1,"name":"TLS Custom","public_dir":"public"}`)},
		{Name: "public/index.html", Body: []byte(`<!doctype html><h1>custom landing</h1>`)},
	}))
	if response := h.validateDeployment(admin, siteID, depID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, depID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}

	term := newTLSTerminator(t, h.server)
	// The registry accepts DNS names only; production uses a real hostname such
	// as talumi.ru, here aliased to the local terminator address.
	const customHost = "talumi.example.com"
	probe.probe.Port = term.port
	probe.probe.RootCAs = term.pool
	probe.probe.DialAddress = net.JoinHostPort(term.host, fmt.Sprint(term.port))

	added := h.request(http.MethodPost, managementHost, "/management/v1/sites/"+siteID+"/domains",
		map[string]string{"hostname": customHost}, withToken(admin))
	if added.Status != http.StatusCreated && added.Status != http.StatusOK {
		t.Fatalf("add domain: %s", added)
	}
	var addEnvelope struct {
		DNS struct {
			TXTName  string `json:"txt_name"`
			TXTValue string `json:"txt_value"`
		} `json:"dns"`
	}
	added.decode(t, &addEnvelope)
	resolver.set(addEnvelope.DNS.TXTName, addEnvelope.DNS.TXTValue)

	// Baseline: the certificate is valid and trusted, yet the site is not
	// reachable on the custom host before activation (the production 404).
	before := customGet(t, term, customHost)
	if before.StatusCode != http.StatusNotFound {
		t.Fatalf("pre-activation request on %s = %d, want 404", customHost, before.StatusCode)
	}

	verify := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/domains/"+customHost+"/verify", nil, withToken(admin))
	if verify.Status != http.StatusOK {
		t.Fatalf("verify: %s", verify)
	}
	var verifyEnvelope struct {
		Domain struct {
			Status    string `json:"status"`
			LastError string `json:"last_error"`
			URL       string `json:"url"`
		} `json:"domain"`
	}
	verify.decode(t, &verifyEnvelope)
	if verifyEnvelope.Domain.Status != "active" {
		t.Fatalf("domain status = %q (last_error=%q), want active: a valid certificate must be enough",
			verifyEnvelope.Domain.Status, verifyEnvelope.Domain.LastError)
	}
	if reason := *probe.lastErr.Load(); reason != "" {
		t.Fatalf("probe reported %q although the certificate is valid", reason)
	}
	if verifyEnvelope.Domain.URL != "https://"+customHost {
		t.Fatalf("active domain url = %q", verifyEnvelope.Domain.URL)
	}

	// Routing picks up the binding without a restart and serves the release.
	after := customGet(t, term, customHost)
	if after.StatusCode != http.StatusOK {
		t.Fatalf("post-activation request on %s = %d", customHost, after.StatusCode)
	}
	if !strings.Contains(after.Body, "custom landing") {
		t.Fatalf("post-activation body = %q", after.Body)
	}
	if !h.askAllowed(customHost) {
		t.Fatal("active domain must stay TLS-eligible")
	}

	// The transition is persisted, not just reported.
	list := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteID+"/domains", nil, withToken(admin))
	var listed struct {
		Items []struct {
			Hostname  string `json:"hostname"`
			Status    string `json:"status"`
			LastError string `json:"last_error"`
		} `json:"items"`
	}
	list.decode(t, &listed)
	if len(listed.Items) != 1 || listed.Items[0].Status != "active" || listed.Items[0].LastError != "" {
		t.Fatalf("stored domain = %+v", listed.Items)
	}

	// A repeat verification is idempotent and stays active.
	again := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/domains/"+customHost+"/verify", nil, withToken(admin))
	if again.Status != http.StatusOK {
		t.Fatalf("second verify: %s", again)
	}
	again.decode(t, &verifyEnvelope)
	if verifyEnvelope.Domain.Status != "active" {
		t.Fatalf("second verify status = %q", verifyEnvelope.Domain.Status)
	}

	// The site now lives on talumi.ru only: the slug host is retired for both
	// routing and certificate issuance, so one site has exactly one domain.
	if page := h.getNoRedirect("tls-custom.localhost", "/"); page.Status != http.StatusMovedPermanently ||
		page.Header.Get("Location") != "https://talumi.example.com/" {
		t.Fatalf("slug host after activation = %d %q", page.Status, page.Header.Get("Location"))
	}
	if h.app.TLS != nil && h.app.TLS.Allowed(context.Background(), "tls-custom.localhost") {
		t.Fatal("in-core TLS gate must not issue for the retired slug host")
	}
	// Remove the custom domain: the site falls back to its slug host.
	if response := h.request(http.MethodDelete, managementHost,
		"/management/v1/sites/"+siteID+"/domains/"+customHost, nil, withToken(admin)); response.Status != http.StatusNoContent {
		t.Fatalf("remove domain: %s", response)
	}
	if page := h.request(http.MethodGet, "tls-custom.localhost", "/", nil); page.Status != http.StatusOK {
		t.Fatalf("slug host after removal = %d, want 200", page.Status)
	}
	if page := customGet(t, term, customHost); page.StatusCode != http.StatusNotFound {
		t.Fatalf("removed custom domain = %d, want 404", page.StatusCode)
	}
}

type customResponse struct {
	StatusCode int
	Body       string
}

// customGet performs a real HTTPS request to the custom hostname the way a
// browser would: TLS with SNI = hostname, certificate verified against the
// terminator's CA. Tests have no DNS, so the dial is aliased to the terminator.
func customGet(t *testing.T, term *tlsTerminator, hostname string) customResponse {
	t.Helper()
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	upstream := net.JoinHostPort(term.host, fmt.Sprint(term.port))
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, upstream)
			},
			TLSClientConfig: &tls.Config{RootCAs: term.pool, ServerName: hostname, MinVersion: tls.VersionTLS12},
		},
	}
	request, err := http.NewRequest(http.MethodGet, "https://"+hostname+"/", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("https request to %s: %v", hostname, err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return customResponse{StatusCode: response.StatusCode, Body: string(body)}
}
