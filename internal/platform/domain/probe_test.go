package domain

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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

// TestHTTPSTLSProbeValidatesHandshakeAndCertificate proves readiness is decided
// by the handshake and the certificate, never by the HTTP status of "/". A valid
// certificate must pass even while the site is not routable yet (HTTP 404 before
// activation); a name mismatch, an untrusted chain, an expired certificate and
// an unreachable listener must each be rejected with a specific reason.
func TestHTTPSTLSProbeValidatesHandshakeAndCertificate(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The pre-activation state of a custom domain: no route to the site yet.
		http.Error(w, `{"error":{"code":"not_found","message":"site is not published"}}`, http.StatusNotFound)
	}))
	defer server.Close()
	_, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portText)
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())

	// httptest certificates are issued for example.com; reach it through the
	// local listener to prove the HTTP status is irrelevant.
	probe := HTTPSTLSProbe{Timeout: 2 * time.Second, Port: port, RootCAs: pool,
		DialAddress: server.Listener.Addr().String()}
	if err := probe.Probe(context.Background(), "example.com"); err != nil {
		t.Fatalf("valid certificate with HTTP 404 must be ready: %v", err)
	}

	// The name must match the certificate; SNI is derived from the hostname.
	mismatch := HTTPSTLSProbe{Timeout: 2 * time.Second, Port: port, RootCAs: pool,
		DialAddress: server.Listener.Addr().String()}
	err = mismatch.Probe(context.Background(), "talumi.example")
	if err == nil {
		t.Fatal("certificate for another name was accepted")
	}
	if !strings.Contains(err.Error(), "talumi.example") {
		t.Fatalf("mismatch reason does not name the hostname: %v", err)
	}

	// Without the issuing CA in the trust store the chain must fail.
	if err := (HTTPSTLSProbe{Timeout: 2 * time.Second, Port: port,
		ServerName: "example.com", DialAddress: server.Listener.Addr().String()}).Probe(context.Background(), "example.com"); err == nil {
		t.Fatal("untrusted certificate was accepted")
	}

	// An expired certificate is not ready even if the chain is trusted.
	expired := expiredTLSServer(t, "expired.example")
	if err := (HTTPSTLSProbe{Timeout: 2 * time.Second, Port: expired.port, RootCAs: expired.pool,
		DialAddress: expired.addr}).Probe(context.Background(), "expired.example"); err == nil {
		t.Fatal("expired certificate was accepted")
	} else if !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expiry reason not reported: %v", err)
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

	// A closed port reports unreachability rather than a generic failure.
	if err := (HTTPSTLSProbe{Timeout: 300 * time.Millisecond, Port: port,
		DialAddress: "127.0.0.1:1"}).Probe(context.Background(), "talumi.example"); err == nil {
		t.Fatal("unreachable listener was accepted")
	} else if !strings.Contains(err.Error(), "cannot reach") {
		t.Fatalf("unreachable reason not reported: %v", err)
	}
}

type expiredServer struct {
	addr string
	port int
	pool *x509.CertPool
}

// expiredTLSServer serves a certificate that ended yesterday for hostname.
func expiredTLSServer(t *testing.T, hostname string) expiredServer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: hostname},
		DNSNames:              []string{hostname},
		NotBefore:             time.Now().Add(-48 * time.Hour),
		NotAfter:              time.Now().Add(-24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsListener := tls.NewListener(listener, &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}},
		MinVersion:   tls.VersionTLS12,
	})
	go func() {
		for {
			conn, err := tlsListener.Accept()
			if err != nil {
				return
			}
			_ = conn.(*tls.Conn).Handshake()
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	port := listener.Addr().(*net.TCPAddr).Port
	return expiredServer{addr: listener.Addr().String(), port: port, pool: pool}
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
