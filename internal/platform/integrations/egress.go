package integrations

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// EgressPolicy validates and dials Webhook targets. It re-resolves the hostname
// for every attempt and connects to the checked IP, so DNS rebinding cannot
// redirect a connection to an internal address. Private destinations are denied
// unless the operator explicitly allowed their prefix (FR-349).
type EgressPolicy struct {
	Resolver     *net.Resolver
	AllowPrivate []netip.Prefix
	DialTimeout  time.Duration
}

func (p *EgressPolicy) allowed(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.Zone() != "" {
		return false
	}
	for _, prefix := range p.AllowPrivate {
		if prefix.Contains(ip) {
			return true
		}
	}
	if !isPublicAddr(ip) {
		return false
	}
	return true
}

// IANA IPv4 Special-Purpose Address Registry. The policy excludes
// special-purpose ranges even when individual addresses are routed publicly.
// https://www.iana.org/assignments/iana-ipv4-special-registry
var forbiddenIPv4 = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

// IANA IPv6 Global Unicast Address Space, RIR allocations (2025-10-10).
// Future allocations stay denied until the registry snapshot is updated.
// https://www.iana.org/assignments/ipv6-unicast-address-assignments
var publicIPv6 = []netip.Prefix{
	netip.MustParsePrefix("2001:200::/23"),
	netip.MustParsePrefix("2001:400::/23"),
	netip.MustParsePrefix("2001:600::/23"),
	netip.MustParsePrefix("2001:800::/22"),
	netip.MustParsePrefix("2001:c00::/23"),
	netip.MustParsePrefix("2001:e00::/23"),
	netip.MustParsePrefix("2001:1200::/23"),
	netip.MustParsePrefix("2001:1400::/22"),
	netip.MustParsePrefix("2001:1800::/23"),
	netip.MustParsePrefix("2001:1a00::/23"),
	netip.MustParsePrefix("2001:1c00::/22"),
	netip.MustParsePrefix("2001:2000::/19"),
	netip.MustParsePrefix("2001:4000::/23"),
	netip.MustParsePrefix("2001:4200::/23"),
	netip.MustParsePrefix("2001:4400::/23"),
	netip.MustParsePrefix("2001:4600::/23"),
	netip.MustParsePrefix("2001:4800::/23"),
	netip.MustParsePrefix("2001:4a00::/23"),
	netip.MustParsePrefix("2001:4c00::/23"),
	netip.MustParsePrefix("2001:5000::/20"),
	netip.MustParsePrefix("2001:8000::/19"),
	netip.MustParsePrefix("2001:a000::/20"),
	netip.MustParsePrefix("2001:b000::/20"),
	netip.MustParsePrefix("2003::/18"),
	netip.MustParsePrefix("2400::/12"),
	netip.MustParsePrefix("2410::/12"),
	netip.MustParsePrefix("2600::/12"),
	netip.MustParsePrefix("2610::/23"),
	netip.MustParsePrefix("2620::/23"),
	netip.MustParsePrefix("2630::/12"),
	netip.MustParsePrefix("2800::/12"),
	netip.MustParsePrefix("2a00::/12"),
	netip.MustParsePrefix("2a10::/12"),
	netip.MustParsePrefix("2c00::/12"),
}

var ipv6Documentation = netip.MustParsePrefix("2001:db8::/32")

func isPublicAddr(ip netip.Addr) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
		return false
	}
	if ip.Is4() {
		for _, prefix := range forbiddenIPv4 {
			if prefix.Contains(ip) {
				return false
			}
		}
		return true
	}
	if ipv6Documentation.Contains(ip) {
		return false
	}
	for _, prefix := range publicIPv6 {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

// ValidateWebhookURL performs the side-effect-free part of the SSRF check. A
// literal address is checked immediately; a hostname is checked again at dial
// time after DNS resolution.
func (p *EgressPolicy) ValidateWebhookURL(raw string) error {
	if problem := validateWebhookURL(raw); problem != "" {
		return permanent("invalid_url", problem)
	}
	parsed, _ := url.Parse(raw)
	host := parsed.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Is4In6() || !p.allowed(ip) {
			return permanent("egress_forbidden", "webhook destination is not a public unicast address")
		}
	}
	return nil
}

// DialContext resolves the hostname, validates every returned address, and
// connects to the first checked address. The transport keeps the original TLS
// ServerName from the URL, so certificate verification still uses the hostname.
func (p *EgressPolicy) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, permanent("invalid_url", "webhook address is malformed")
	}
	var resolved []netip.Addr
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		resolved = []netip.Addr{ip.Unmap()}
	} else {
		resolver := p.Resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		ips, lookupErr := resolver.LookupNetIP(ctx, "ip", host)
		if lookupErr != nil {
			return nil, transient("dns_error", "webhook hostname could not be resolved")
		}
		for _, ip := range ips {
			resolved = append(resolved, ip.Unmap())
		}
	}
	if len(resolved) == 0 {
		return nil, transient("dns_error", "webhook hostname has no addresses")
	}
	var chosen netip.Addr
	for _, ip := range resolved {
		if !p.allowed(ip) {
			return nil, permanent("egress_forbidden", "webhook destination is not a public unicast address")
		}
		if !chosen.IsValid() {
			chosen = ip
		}
	}
	timeout := p.DialTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	dialer := &net.Dialer{Timeout: timeout}
	return dialer.DialContext(ctx, network, net.JoinHostPort(chosen.String(), port))
}

// HTTPClient returns a transport that never follows redirects or uses proxy
// environment variables. Context deadlines still apply to the entire attempt.
func (p *EgressPolicy) HTTPClient() *http.Client {
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           p.DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		DisableKeepAlives:     true,
		ForceAttemptHTTP2:     false,
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func isPermanentTransportError(err error) bool {
	if err == nil {
		return false
	}
	var certificateErr *tls.CertificateVerificationError
	if errors.As(err, &certificateErr) {
		return true
	}
	var delivery *DeliveryError
	if errors.As(err, &delivery) {
		return !delivery.Retryable
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "x509:") || strings.Contains(message, "tls:")
}
