// Package tlsmagic wires certmagic into the platform (ADR-0030): a self-contained
// public TLS listener driven by the in-process domain registry, replacing the
// removed Caddy on-demand ask endpoint.
//
// The package owns exactly one responsibility: turning platform configuration and
// a fail-closed domain decision into a certmagic Config with a *tls.Config and an
// HTTP challenge/redirect handler. It does not know SQLite or the domain Store; the
// allow/deny decision is supplied by the caller (domain.AskAllowed) and only
// adapted to certmagic's DecisionFunc contract.
package tlsmagic

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/caddyserver/certmagic"
)

// Allowed decides whether on-demand issuance is permitted for hostname. Return
// true to allow, false to deny. It is the fail-closed gate: only verified,
// TLS-belongs-to-this-installation domains with an active release advance here.
type Allowed func(ctx context.Context, hostname string) bool

// Config configures the certmagic integration.
type Config struct {
	// StorageDir is the certmagic FileStorage directory (certificates, keys,
	// ACME account). Certificate private keys are written here.
	StorageDir string
	// Email is the ACME account contact email (may be empty for local CA).
	Email string
	// CA is the ACME directory URL.
	CA string
	// Issuer overrides the ACME issuer built from CA/Email. It is a test seam:
	// integration tests inject a minimal Issuer that issues a canned certificate
	// without contacting a real or local ACME CA. When set, HTTPHandler serves a
	// plain redirect (no ACME http-01 challenge handler is available).
	Issuer certmagic.Issuer
	// Allowed gates on-demand issuance; must not be nil when OnDemand is used.
	Allowed Allowed
	// HTTPHandle is the handler served for non-ACME traffic on the HTTP listener;
	// it is wrapped by the ACME http-01 challenge handler. Typically an HTTPS
	// redirect.
	HTTPHandle http.Handler
}

// Magic is a prepared certmagic integration.
type Magic struct {
	cfg   *certmagic.Config
	acme  *certmagic.ACMEIssuer
	cache *certmagic.Cache
	opts  Config
}

// New builds and validates the certmagic integration. It does not contact the CA
// or open sockets; those happen when the returned TLS config/HTTP handler are used.
func New(c Config) (*Magic, error) {
	if strings.TrimSpace(c.StorageDir) == "" {
		return nil, errors.New("tlsmagic: storage dir is required")
	}
	if c.Allowed == nil {
		return nil, errors.New("tlsmagic: Allowed decision func is required")
	}
	if strings.TrimSpace(c.CA) == "" {
		return nil, errors.New("tlsmagic: ACME CA is required")
	}

	// Build a dedicated certificate cache bound to this config, so renewal and
	// on-demand issuance always resolve the SAME storage/issuer rather than the
	// package-global default. The getter closes over cfg, which is assigned right
	// after New() binds the config to this cache (certmagic.New requires the
	// cache's GetConfigForCert to be present).
	var cfg *certmagic.Config
	cache := certmagic.NewCache(certmagic.CacheOptions{
		GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) {
			return cfg, nil
		},
	})
	cfg = certmagic.New(cache, certmagic.Config{
		Storage: &certmagic.FileStorage{Path: c.StorageDir},
		OnDemand: &certmagic.OnDemandConfig{
			DecisionFunc: func(ctx context.Context, name string) error {
				// Fail-closed: an anything-but-explicitly-allowed name is denied
				// before certmagic issues an ACME request.
				if c.Allowed(ctx, name) {
					return nil
				}
				return fmt.Errorf("tlsmagic: on-demand TLS not allowed for %q", name)
			},
		},
	})

	var issuer certmagic.Issuer
	var acme *certmagic.ACMEIssuer
	if c.Issuer != nil {
		issuer = c.Issuer
	} else {
		acme = certmagic.NewACMEIssuer(cfg, certmagic.ACMEIssuer{
			CA:     c.CA,
			Email:  c.Email,
			Agreed: true,
		})
		issuer = acme
	}
	cfg.Issuers = []certmagic.Issuer{issuer}

	return &Magic{cfg: cfg, acme: acme, cache: cache, opts: c}, nil
}

// TLSConfig returns a *tls.Config whose GetCertificate serves and obtains
// certificates through certmagic on demand.
func (m *Magic) TLSConfig() *tls.Config {
	return m.cfg.TLSConfig()
}

// HTTPHandler returns the handler for the public HTTP listener: it serves the
// ACME http-01 challenge and passes everything else to the configured HTTPHandle
// (the HTTPS redirect). With a non-ACME issuer it is a plain redirect.
func (m *Magic) HTTPHandler() http.Handler {
	redirect := m.opts.HTTPHandle
	if redirect == nil {
		redirect = http.HandlerFunc(httpsRedirect)
	}
	if m.acme == nil {
		return redirect
	}
	return m.acme.HTTPChallengeHandler(redirect)
}

// HTTPSRedirect returns a standalone HTTP→HTTPS redirect handler (used when the
// HTTP listener is wired independently of the challenge handler).
func (m *Magic) HTTPSRedirect() http.Handler {
	return http.HandlerFunc(httpsRedirect)
}

// Config exposes the underlying certmagic configuration for maintenance actions
// (e.g. revocation, cache inspection) without leaking storage.
func (m *Magic) Config() *certmagic.Config { return m.cfg }

// Allowed reports whether on-demand issuance is permitted for hostname, using
// exactly the decision function wired into the DecisionFunc gate. It is the
// single fail-closed predicate that callers (and tests) may invoke directly.
func (m *Magic) Allowed(ctx context.Context, hostname string) bool {
	return m.opts.Allowed(ctx, hostname)
}

// Stop shuts down the certificate cache (maintenance goroutine and locks), so
// another process can take over on the same storage. Call it on graceful shutdown.
func (m *Magic) Stop() {
	if m.cache != nil {
		m.cache.Stop()
	}
}

func httpsRedirect(w http.ResponseWriter, r *http.Request) {
	toURL := "https://" + hostOnly(r.Host) + r.URL.RequestURI()
	w.Header().Set("Connection", "close")
	http.Redirect(w, r, toURL, http.StatusMovedPermanently)
}

// hostOnly strips the port from a host:port value, mirroring certmagic's own
// redirect helper.
func hostOnly(hostport string) string {
	if i := strings.LastIndex(hostport, ":"); i >= 0 {
		// Only strip when it looks like host:port rather than a bare IPv6 host.
		if !strings.Contains(hostport[i:], "]") {
			return hostport[:i]
		}
	}
	return hostport
}
