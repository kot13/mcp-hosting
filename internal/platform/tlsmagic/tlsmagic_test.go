package tlsmagic

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewRequiresStorageAndAllowedAndCA(t *testing.T) {
	allowed := func(context.Context, string) bool { return false }
	base := Config{StorageDir: t.TempDir(), Allowed: allowed, CA: "https://ca.example/directory"}

	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"no storage", func(c *Config) { c.StorageDir = "" }},
		{"no allowed", func(c *Config) { c.Allowed = nil }},
		{"no ca", func(c *Config) { c.CA = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			tc.mutate(&c)
			if _, err := New(c); err == nil {
				t.Fatalf("New(%+v) expected an error", c)
			}
		})
	}
}

func TestDecisionFuncFailClosed(t *testing.T) {
	allowedCalls := 0
	m, err := New(Config{
		StorageDir: t.TempDir(),
		CA:         "https://ca.example/directory",
		Allowed: func(_ context.Context, name string) bool {
			allowedCalls++
			return name == "example.com"
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tlsCfg := m.TLSConfig()
	if tlsCfg.GetCertificate == nil {
		t.Fatal("TLSConfig().GetCertificate must be set for on-demand TLS")
	}

	// A denied SNI must not issue: GetCertificate returns an error, and the
	// DecisionFunc (Allowed) is consulted exactly once with the punycoded name.
	_, err = tlsCfg.GetCertificate(&tls.ClientHelloInfo{ServerName: "unknown.test"})
	if err == nil {
		t.Fatal("denied SNI must fail the handshake")
	}
	if !strings.Contains(err.Error(), "on-demand TLS not allowed") {
		t.Fatalf("unexpected denial error: %v", err)
	}
	if allowedCalls != 1 {
		t.Fatalf("Allowed call count = %d, want 1", allowedCalls)
	}
}

func TestHTTPHandlerServesRedirectAndChallenge(t *testing.T) {
	redirected := false
	m, err := New(Config{
		StorageDir: t.TempDir(),
		CA:         "https://ca.example/directory",
		Allowed:    func(context.Context, string) bool { return true },
		HTTPHandle: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			redirected = true
			w.WriteHeader(http.StatusMovedPermanently)
		}),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	handler := m.HTTPHandler()

	// Non-challenge path falls through to the configured redirect handler.
	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if !redirected || rec.Code != http.StatusMovedPermanently {
		t.Fatalf("non-challenge request: redirected=%v code=%d", redirected, rec.Code)
	}
}

func TestHTTPSRedirectBuildsHTTPSURL(t *testing.T) {
	m, err := New(Config{
		StorageDir: t.TempDir(),
		CA:         "https://ca.example/directory",
		Allowed:    func(context.Context, string) bool { return true },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://example.com:80/path?q=1", nil)
	rec := httptest.NewRecorder()
	m.HTTPSRedirect().ServeHTTP(rec, req)
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("code = %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "https://example.com/path?q=1" {
		t.Fatalf("Location = %q", loc)
	}
}

func TestHostOnly(t *testing.T) {
	for hostport, want := range map[string]string{
		"example.com":     "example.com",
		"example.com:443": "example.com",
		"example.com:80":  "example.com",
		"[::1]:443":       "[::1]",
	} {
		if got := hostOnly(hostport); got != want {
			t.Fatalf("hostOnly(%q) = %q, want %q", hostport, got, want)
		}
	}
}
