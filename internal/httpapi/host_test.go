package httpapi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNormalizeHost(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{in: "localhost", want: "localhost", ok: true},
		{in: "LOCALHOST", want: "localhost", ok: true},
		{in: "localhost.", want: "localhost", ok: true},
		{in: "localhost:8080", want: "localhost", ok: true},
		{in: "  bikes.localhost  ", want: "bikes.localhost", ok: true},
		{in: "127.0.0.1:9090", want: "127.0.0.1", ok: true},
		{in: "[::1]:8080", want: "::1", ok: true},
		{in: "", ok: false},
		{in: "   ", ok: false},
		{in: "http://localhost", ok: false},
		{in: "localhost/path", ok: false},
		{in: "user@localhost", ok: false},
		{in: "localhost:notaport", ok: false},
		{in: "-bad.localhost", ok: false},
		{in: "bad-.localhost", ok: false},
		{in: "bikes_localhost", ok: false},
	}
	for _, testCase := range cases {
		got, ok := normalizeHost(testCase.in)
		if ok != testCase.ok {
			t.Fatalf("normalizeHost(%q) ok = %v, want %v", testCase.in, ok, testCase.ok)
		}
		if ok && got != testCase.want {
			t.Fatalf("normalizeHost(%q) = %q, want %q", testCase.in, got, testCase.want)
		}
	}
}

func requestWithHost(host, remoteAddr string, headers map[string]string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Host = host
	if remoteAddr != "" {
		request.RemoteAddr = remoteAddr
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	return request
}

func TestHostPolicyClassify(t *testing.T) {
	policy, err := NewHostPolicy([]string{"localhost", "127.0.0.1"}, "localhost", nil)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		host       string
		wantOrigin Origin
		wantSlug   string
		wantCustom bool
		wantErr    bool
	}{
		{name: "management", host: "localhost", wantOrigin: OriginManagement},
		{name: "management with port", host: "localhost:8080", wantOrigin: OriginManagement},
		{name: "management trailing dot", host: "LOCALHOST.", wantOrigin: OriginManagement},
		{name: "loopback ip", host: "127.0.0.1:9090", wantOrigin: OriginManagement},
		{name: "site", host: "bikes.localhost", wantOrigin: OriginSite, wantSlug: "bikes"},
		{name: "site with port", host: "bikes.localhost:8080", wantOrigin: OriginSite, wantSlug: "bikes"},
		{name: "custom domain", host: "example.com", wantOrigin: OriginSite, wantCustom: true},
		{name: "custom nested", host: "shop.example.com", wantOrigin: OriginSite, wantCustom: true},
		{name: "empty label", host: ".localhost", wantErr: true},
		{name: "empty host", host: "", wantErr: true},
		{name: "spoofed path", host: "localhost/admin", wantErr: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			info, err := policy.Classify(requestWithHost(testCase.host, "192.0.2.10:1234", nil))
			if testCase.wantErr {
				if !errors.Is(err, ErrUnknownHost) {
					t.Fatalf("expected ErrUnknownHost, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Classify: %v", err)
			}
			if info.Origin != testCase.wantOrigin || info.Slug != testCase.wantSlug || info.Custom != testCase.wantCustom {
				t.Fatalf("Classify(%q) = %+v", testCase.host, info)
			}
		})
	}
}

func TestForwardedHostIsIgnoredFromUntrustedPeer(t *testing.T) {
	policy, err := NewHostPolicy([]string{"localhost"}, "localhost", nil)
	if err != nil {
		t.Fatal(err)
	}
	request := requestWithHost("evil.example.com", "192.0.2.10:1234", map[string]string{
		"X-Forwarded-Host": "localhost",
	})
	info, err := policy.Classify(request)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if info.Host != "evil.example.com" || info.Slug != "" || !info.Custom {
		t.Fatalf("spoofed X-Forwarded-Host changed the host: %+v", info)
	}

	// A spoofed forwarded host must not turn an unknown host into a site.
	request = requestWithHost("evil.example.com", "192.0.2.10:1234", map[string]string{
		"X-Forwarded-Host": "victim.localhost",
	})
	info, err = policy.Classify(request)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if info.Slug != "" || info.Host != "evil.example.com" {
		t.Fatalf("spoofed forwarded host selected a site: %+v", info)
	}
}

func TestForwardedHostIsUsedByTrustedProxy(t *testing.T) {
	policy, err := NewHostPolicy([]string{"localhost"}, "localhost", []string{"127.0.0.0/8", "10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	request := requestWithHost("core:8080", "127.0.0.1:5555", map[string]string{
		"X-Forwarded-Host": "bikes.localhost, proxy.internal",
	})
	info, err := policy.Classify(request)
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if info.Origin != OriginSite || info.Slug != "bikes" {
		t.Fatalf("unexpected host info: %+v", info)
	}

	management := requestWithHost("core:8080", "10.1.2.3:5555", map[string]string{
		"X-Forwarded-Host": "localhost",
	})
	info, err = policy.Classify(management)
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if info.Origin != OriginManagement {
		t.Fatalf("unexpected origin: %+v", info)
	}
}

func TestClientIP(t *testing.T) {
	untrusted, err := NewHostPolicy([]string{"localhost"}, "localhost", nil)
	if err != nil {
		t.Fatal(err)
	}
	request := requestWithHost("localhost", "192.0.2.10:4321", map[string]string{
		"X-Forwarded-For": "203.0.113.5",
	})
	if got := untrusted.ClientIP(request); got != "192.0.2.10" {
		t.Fatalf("untrusted ClientIP = %q", got)
	}

	trusted, err := NewHostPolicy([]string{"localhost"}, "localhost", []string{"192.0.2.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	if got := trusted.ClientIP(request); got != "203.0.113.5" {
		t.Fatalf("trusted ClientIP = %q", got)
	}

	broken := requestWithHost("localhost", "192.0.2.10:4321", map[string]string{
		"X-Forwarded-For": "not-an-ip",
	})
	if got := trusted.ClientIP(broken); got != "192.0.2.10" {
		t.Fatalf("invalid forwarded address must fall back to the peer: %q", got)
	}
}

func TestIsSameOrigin(t *testing.T) {
	policy, err := NewHostPolicy([]string{"localhost"}, "localhost", nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		origin string
		want   bool
	}{
		{origin: "", want: true},
		{origin: "http://localhost:8080", want: true},
		{origin: "https://localhost", want: true},
		{origin: "http://bikes.localhost:8080", want: false},
		{origin: "null", want: false},
		{origin: "https://evil.example.com", want: false},
		{origin: "://broken", want: false},
	}
	for _, testCase := range cases {
		request := requestWithHost("localhost", "192.0.2.10:1", nil)
		if testCase.origin != "" {
			request.Header.Set("Origin", testCase.origin)
		}
		if got := policy.isSameOrigin(request, "localhost"); got != testCase.want {
			t.Fatalf("isSameOrigin(%q) = %v, want %v", testCase.origin, got, testCase.want)
		}
	}
}

func TestHostPolicyClassifyInternalOrigin(t *testing.T) {
	// Default internal host is "core" (port-insensitive), reaching the internal
	// origin for the on-demand TLS ask client.
	policy, err := NewHostPolicy([]string{"localhost"}, "localhost", nil, []string{"core"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name       string
		host       string
		wantOrigin Origin
	}{
		{name: "internal service", host: "core", wantOrigin: OriginInternal},
		{name: "internal service with port", host: "core:8080", wantOrigin: OriginInternal},
		{name: "management not shadowed", host: "localhost", wantOrigin: OriginManagement},
		{name: "site not shadowed", host: "bikes.localhost", wantOrigin: OriginSite},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			info, err := policy.Classify(requestWithHost(testCase.host, "10.0.0.5:1234", nil))
			if err != nil {
				t.Fatalf("Classify(%q): %v", testCase.host, err)
			}
			if info.Origin != testCase.wantOrigin {
				t.Fatalf("Classify(%q) origin = %q, want %q", testCase.host, info.Origin, testCase.wantOrigin)
			}
		})
	}

	// Without an internal host configured, "core" stays unknown (default deny).
	noInternal, err := NewHostPolicy([]string{"localhost"}, "localhost", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := noInternal.Classify(requestWithHost("core:8080", "10.0.0.5:1234", nil)); !errors.Is(err, ErrUnknownHost) {
		t.Fatalf("internal host without allowlist must be unknown, got %v", err)
	}
}

func TestNewHostPolicyRejectsInvalidInternalHost(t *testing.T) {
	// Internal hosts must be bare single labels; dotted or invalid names are
	// rejected so the internal origin can never shadow a site or management host.
	if _, err := NewHostPolicy([]string{"localhost"}, "localhost", nil, []string{"core.internal"}); err == nil {
		t.Fatal("dotted internal host must be rejected")
	}
	if _, err := NewHostPolicy([]string{"localhost"}, "localhost", nil, []string{""}); err == nil {
		t.Fatal("empty internal host must be rejected")
	}
}

func TestNewHostPolicyRejectsInvalidConfiguration(t *testing.T) {
	if _, err := NewHostPolicy(nil, "localhost", nil); err == nil {
		t.Fatal("empty management hosts must be rejected")
	}
	if _, err := NewHostPolicy([]string{"localhost"}, "bad domain", nil); err == nil {
		t.Fatal("invalid base domain must be rejected")
	}
	if _, err := NewHostPolicy([]string{"localhost"}, "localhost", []string{"not-a-cidr"}); err == nil {
		t.Fatal("invalid CIDR must be rejected")
	}
}

func TestNewRequestID(t *testing.T) {
	if got := newRequestID("client-request-1234"); got != "client-request-1234" {
		t.Fatalf("valid inbound request id was not preserved: %q", got)
	}
	for _, invalid := range []string{"", "short", "bad id with spaces", "x"} {
		got := newRequestID(invalid)
		if len(got) != len("req_")+16 || got[:4] != "req_" {
			t.Fatalf("generated request id has unexpected shape: %q", got)
		}
	}
}
