package tests

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"testing"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/domain"
)

type fakeResolver struct {
	mu     sync.Mutex
	values map[string][]string
}

func (f *fakeResolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	values, ok := f.values[name]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	return values, nil
}

func (f *fakeResolver) set(name, value string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.values[name] = []string{value}
}

type fakeTLS struct {
	mu      sync.Mutex
	working map[string]bool
}

func (f *fakeTLS) Probe(ctx context.Context, hostname string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.working[hostname] {
		return nil
	}
	return fmt.Errorf("%w: certificate is not ready", domain.ErrTLS)
}

func (f *fakeTLS) enable(hostname string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.working[hostname] = true
}

func (h *harness) askAllowed(domain string) bool {
	h.t.Helper()
	return h.app.Domains.AskAllowed(context.Background(), domain)
}

func newDomainHarness(t *testing.T) (*harness, *fakeResolver, *fakeTLS) {
	t.Helper()
	resolver := &fakeResolver{values: map[string][]string{}}
	probe := &fakeTLS{working: map[string]bool{}}
	h := newHarnessWithOptions(t, app.Options{DomainResolver: resolver, DomainTLS: probe})
	return h, resolver, probe
}

// TestA006_01_DomainLifecycle proves add → verify → TLS → active, fail-closed
// ACME decisions and management separation.
func TestA006_01_DomainLifecycle(t *testing.T) {
	h, resolver, probe := newDomainHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Domain Site", "domain-site")
	depID := h.prepareAndUpload(admin, siteID, makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(`{"schema_version":1,"name":"Domain Site","public_dir":"public"}`)},
		{Name: "public/index.html", Body: []byte(`<!doctype html><h1>custom</h1>`)},
	}))
	if response := h.validateDeployment(admin, siteID, depID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, depID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}

	// Unknown host never resolves to a site and is not TLS-eligible.
	if response := h.request(http.MethodGet, "shop.example.com", "/", nil); response.Status != http.StatusNotFound {
		t.Fatalf("unknown custom host = %d", response.Status)
	}
	if h.askAllowed("example.com") {
		t.Fatal("unknown domain must not be TLS-eligible")
	}

	add := h.request(http.MethodPost, managementHost, "/management/v1/sites/"+siteID+"/domains",
		map[string]string{"hostname": "Shop.Example.COM"}, withToken(admin))
	if add.Status != http.StatusCreated {
		t.Fatalf("add domain: %s", add)
	}
	var added struct {
		Domain struct {
			Hostname string `json:"hostname"`
			Status   string `json:"status"`
			URL      string `json:"url"`
		} `json:"domain"`
		DNS struct {
			TXTName  string `json:"txt_name"`
			TXTValue string `json:"txt_value"`
		} `json:"dns"`
	}
	add.decode(t, &added)
	if added.Domain.Hostname != "shop.example.com" || added.Domain.Status != "pending_verification" || added.Domain.URL != "" {
		t.Fatalf("added domain = %+v", added)
	}
	if added.DNS.TXTName != "_mch.shop.example.com" || added.DNS.TXTValue == "" {
		t.Fatalf("dns instructions = %+v", added.DNS)
	}
	// Before verification the hostname is neither routable nor eligible.
	if h.askAllowed("shop.example.com") {
		t.Fatal("domain before verification must not be TLS-eligible")
	}

	// Wrong DNS value fails and is reflected in the state, not a fake success.
	verify := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/domains/shop.example.com/verify", nil, withToken(admin))
	if verify.Status != http.StatusUnprocessableEntity {
		t.Fatalf("verify without TXT = %d %s", verify.Status, verify)
	}
	list := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteID+"/domains", nil, withToken(admin))
	var listed struct {
		Items []struct {
			Status    string `json:"status"`
			LastError string `json:"last_error"`
		} `json:"items"`
	}
	list.decode(t, &listed)
	if len(listed.Items) != 1 || listed.Items[0].Status != "failed" || listed.Items[0].LastError == "" {
		t.Fatalf("domain state after failed verification = %+v", listed)
	}

	// Correct TXT verifies; TLS is still pending.
	resolver.set("_mch.shop.example.com", added.DNS.TXTValue)
	verify = h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/domains/shop.example.com/verify", nil, withToken(admin))
	if verify.Status != http.StatusOK {
		t.Fatalf("verify: %s", verify)
	}
	var verified struct {
		Domain struct {
			Status string `json:"status"`
		} `json:"domain"`
	}
	verify.decode(t, &verified)
	if verified.Domain.Status != "provisioning_tls" {
		t.Fatalf("status before TLS = %q", verified.Domain.Status)
	}
	if !h.askAllowed("shop.example.com") {
		t.Fatal("domain while provisioning must be TLS-eligible")
	}

	// Once TLS works the domain becomes active and routes the site.
	probe.enable("shop.example.com")
	verify = h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/domains/shop.example.com/verify", nil, withToken(admin))
	verify.decode(t, &verified)
	if verified.Domain.Status != "active" {
		t.Fatalf("status after TLS = %q", verified.Domain.Status)
	}
	page := h.request(http.MethodGet, "shop.example.com", "/", nil)
	if page.Status != http.StatusOK {
		t.Fatalf("custom domain page = %d", page.Status)
	}
	// The same content is available through the slug origin.
	slugPage := h.request(http.MethodGet, "domain-site.localhost", "/", nil)
	if slugPage.Status != http.StatusOK {
		t.Fatalf("slug origin = %d", slugPage.Status)
	}

	// An active domain is TLS-eligible (the in-process on-demand gate).
	if !h.askAllowed("shop.example.com") {
		t.Fatal("active domain must be TLS-eligible")
	}
	primary := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/domains/shop.example.com/primary", nil, withToken(admin))
	if primary.Status != http.StatusOK {
		t.Fatalf("primary: %s", primary)
	}
	remove := h.request(http.MethodDelete, managementHost,
		"/management/v1/sites/"+siteID+"/domains/shop.example.com", nil, withToken(admin))
	if remove.Status != http.StatusNoContent {
		t.Fatalf("remove: %d", remove.Status)
	}
	if h.askAllowed("shop.example.com") {
		t.Fatal("removed domain must no longer be TLS-eligible")
	}
	if page := h.request(http.MethodGet, "shop.example.com", "/", nil); page.Status != http.StatusNotFound {
		t.Fatalf("removed domain still routes: %d", page.Status)
	}
}

// TestA006_01_DomainIsolationAndValidation covers ownership and hostname rules.
func TestA006_01_DomainIsolationAndValidation(t *testing.T) {
	h, _, _ := newDomainHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Owner Domains", "owner-domains")

	foreign := h.newOwner("Domain Foreign")
	foreignToken := h.issueToken(foreign, "sites:read", "sites:write").Token
	if response := h.request(http.MethodPost, managementHost, "/management/v1/sites/"+siteID+"/domains",
		map[string]string{"hostname": "foreign.example.com"}, withToken(foreignToken)); response.Status != http.StatusNotFound {
		t.Fatalf("foreign add domain = %d", response.Status)
	}
	if response := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/domains", nil, withToken(foreignToken)); response.Status != http.StatusNotFound {
		t.Fatalf("foreign list domains = %d", response.Status)
	}

	for _, hostname := range []string{"", "localhost", "example", "http://example.com", "a b.example", "127.0.0.1", "shop.localhost"} {
		response := h.request(http.MethodPost, managementHost, "/management/v1/sites/"+siteID+"/domains",
			map[string]string{"hostname": hostname}, withToken(admin))
		if response.Status != http.StatusBadRequest {
			t.Fatalf("hostname %q accepted: %d %s", hostname, response.Status, response)
		}
	}
	// A domain is unique installation-wide.
	if response := h.request(http.MethodPost, managementHost, "/management/v1/sites/"+siteID+"/domains",
		map[string]string{"hostname": "unique.example.com"}, withToken(admin)); response.Status != http.StatusCreated {
		t.Fatalf("first add: %s", response)
	}
	other := h.newOwner("Other Owner")
	otherToken := h.issueToken(other, "sites:read", "sites:write").Token
	otherSite := h.newSite(otherToken, "Other Site", "other-site")
	if response := h.request(http.MethodPost, managementHost, "/management/v1/sites/"+otherSite+"/domains",
		map[string]string{"hostname": "unique.example.com"}, withToken(otherToken)); response.Status != http.StatusConflict {
		t.Fatalf("duplicate domain = %d", response.Status)
	}
}

// TestA006_02_LocalModeStaysUsable proves the local profile needs no domains.
func TestA006_02_LocalModeStaysUsable(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Local Site", "local-site")
	depID := h.prepareAndUpload(admin, siteID, makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(`{"schema_version":1,"name":"Local Site","public_dir":"public"}`)},
		{Name: "public/index.html", Body: []byte(`<!doctype html><h1>local</h1>`)},
	}))
	if response := h.validateDeployment(admin, siteID, depID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, depID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}
	if response := h.request(http.MethodGet, "local-site.localhost", "/", nil); response.Status != http.StatusOK {
		t.Fatalf("local slug origin = %d", response.Status)
	}
	if response := h.request(http.MethodGet, managementHost, "/healthz", nil); response.Status != http.StatusOK {
		t.Fatalf("management health = %d", response.Status)
	}
}
