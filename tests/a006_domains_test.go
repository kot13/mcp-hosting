package tests

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/config"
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

// certAllowed reports the composed on-demand TLS decision the server uses.
func (h *harness) certAllowed(hostname string) bool {
	h.t.Helper()
	return h.app.CertAllowed(context.Background(), hostname)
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
	// One site, one domain: the slug host is retired once the custom domain
	// serves. It answers with a permanent redirect to the site's address (so
	// visitors and search engines follow it), keeping path and query, and no
	// certificate is issued for it any more.
	slugPage := h.getNoRedirect("domain-site.localhost", "/pricing?ref=old")
	if slugPage.Status != http.StatusMovedPermanently {
		t.Fatalf("slug origin after activation = %d, want 301", slugPage.Status)
	}
	if location := slugPage.Header.Get("Location"); location != "http://shop.example.com:8080/pricing?ref=old" {
		t.Fatalf("redirect Location = %q", location)
	}
	// A 301 on a write would be replayed by browsers as GET and lose the body,
	// so only safe methods are redirected; the body names the real address.
	post := h.sendNoRedirect(http.MethodPost, "domain-site.localhost", "/_forms/v1/contact")
	if post.Status != http.StatusNotFound {
		t.Fatalf("POST to retired host = %d, want 404", post.Status)
	}
	if !strings.Contains(post.String(), "shop.example.com") {
		t.Fatalf("POST rejection does not name the moved address: %s", post)
	}
	// The redirect is only reachable over TLS, so the retired host must still be
	// cert-eligible: without a certificate the handshake fails before the 301
	// and the address answers nothing at all (regression in 0.1.3).
	if !h.certAllowed("domain-site.localhost") {
		t.Fatal("retired slug host must stay cert-eligible to serve its redirect")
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
	// With the custom domain gone the site is served under its slug host again.
	if page := h.request(http.MethodGet, "domain-site.localhost", "/", nil); page.Status != http.StatusOK {
		t.Fatalf("slug origin after removal = %d", page.Status)
	}
}

// TestA006_01_UnpublishedSiteHostServes404Page proves a <slug>.<base> host needs a
// certificate even before the site is published: without TLS the handshake
// fails and the address answers nothing at all, instead of the 404 page that
// every visitor of a mistyped or unfinished site URL should see.
func TestA006_01_UnpublishedSiteHostServes404Page(t *testing.T) {
	h := newHarness(t, func(cfg *config.Config) { cfg.TLSEnable = true; cfg.ACMEEmail = "ops@example.com" })
	admin := h.bootstrapAdmin()
	// A site that exists but has no active release.
	h.newSite(admin, "Unpublished", "unpublished-site")
	if page := h.sendNoRedirectWithHeaders(http.MethodGet, "unpublished-site.localhost", "/",
		map[string]string{"Accept": "text/html"}); page.Status != http.StatusNotFound {
		t.Fatalf("unpublished site page = %d", page.Status)
	}
	// A slug that never existed behaves the same way.
	unknown := h.sendNoRedirectWithHeaders(http.MethodGet, "asdasdasd.localhost", "/",
		map[string]string{"Accept": "text/html"})
	if unknown.Status != http.StatusNotFound {
		t.Fatalf("unknown slug page = %d", unknown.Status)
	}
	if !strings.HasPrefix(unknown.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("unknown slug content type = %q", unknown.Header.Get("Content-Type"))
	}
	// Certificates: an existing site is eligible even unpublished (its host has
	// a page to show), an unknown slug is not (it must not trigger ACME).
	if !h.certAllowed("unpublished-site.localhost") {
		t.Fatal("published-less site host must be cert-eligible to serve its 404 page")
	}
	if h.certAllowed("asdasdasd.localhost") {
		t.Fatal("unknown slug must not be cert-eligible")
	}
}

// TestA006_01_VanityHostCannotBeRegistered proves a site cannot claim the
// platform's own hostnames: a slug "demo" would make <site>.localhost the
// management origin of the whole installation.
func TestA006_01_VanityHostCannotBeRegistered(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Protected", "protected-site")
	for _, host := range []string{"localhost", "demo.localhost", "sub.demo.localhost"} {
		response := h.request(http.MethodPost, managementHost, "/management/v1/sites/"+siteID+"/domains",
			map[string]string{"hostname": host}, withToken(admin))
		if response.Status != http.StatusBadRequest {
			t.Fatalf("domain %q = %d %s, want 400", host, response.Status, response)
		}
	}
}

// TestA006_01_UnknownHostServesPage proves a host that is not a site answers with
// a human-readable 404 page, not a JSON API error: visitors and crawlers land on
// these URLs, and an API envelope is indistinguishable from a broken site.
func TestA006_01_UnknownHostServesPage(t *testing.T) {
	h := newHarness(t)
	for _, victim := range []string{"evil.example.com", "talumi.ru"} {
		page := h.sendNoRedirectWithHeaders(http.MethodGet, victim, "/pricing",
			map[string]string{"Accept": "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"})
		if page.Status != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", victim, page.Status)
		}
		contentType := page.Header.Get("Content-Type")
		if !strings.HasPrefix(contentType, "text/html") {
			t.Fatalf("%s: content type = %q, want text/html", victim, contentType)
		}
		if strings.Contains(page.String(), `"error"`) {
			t.Fatalf("%s: leaked an API error envelope: %s", victim, page)
		}
		if !strings.Contains(page.String(), "404") {
			t.Fatalf("%s: page does not mention 404: %s", victim, page)
		}
	}
	// Management must stay an API surface: the same 404 there is JSON, because it
	// is consumed by clients, not browsers.
	api := h.request(http.MethodGet, managementHost, "/management/v1/nope", nil,
		withHeader("Accept", "application/json"))
	if api.Status != http.StatusNotFound || api.errorCode() != "not_found" {
		t.Fatalf("management 404 = %d %s", api.Status, api)
	}
}

// TestA006_01_OneActiveCustomDomainPerSite proves a second custom domain cannot
// take over a site that is already served on one: extra attachments stay
// verified/provisioning_tls so a migration never serves two domains at once.
func TestA006_01_OneActiveCustomDomainPerSite(t *testing.T) {
	h, resolver, probe := newDomainHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Single Domain", "single-domain")
	depID := h.prepareAndUpload(admin, siteID, makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(`{"schema_version":1,"name":"Single Domain","public_dir":"public"}`)},
		{Name: "public/index.html", Body: []byte(`<!doctype html><h1>single</h1>`)},
	}))
	if response := h.validateDeployment(admin, siteID, depID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, depID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}
	addAndVerify := func(host string) struct {
		Status    string `json:"status"`
		LastError string `json:"last_error"`
	} {
		t.Helper()
		added := h.request(http.MethodPost, managementHost, "/management/v1/sites/"+siteID+"/domains",
			map[string]string{"hostname": host}, withToken(admin))
		if added.Status != http.StatusCreated {
			t.Fatalf("add %s: %s", host, added)
		}
		var envelope struct {
			DNS struct {
				TXTName  string `json:"txt_name"`
				TXTValue string `json:"txt_value"`
			} `json:"dns"`
		}
		added.decode(t, &envelope)
		resolver.set(envelope.DNS.TXTName, envelope.DNS.TXTValue)
		probe.enable(host)
		verified := h.request(http.MethodPost, managementHost,
			"/management/v1/sites/"+siteID+"/domains/"+host+"/verify", nil, withToken(admin))
		if verified.Status != http.StatusOK {
			t.Fatalf("verify %s: %s", host, verified)
		}
		var out struct {
			Domain struct {
				Status    string `json:"status"`
				LastError string `json:"last_error"`
			} `json:"domain"`
		}
		verified.decode(t, &out)
		return out.Domain
	}

	if first := addAndVerify("one.example.com"); first.Status != "active" {
		t.Fatalf("first domain status = %q", first.Status)
	}
	second := addAndVerify("two.example.com")
	if second.Status != "provisioning_tls" {
		t.Fatalf("second domain status = %q, want provisioning_tls", second.Status)
	}
	if !strings.Contains(second.LastError, "one.example.com") {
		t.Fatalf("second domain last_error does not name the active domain: %q", second.LastError)
	}
	// The active domain keeps routing; the newcomer does not.
	if page := h.request(http.MethodGet, "one.example.com", "/", nil); page.Status != http.StatusOK {
		t.Fatalf("active domain page = %d", page.Status)
	}
	if page := h.getNoRedirect("two.example.com", "/"); page.Status != http.StatusNotFound {
		t.Fatalf("pending domain served a page: %d", page.Status)
	}
	// The canonical URL names the active domain only.
	site := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteID, nil, withToken(admin))
	var envelope struct {
		Site struct {
			PotentialURL string `json:"potential_url"`
		} `json:"site"`
	}
	site.decode(t, &envelope)
	if !strings.Contains(envelope.Site.PotentialURL, "one.example.com") || strings.Contains(envelope.Site.PotentialURL, "single-domain") {
		t.Fatalf("potential_url = %q, want the custom domain", envelope.Site.PotentialURL)
	}

	// Removing the active domain hands the site back to the slug host; only
	// then may the stand-by domain be verified into active.
	if response := h.request(http.MethodDelete, managementHost,
		"/management/v1/sites/"+siteID+"/domains/one.example.com", nil, withToken(admin)); response.Status != http.StatusNoContent {
		t.Fatalf("remove active: %s", response)
	}
	if page := h.request(http.MethodGet, "single-domain.localhost", "/", nil); page.Status != http.StatusOK {
		t.Fatalf("slug host after removal = %d", page.Status)
	}
	takeover := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/domains/two.example.com/verify", nil, withToken(admin))
	var taken struct {
		Domain struct {
			Status string `json:"status"`
		} `json:"domain"`
	}
	takeover.decode(t, &taken)
	if taken.Domain.Status != "active" {
		t.Fatalf("stand-by domain status after takeover verify = %q", taken.Domain.Status)
	}
	if page := h.request(http.MethodGet, "two.example.com", "/", nil); page.Status != http.StatusOK {
		t.Fatalf("taken-over domain page = %d", page.Status)
	}
	if page := h.getNoRedirect("single-domain.localhost", "/"); page.Status != http.StatusMovedPermanently ||
		page.Header.Get("Location") != "http://two.example.com:8080/" {
		t.Fatalf("slug host after takeover = %d %q", page.Status, page.Header.Get("Location"))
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
