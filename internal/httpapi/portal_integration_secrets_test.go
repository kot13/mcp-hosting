package httpapi

import (
	"crypto/tls"
	"net/http/httptest"
	"testing"

	"mcp-hosting/internal/platform/config"
)

func TestSecretSetupTransportAllowed(t *testing.T) {
	trustedLoopback, err := NewHostPolicy([]string{"localhost"}, "localhost", []string{"127.0.0.1/32"})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name       string
		cfg        config.Config
		policy     *HostPolicy
		remoteAddr string
		forwarded  string
		host       string
		tls        bool
		want       bool
	}{
		{
			name: "built-in tls", policy: &HostPolicy{}, remoteAddr: "203.0.113.10:1234",
			host: "admin.example.test", tls: true, want: true,
		},
		{
			name:   "plain http public is rejected",
			cfg:    config.Config{PublicScheme: "https"},
			policy: &HostPolicy{}, remoteAddr: "203.0.113.10:1234",
			host: "admin.example.test", want: false,
		},
		{
			name:   "explicit external proxy",
			cfg:    config.Config{PublicScheme: "https", AllowExternalProxy: true},
			policy: &HostPolicy{}, remoteAddr: "203.0.113.10:1234",
			host: "admin.example.test", want: true,
		},
		{
			name:   "loopback development",
			cfg:    config.Config{PublicScheme: "http"},
			policy: &HostPolicy{}, remoteAddr: "127.0.0.1:1234",
			host: "localhost", want: true,
		},
		{
			name:   "loopback hostname from a remote client",
			cfg:    config.Config{PublicScheme: "http"},
			policy: &HostPolicy{}, remoteAddr: "203.0.113.10:1234",
			host: "localhost", want: false,
		},
		{
			name:   "trusted proxy reports a remote client",
			cfg:    config.Config{PublicScheme: "http"},
			policy: trustedLoopback, remoteAddr: "127.0.0.1:1234",
			forwarded: "203.0.113.10", host: "localhost", want: false,
		},
		{
			name:   "untrusted forwarded address is ignored",
			cfg:    config.Config{PublicScheme: "http"},
			policy: &HostPolicy{}, remoteAddr: "127.0.0.1:1234",
			forwarded: "203.0.113.10", host: "localhost", want: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest("GET", "http://localhost/portal/integrations/secret-setup", nil)
			request.RemoteAddr = test.remoteAddr
			request = request.WithContext(withHostInfo(request.Context(),
				HostInfo{Origin: OriginManagement, Host: test.host}))
			if test.forwarded != "" {
				request.Header.Set("X-Forwarded-For", test.forwarded)
			}
			if test.tls {
				request.TLS = &tls.ConnectionState{}
			}
			server := &Server{deps: Deps{Config: test.cfg}, policy: test.policy}
			if got := server.secretSetupTransportAllowed(request); got != test.want {
				t.Fatalf("secretSetupTransportAllowed() = %v, want %v", got, test.want)
			}
		})
	}
}
