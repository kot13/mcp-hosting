package domain

import (
	"context"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"
)

type probeResolver struct {
	txt  map[string][]string
	host map[string][]string
}

func (r probeResolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	return r.txt[name], nil
}

func (r probeResolver) LookupHost(ctx context.Context, host string) ([]string, error) {
	return r.host[host], nil
}

// TestHTTPSTLSProbeRequiresRealSite proves TCP-only listeners and foreign
// responses are rejected.
func TestHTTPSTLSProbeRequiresRealSite(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-MCP-Hosting", "1")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	host, portText, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portText)
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	probe := HTTPSTLSProbe{Timeout: 2 * time.Second, Port: port, RootCAs: pool}
	if err := probe.Probe(context.Background(), host); err != nil {
		t.Fatalf("valid site rejected: %v", err)
	}

	// A listener that answers without the platform header is not this site.
	foreign := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer foreign.Close()
	foreignURL, _ := url.Parse(foreign.URL)
	foreignHost, foreignPortText, _ := net.SplitHostPort(foreignURL.Host)
	foreignPort, _ := strconv.Atoi(foreignPortText)
	pool2 := x509.NewCertPool()
	pool2.AddCert(foreign.Certificate())
	if err := (HTTPSTLSProbe{Timeout: 2 * time.Second, Port: foreignPort, RootCAs: pool2}).Probe(context.Background(), foreignHost); err == nil {
		t.Fatal("foreign TLS listener was accepted as an active site")
	}

	// A plain TCP listener cannot satisfy the probe at all.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	plainPort := listener.Addr().(*net.TCPAddr).Port
	if err := (HTTPSTLSProbe{Timeout: 500 * time.Millisecond, Port: plainPort}).Probe(context.Background(), "127.0.0.1"); err == nil {
		t.Fatal("plain TCP listener was accepted")
	}
}

// TestTargetCheckRequiresConfiguredAddress proves DNS target validation.
func TestTargetCheckRequiresConfiguredAddress(t *testing.T) {
	resolver := probeResolver{host: map[string][]string{"shop.example.com": {"203.0.113.10"}}}
	service := &Service{cfg: Config{Resolver: resolver, Addresses: []string{"198.51.100.7"}}}
	if err := service.checkTarget(context.Background(), "shop.example.com"); err == nil {
		t.Fatal("domain pointing to a foreign address was accepted")
	}
	service.cfg.Addresses = []string{"203.0.113.10"}
	if err := service.checkTarget(context.Background(), "shop.example.com"); err != nil {
		t.Fatalf("matching target rejected: %v", err)
	}
}
