package httpapi

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

var (
	dnsNamePattern  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	dnsLabelPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// ErrUnknownHost is returned when a request does not match any configured
// origin. It must never be answered with a management route.
var ErrUnknownHost = errors.New("httpapi: unknown host")

// HostPolicy classifies requests into management, site, internal or unknown
// origins and decides whether X-Forwarded-* headers may be trusted (ADR-0004).
type HostPolicy struct {
	management     map[string]struct{}
	internal       map[string]struct{}
	baseDomain     string
	trustedProxies []*net.IPNet
}

// NewHostPolicy validates and builds the policy. Management hosts must already
// be lowercase bare hostnames (config.Validate enforces this). internalHosts are
// bare single-label service hostnames (port-insensitive) that reach the internal
// origin (ADR-0026 on-demand TLS ask).
func NewHostPolicy(managementHosts []string, baseDomain string, trustedProxyCIDRs []string, internalHosts ...[]string) (*HostPolicy, error) {
	if len(managementHosts) == 0 {
		return nil, errors.New("httpapi: at least one management host is required")
	}
	policy := &HostPolicy{
		management: make(map[string]struct{}, len(managementHosts)),
		internal:   make(map[string]struct{}),
		baseDomain: strings.ToLower(strings.TrimSpace(baseDomain)),
	}
	for _, host := range managementHosts {
		normalized, ok := normalizeHost(host)
		if !ok {
			return nil, fmt.Errorf("httpapi: invalid management host %q", host)
		}
		policy.management[normalized] = struct{}{}
	}
	if len(internalHosts) > 0 {
		for _, host := range internalHosts[0] {
			normalized, ok := normalizeHost(host)
			if !ok || strings.Contains(normalized, ".") {
				return nil, fmt.Errorf("httpapi: invalid internal host %q", host)
			}
			policy.internal[normalized] = struct{}{}
		}
	}
	if !dnsNamePattern.MatchString(policy.baseDomain) {
		return nil, fmt.Errorf("httpapi: invalid site base domain %q", baseDomain)
	}
	for _, raw := range trustedProxyCIDRs {
		_, network, err := net.ParseCIDR(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("httpapi: invalid trusted proxy CIDR %q", raw)
		}
		policy.trustedProxies = append(policy.trustedProxies, network)
	}
	return policy, nil
}

// normalizeHost lowercases a Host value, strips the port and a trailing dot, and
// rejects anything that is not a DNS name or IP literal.
func normalizeHost(raw string) (string, bool) {
	host := strings.TrimSpace(raw)
	if host == "" {
		return "", false
	}
	if strings.ContainsAny(host, "/\\@ \t") {
		return "", false
	}

	if withoutPort, port, err := net.SplitHostPort(host); err == nil {
		if port != "" && !numericPort(port) {
			return "", false
		}
		host = withoutPort
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	} else if strings.Contains(host, ":") {
		// A colon that is not a valid port separator is not a valid host.
		return "", false
	}

	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "" {
		return "", false
	}
	if ip := net.ParseIP(host); ip != nil {
		return host, true
	}
	if !dnsNamePattern.MatchString(host) {
		return "", false
	}
	return host, true
}

func numericPort(port string) bool {
	if port == "" {
		return false
	}
	for _, r := range port {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// Classify returns the origin of a request. Trusted proxies may supply the
// original host via X-Forwarded-Host; all other clients cannot.
func (p *HostPolicy) Classify(r *http.Request) (HostInfo, error) {
	host, ok := normalizeHost(r.Host)
	if !ok {
		return HostInfo{}, ErrUnknownHost
	}

	if p.peerTrusted(r.RemoteAddr) {
		if forwarded := r.Header.Get("X-Forwarded-Host"); forwarded != "" {
			first, _, _ := strings.Cut(forwarded, ",")
			if normalized, valid := normalizeHost(first); valid {
				host = normalized
			}
		}
	}

	if _, isManagement := p.management[host]; isManagement {
		return HostInfo{Origin: OriginManagement, Host: host}, nil
	}
	if _, isInternal := p.internal[host]; isInternal {
		return HostInfo{Origin: OriginInternal, Host: host}, nil
	}

	suffix := "." + p.baseDomain
	if strings.HasSuffix(host, suffix) {
		label := strings.TrimSuffix(host, suffix)
		if dnsLabelPattern.MatchString(label) {
			return HostInfo{Origin: OriginSite, Host: host, Slug: label}, nil
		}
	}
	// A syntactically valid hostname may be a custom domain. Whether it routes
	// to a site is decided from the domain registry, never from Host alone.
	if dnsNamePattern.MatchString(host) && strings.Contains(host, ".") {
		return HostInfo{Origin: OriginSite, Host: host, Custom: true}, nil
	}
	return HostInfo{}, ErrUnknownHost
}

// PeerTrusted reports whether the direct peer is a configured proxy.
func (p *HostPolicy) PeerTrusted(r *http.Request) bool { return p.peerTrusted(r.RemoteAddr) }

// peerTrusted reports whether the direct peer is a configured proxy.
func (p *HostPolicy) peerTrusted(remoteAddr string) bool {
	if len(p.trustedProxies) == 0 {
		return false
	}
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, network := range p.trustedProxies {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// ClientIP returns the address used for rate limiting and logs. Forwarded
// addresses are honored only through a trusted proxy.
func (p *HostPolicy) ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if !p.peerTrusted(r.RemoteAddr) {
		return host
	}
	forwarded := r.Header.Get("X-Forwarded-For")
	if forwarded == "" {
		return host
	}
	first, _, _ := strings.Cut(forwarded, ",")
	first = strings.TrimSpace(first)
	if net.ParseIP(first) != nil {
		return first
	}
	return host
}

// isSameOrigin reports whether a browser Origin header identifies the
// management origin. A missing Origin is acceptable (non-browser clients).
func (p *HostPolicy) isSameOrigin(r *http.Request, managementHost string) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	if strings.EqualFold(origin, "null") {
		return false
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" {
		return false
	}
	host, ok := normalizeHost(parsed.Host)
	if !ok {
		return false
	}
	return host == managementHost
}
