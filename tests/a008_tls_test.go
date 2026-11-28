package tests

import (
	"context"
	"net/http"
	"testing"

	"mcp-hosting/internal/platform/config"
)

// TestA008_03_LocalProfileHasNoTLS proves the local profile (TLS_ENABLE=false,
// the default) constructs no certmagic integration: TLS is nil and no CA/issuer
// is ever built, preserving stage 001/002 behavior without DNS or TLS.
func TestA008_03_LocalProfileHasNoTLS(t *testing.T) {
	h := newHarness(t)
	if h.app.TLS != nil {
		t.Fatal("local profile (TLSEnable=false) must not build a certmagic integration")
	}
}

// TestA008_03_TLSEnabledBuildsInCoreIntegration proves that enabling the
// self-contained profile wires certmagic into the app and that the in-core gate
// composes the legitimate cert sources (management host, slug site, custom
// domain) rather than only the custom-domain registry.
func TestA008_03_TLSEnabledBuildsInCoreIntegration(t *testing.T) {
	h := newHarness(t, func(cfg *config.Config) {
		cfg.TLSEnable = true
		cfg.ACMEEmail = "ops@example.com"
	})
	if h.app.TLS == nil {
		t.Fatal("TLSEnable=true must build a certmagic integration")
	}
	ctx := context.Background()

	// Management host is a configured origin and must be cert-eligible.
	if !h.app.TLS.Allowed(ctx, "localhost") {
		t.Fatal("management host must be cert-eligible")
	}
	// An unknown hostname is denied (fail-closed, no registry entry).
	if h.app.TLS.Allowed(ctx, "unknown.example.com") {
		t.Fatal("unknown domain must be denied by the in-core gate")
	}

	// Any existing site is cert-eligible: its host always has something to serve
	// over TLS (the release, or the 404 page of an unpublished site). Without the
	// certificate the handshake would fail and the host would answer nothing.
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Cert Slug", "cert-slug")
	if !h.app.TLS.Allowed(ctx, "cert-slug.localhost") {
		t.Fatal("slug site must be cert-eligible to serve its 404 page before publishing")
	}
	depID := h.prepareAndUpload(admin, siteID, makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(`{"schema_version":1,"name":"Cert Slug","public_dir":"public"}`)},
		{Name: "public/index.html", Body: []byte(`<!doctype html><h1>cert</h1>`)},
	}))
	if response := h.validateDeployment(admin, siteID, depID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, depID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}
	if !h.app.TLS.Allowed(ctx, "cert-slug.localhost") {
		t.Fatal("slug site with an active deployment must be cert-eligible")
	}
}
