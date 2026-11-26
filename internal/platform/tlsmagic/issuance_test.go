package tlsmagic

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/caddyserver/certmagic"
)

// fakeIssuer is a minimal certmagic.Issuer for flow-level integration tests. It
// records whether issuance was requested and returns a placeholder certificate so
// the obtain path can run without a real or local ACME CA (matching certmagic's
// own test convention). The obtain/renew bookkeeping does not parse the returned
// PEM, so placeholder contents are sufficient to observe the gate.
type fakeIssuer struct {
	key     string
	issued  int
	certPEM []byte
}

func (f *fakeIssuer) IssuerKey() string { return f.key }

func (f *fakeIssuer) Issue(_ context.Context, _ *x509.CertificateRequest) (*certmagic.IssuedCertificate, error) {
	f.issued++
	return &certmagic.IssuedCertificate{Certificate: f.certPEM}, nil
}

func newResponseRecorder() *httptest.ResponseRecorder {
	return httptest.NewRecorder()
}

func httpRequestWithChallengePath() *http.Request {
	return httptest.NewRequest(http.MethodGet, "http://example.com/.well-known/acme-challenge/tok", nil)
}

func panicCaught(fn func()) (panicked bool) {
	defer func() {
		if recover() != nil {
			panicked = true
		}
	}()
	fn()
	return false
}

// TestIssuanceFailClosedAndGateOpens proves the end-to-end on-demand gate (ADR-0030):
// a denied SNI never consults the issuer (zero issuance), while an allowed SNI
// opens the gate and does. This is the security-critical property the removed
// Caddy ask endpoint used to enforce over HTTP; it is now in-process.
//
// The allowed-SNI assertion observes that the issuer was consulted ("certificate
// obtained successfully"); the subsequent failure to *serve* the placeholder PEM
// (no real CA signed it) is expected and outside this test's scope, which is the
// gate, not full handshake completion. A real/local ACME CA covers serving in
// A008-01.
func TestIssuanceFailClosedAndGateOpens(t *testing.T) {
	issuer := &fakeIssuer{key: "test", certPEM: []byte("placeholder")}

	m, err := New(Config{
		StorageDir: t.TempDir(),
		CA:         "https://ca.example/directory",
		Issuer:     issuer,
		Allowed: func(_ context.Context, name string) bool {
			return name == "allowed.example.com"
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tlsCfg := m.TLSConfig()

	// Denied SNI: DecisionFunc returns an error before any issuance.
	if _, err := tlsCfg.GetCertificate(&tls.ClientHelloInfo{ServerName: "denied.example.com"}); err == nil {
		t.Fatal("denied SNI must fail the handshake")
	}
	if issuer.issued != 0 {
		t.Fatalf("denied SNI consulted the issuer %d times", issuer.issued)
	}

	// Allowed SNI: the gate opens; the issuer is consulted (issuance attempt).
	// The placeholder PEM may make the bookkeeping step fail afterward, but the
	// issuer being contacted is the assertion we care about here.
	_, _ = tlsCfg.GetCertificate(&tls.ClientHelloInfo{ServerName: "allowed.example.com"})
	if issuer.issued != 1 {
		t.Fatalf("allowed SNI must consult the issuer exactly once, got %d", issuer.issued)
	}
}

// TestIssuerSeamReplacesACME proves a custom Issuer disables the ACME http-01
// challenge handler (HTTPHandler falls back to a plain redirect) while still
// producing a usable TLS config.
func TestIssuerSeamReplacesACME(t *testing.T) {
	m, err := New(Config{
		StorageDir: t.TempDir(),
		CA:         "https://ca.example/directory",
		Issuer:     &fakeIssuer{key: "test", certPEM: []byte("placeholder")},
		Allowed:    func(context.Context, string) bool { return true },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if m.acme != nil {
		t.Fatal("a non-ACME issuer must not leave an ACME issuer configured")
	}
	// HTTPHandler must still be non-nil (plain redirect fallback).
	if h := m.HTTPHandler(); h == nil {
		t.Fatal("HTTPHandler must not be nil with a non-ACME issuer")
	}
}

// TestDefaultACMEIssuerUsesNewACMEIssuer is a regression for a P1 defect where the
// ACME issuer was built with a raw struct literal, leaving its internal config
// pointer nil and panicking on the first real Issue ("missing config pointer (must
// use NewACMEIssuer)"). It asserts the default path builds a valid *ACMEIssuer
// through certmagic.NewACMEIssuer — the config pointer is non-nil — and that the
// underlying issuers slice points at that same properly-wired issuer.
func TestDefaultACMEIssuerUsesNewACMEIssuer(t *testing.T) {
	m, err := New(Config{
		StorageDir: t.TempDir(),
		CA:         "https://ca.example/directory",
		Email:      "ops@example.com",
		Allowed:    func(context.Context, string) bool { return true },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if m.acme == nil {
		t.Fatal("default issuer must be an ACME issuer")
	}
	if m.cache == nil {
		t.Fatal("a dedicated cache must be wired for correct renewal")
	}
	issuers := m.cfg.Issuers
	if len(issuers) != 1 {
		t.Fatalf("expected exactly one issuer, got %d", len(issuers))
	}
	acmeFromConfig, ok := issuers[0].(*certmagic.ACMEIssuer)
	if !ok {
		t.Fatalf("issuer in config is %T, want *certmagic.ACMEIssuer", issuers[0])
	}
	if acmeFromConfig != m.acme {
		t.Fatal("config issuer and Magic.acme must be the same wired instance")
	}
	// A challenge-looking request must not panic on a nil config pointer. With no
	// locally-initiated challenge, a well-wired issuer returns false (no panic).
	rec := newResponseRecorder()
	req := httpRequestWithChallengePath()
	if panicCaught(func() { m.acme.HandleHTTPChallenge(rec, req) }) {
		t.Fatal("HandleHTTPChallenge panicked: issuer was not wired via NewACMEIssuer")
	}
}
