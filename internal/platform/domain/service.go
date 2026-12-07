// Package domain owns custom domains and TLS eligibility (stage 006A). A domain
// is a provisioning state machine, not a promise: only "active" means the site
// answers on that hostname with a valid certificate (FR-102…FR-104).
package domain

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/idna"

	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/security"
)

// Status values of a domain.
const (
	StatusPendingVerification = "pending_verification"
	StatusVerified            = "verified"
	StatusProvisioningTLS     = "provisioning_tls"
	StatusActive              = "active"
	StatusFailed              = "failed"
)

// Errors of the domain service.
var (
	ErrInvalidHostname = errors.New("domain: invalid hostname")
	ErrReserved        = errors.New("domain: hostname is reserved")
	ErrAlreadyExists   = errors.New("domain: hostname is already assigned")
	ErrNotFound        = errors.New("domain: not found")
	ErrNotVerified     = errors.New("domain: domain is not verified")
	ErrTooMany         = errors.New("domain: too many domains for the site")
	ErrVerification    = errors.New("domain: DNS verification failed")
	ErrTLS             = errors.New("domain: TLS is not ready")
	// ErrInvalidTransition means the domain row changed between read and write.
	ErrInvalidTransition = errors.New("domain: status changed concurrently")
	// ErrDomainInUse means the site already serves another custom domain.
	ErrDomainInUse = errors.New("domain: site already has an active custom domain")
)

// MaxDomainsPerSite bounds the custom domains *attached* to a site. A site has
// exactly one public domain: its slug host <slug>.<base> or one custom domain.
// Extra attachments exist only to migrate: they stay verified/provisioning_tls
// and never serve, while the active one is removed they take over on verify.
const MaxDomainsPerSite = 20

// Store is the persistence port.
type Store interface {
	InsertDomain(ctx context.Context, domain DomainRecord) error
	DomainByHostname(ctx context.Context, hostname string) (DomainRecord, error)
	ListDomainsBySite(ctx context.Context, siteID string) ([]DomainRecord, error)
	UpdateDomainStatus(ctx context.Context, id, from, to, lastError string, verified bool, now time.Time) (bool, error)
	DeleteDomain(ctx context.Context, id string) error
	SetPrimaryDomain(ctx context.Context, siteID, domainID string, now time.Time) error
	CountDomainsBySite(ctx context.Context, siteID string) (int, error)
	GetSite(ctx context.Context, id string) (model.Site, error)
}

// The optional Store capabilities below keep the domain service decoupled from
// deployment storage.

// siteLookup resolves a slug to its site for canonical URL decisions.
type siteLookup interface {
	SiteBySlug(ctx context.Context, slug string) (model.Site, error)
}

// servingIndex maintains per-site routing keys of the domains that serve.
type servingIndex interface {
	SetDomainServing(ctx context.Context, siteID, hostname string, serving bool, now time.Time) error
}

// DomainRecord mirrors the storage row.
type DomainRecord struct {
	ID           string
	SiteID       string
	Hostname     string
	Status       string
	Challenge    string
	Target       string
	IsPrimary    bool
	Revision     int
	AutoVerified bool
	LastError    string
	VerifiedAt   *time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// Resolver resolves DNS TXT records; tests inject a fake.
type Resolver interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

// TLSProbe verifies TLS readiness of a custom hostname: a handshake with SNI =
// hostname that presents a valid, trusted certificate for that hostname. It
// deliberately says nothing about the site being servable — routing a custom
// host is enabled by activation itself, so requiring HTTP 200 here would make
// activation depend on its own precondition (FR-103, ADR-0026).
type TLSProbe interface {
	Probe(ctx context.Context, hostname string) error
}

// HostResolver resolves A/AAAA records for target checks. It is optional so
// tests that only need TXT do not have to implement it.
type HostResolver interface {
	LookupHost(ctx context.Context, host string) ([]string, error)
}

// Config configures the service.
type Config struct {
	Store           Store
	Resolver        Resolver
	TLS             TLSProbe
	Now             func() time.Time
	ManagementHosts []string
	BaseDomain      string
	ChallengePrefix string
	// Addresses are the public IPs of this installation. When set, a custom
	// domain must resolve to one of them before it can become active.
	Addresses         []string
	OnCanonicalChange func(context.Context, string)
}

// Service implements domain management and host resolution.
type Service struct {
	cfg Config
}

// New creates the service.
func New(cfg Config) *Service {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.ChallengePrefix == "" {
		cfg.ChallengePrefix = "mch-verify="
	}
	return &Service{cfg: cfg}
}

// Normalize validates and canonicalizes a hostname (IDNA A-label, lowercase).
func Normalize(raw string) (string, error) {
	host := strings.TrimSpace(raw)
	if host == "" || strings.ContainsAny(host, "/\\@ \t\r\n:?#") {
		return "", ErrInvalidHostname
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if len(host) > 253 {
		return "", ErrInvalidHostname
	}
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", ErrInvalidHostname
	}
	ascii = strings.ToLower(ascii)
	if net.ParseIP(ascii) != nil || !strings.Contains(ascii, ".") {
		return "", ErrInvalidHostname
	}
	for _, label := range strings.Split(ascii, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", ErrInvalidHostname
		}
		for _, char := range label {
			if !(char >= 'a' && char <= 'z') && !(char >= '0' && char <= '9') && char != '-' {
				return "", ErrInvalidHostname
			}
		}
	}
	return ascii, nil
}

// Add registers a custom domain for a site.
func (s *Service) Add(ctx context.Context, actor security.Principal, siteID, rawHost string) (DomainRecord, error) {
	if err := actor.Require(security.ScopeSitesWrite); err != nil {
		return DomainRecord{}, err
	}
	host, err := Normalize(rawHost)
	if err != nil {
		return DomainRecord{}, err
	}
	if s.reserved(host) {
		return DomainRecord{}, ErrReserved
	}
	count, err := s.cfg.Store.CountDomainsBySite(ctx, siteID)
	if err != nil {
		return DomainRecord{}, err
	}
	if count >= MaxDomainsPerSite {
		return DomainRecord{}, ErrTooMany
	}
	challenge, err := challengeToken()
	if err != nil {
		return DomainRecord{}, err
	}
	now := s.cfg.Now().UTC()
	record := DomainRecord{
		ID: "dom_" + challenge[:24], SiteID: siteID, Hostname: host,
		Status: StatusPendingVerification, Challenge: challenge,
		Target: s.cfg.BaseDomain, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.cfg.Store.InsertDomain(ctx, record); err != nil {
		if errors.Is(err, model.ErrUniqueViolation) {
			return DomainRecord{}, ErrAlreadyExists
		}
		return DomainRecord{}, err
	}
	return record, nil
}

// Verify checks the DNS TXT challenge and the TLS state, advancing the domain.
func (s *Service) Verify(ctx context.Context, actor security.Principal, siteID, rawHost string) (DomainRecord, error) {
	if err := actor.Require(security.ScopeSitesWrite); err != nil {
		return DomainRecord{}, err
	}
	host, err := Normalize(rawHost)
	if err != nil {
		return DomainRecord{}, err
	}
	record, err := s.cfg.Store.DomainByHostname(ctx, host)
	if err != nil || record.SiteID != siteID {
		return DomainRecord{}, ErrNotFound
	}
	records, err := s.cfg.Resolver.LookupTXT(ctx, "_mch."+host)
	if err != nil {
		records = nil
	}
	expected := s.cfg.ChallengePrefix + record.Challenge
	verified := false
	for _, value := range records {
		if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(value)), []byte(expected)) == 1 {
			verified = true
		}
	}
	if !verified {
		_, _ = s.cfg.Store.UpdateDomainStatus(ctx, record.ID, record.Status, StatusFailed,
			"TXT record _mch."+host+" was not found or does not match", false, s.cfg.Now().UTC())
		return DomainRecord{}, fmt.Errorf("%w: add TXT %s = %q", ErrVerification, "_mch."+host, expected)
	}
	now := s.cfg.Now().UTC()
	if _, err := s.cfg.Store.UpdateDomainStatus(ctx, record.ID, record.Status, StatusVerified, "", true, now); err != nil {
		return DomainRecord{}, err
	}
	if err := s.checkTarget(ctx, host); err != nil {
		_, _ = s.cfg.Store.UpdateDomainStatus(ctx, record.ID, StatusVerified, StatusFailed, err.Error(), true, now)
		return DomainRecord{}, err
	}
	record.Status = StatusVerified
	record.VerifiedAt = &now
	return s.promote(ctx, record)
}

// checkTarget verifies that the hostname resolves to this installation.
func (s *Service) checkTarget(ctx context.Context, host string) error {
	if len(s.cfg.Addresses) == 0 {
		return nil
	}
	resolver, ok := s.cfg.Resolver.(HostResolver)
	if !ok {
		return nil
	}
	addresses, err := resolver.LookupHost(ctx, host)
	if err != nil {
		return fmt.Errorf("%w: DNS A/AAAA lookup failed: %v", ErrVerification, err)
	}
	expected := make(map[string]struct{}, len(s.cfg.Addresses))
	for _, address := range s.cfg.Addresses {
		expected[strings.TrimSpace(address)] = struct{}{}
	}
	for _, resolved := range addresses {
		if _, ok := expected[resolved]; ok {
			return nil
		}
	}
	return fmt.Errorf("%w: %s does not resolve to this installation", ErrVerification, host)
}

// promote probes TLS and moves the domain to active or provisioning_tls.
//
// The probe verdict is written under a compare-and-swap from the current
// status; the status the update was written to is the one returned. A refused
// transition is an error rather than a silent no-op, so a domain can never be
// reported as active while the stored row still says otherwise.
func (s *Service) promote(ctx context.Context, record DomainRecord) (DomainRecord, error) {
	now := s.cfg.Now().UTC()
	if s.cfg.TLS != nil {
		if err := s.cfg.TLS.Probe(ctx, record.Hostname); err != nil {
			reason := tlsReason(err)
			if _, err := s.cfg.Store.UpdateDomainStatus(ctx, record.ID, record.Status,
				StatusProvisioningTLS, reason, true, now); err != nil {
				return DomainRecord{}, err
			}
			record.Status = StatusProvisioningTLS
			record.LastError = reason
			return record, nil
		}
	}
	// One public domain per site: the slug host and a custom domain must never
	// serve the same site at the same time.
	if other, err := s.activeOther(ctx, record); err != nil {
		return DomainRecord{}, err
	} else if other != "" {
		reason := "another custom domain is already active for this site: " + other
		if moved, err := s.cfg.Store.UpdateDomainStatus(ctx, record.ID, record.Status,
			StatusProvisioningTLS, reason, true, now); err != nil {
			return DomainRecord{}, err
		} else if !moved {
			return DomainRecord{}, fmt.Errorf("%w: status changed concurrently while checking %s",
				ErrInvalidTransition, record.Hostname)
		}
		record.Status = StatusProvisioningTLS
		record.LastError = reason
		return record, nil
	}
	moved, err := s.cfg.Store.UpdateDomainStatus(ctx, record.ID, record.Status, StatusActive, "", true, now)
	if err != nil {
		return DomainRecord{}, err
	}
	if !moved {
		return DomainRecord{}, fmt.Errorf("%w: status changed concurrently while promoting %s",
			ErrInvalidTransition, record.Hostname)
	}
	if index, ok := s.cfg.Store.(servingIndex); ok {
		if err := index.SetDomainServing(ctx, record.SiteID, record.Hostname, true, now); err != nil {
			return DomainRecord{}, err
		}
	}
	record.Status = StatusActive
	record.LastError = ""
	s.canonicalChanged(ctx, record.SiteID)
	return record, nil
}

// activeOther returns the hostname of another custom domain of the same site
// that already serves it, or "" when this domain may become the one.
func (s *Service) activeOther(ctx context.Context, record DomainRecord) (string, error) {
	records, err := s.cfg.Store.ListDomainsBySite(ctx, record.SiteID)
	if err != nil {
		return "", err
	}
	for _, candidate := range records {
		if candidate.ID == record.ID {
			continue
		}
		if candidate.Status == StatusActive {
			return candidate.Hostname, nil
		}
	}
	return "", nil
}

// tlsReason turns a probe failure into the operator-facing last_error. The
// probe already names what failed (handshake, name, trust chain, expiry); only
// an unclassified failure keeps the generic wording.
func tlsReason(err error) string {
	if err == nil {
		return ""
	}
	reason := strings.TrimSpace(strings.TrimPrefix(err.Error(), ErrTLS.Error()+": "))
	if reason == "" || reason == ErrTLS.Error() {
		return "certificate is not ready yet"
	}
	return "certificate is not ready: " + reason
}

// List returns the domains of a site.
func (s *Service) List(ctx context.Context, actor security.Principal, siteID string) ([]DomainRecord, error) {
	if err := actor.Require(security.ScopeSitesRead); err != nil {
		return nil, err
	}
	return s.cfg.Store.ListDomainsBySite(ctx, siteID)
}

// Remove deletes a domain, freeing routing and TLS eligibility.
func (s *Service) Remove(ctx context.Context, actor security.Principal, siteID, rawHost string) error {
	if err := actor.Require(security.ScopeSitesWrite); err != nil {
		return err
	}
	host, err := Normalize(rawHost)
	if err != nil {
		return err
	}
	record, err := s.cfg.Store.DomainByHostname(ctx, host)
	if err != nil || record.SiteID != siteID {
		return ErrNotFound
	}
	if record.Status == StatusActive {
		if index, ok := s.cfg.Store.(servingIndex); ok {
			// Fail closed: the slug host must never take over silently.
			if err := index.SetDomainServing(ctx, record.SiteID, record.Hostname, false, s.cfg.Now().UTC()); err != nil {
				return err
			}
		}
	}
	if err := s.cfg.Store.DeleteDomain(ctx, record.ID); err != nil {
		return err
	}
	if record.Status == StatusActive {
		s.canonicalChanged(ctx, siteID)
	}
	return nil
}

// SetPrimary marks a verified/active domain as primary for canonical URLs.
func (s *Service) SetPrimary(ctx context.Context, actor security.Principal, siteID, rawHost string) (DomainRecord, error) {
	if err := actor.Require(security.ScopeSitesWrite); err != nil {
		return DomainRecord{}, err
	}
	host, err := Normalize(rawHost)
	if err != nil {
		return DomainRecord{}, err
	}
	record, err := s.cfg.Store.DomainByHostname(ctx, host)
	if err != nil || record.SiteID != siteID {
		return DomainRecord{}, ErrNotFound
	}
	if record.Status != StatusVerified && record.Status != StatusActive {
		return DomainRecord{}, ErrNotVerified
	}
	if err := s.cfg.Store.SetPrimaryDomain(ctx, siteID, record.ID, s.cfg.Now().UTC()); err != nil {
		return DomainRecord{}, err
	}
	record.IsPrimary = true
	s.canonicalChanged(ctx, siteID)
	return record, nil
}

func (s *Service) canonicalChanged(ctx context.Context, siteID string) {
	if s.cfg.OnCanonicalChange != nil {
		s.cfg.OnCanonicalChange(ctx, siteID)
	}
}

// ResolveSite maps an active custom hostname to a site.
func (s *Service) ResolveSite(ctx context.Context, hostname string) (model.Site, DomainRecord, error) {
	host, err := Normalize(hostname)
	if err != nil {
		return model.Site{}, DomainRecord{}, ErrNotFound
	}
	record, err := s.cfg.Store.DomainByHostname(ctx, host)
	if err != nil || record.Status != StatusActive {
		return model.Site{}, DomainRecord{}, ErrNotFound
	}
	site, err := s.cfg.Store.GetSite(ctx, record.SiteID)
	if err != nil || site.ActiveDeploymentID == "" {
		return model.Site{}, DomainRecord{}, ErrNotFound
	}
	return site, record, nil
}

// AskAllowed is the fail-closed decision used by Caddy on-demand TLS.
func (s *Service) AskAllowed(ctx context.Context, rawHost string) bool {
	host, err := Normalize(rawHost)
	if err != nil || s.reserved(host) {
		return false
	}
	record, err := s.cfg.Store.DomainByHostname(ctx, host)
	if err != nil {
		return false
	}
	switch record.Status {
	case StatusVerified, StatusProvisioningTLS, StatusActive:
	default:
		return false
	}
	site, err := s.cfg.Store.GetSite(ctx, record.SiteID)
	return err == nil && site.ActiveDeploymentID != ""
}

func (s *Service) reserved(host string) bool {
	for _, management := range s.cfg.ManagementHosts {
		if strings.EqualFold(management, host) {
			return true
		}
	}
	base := strings.ToLower(strings.TrimSpace(s.cfg.BaseDomain))
	if base != "" && (host == base || strings.HasSuffix(host, "."+base)) {
		return true
	}
	return host == "localhost"
}

func challengeToken() (string, error) {
	buffer := make([]byte, 32)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

// SystemResolver uses the OS resolver.
type SystemResolver struct{}

// LookupHost resolves A/AAAA records.
func (SystemResolver) LookupHost(ctx context.Context, host string) ([]string, error) {
	return net.DefaultResolver.LookupHost(ctx, host)
}

// LookupTXT implements Resolver.
func (SystemResolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	return net.DefaultResolver.LookupTXT(ctx, name)
}

// HTTPSTLSProbe verifies TLS readiness of a custom hostname from the network
// position of this installation: a TCP+TLS handshake to :443 with SNI set to
// the hostname, the presented certificate validated against the trust store and
// against the hostname itself, and no expired certificate. Nothing about the
// HTTP response is inspected — the route to the site does not exist until the
// domain is active, so a 404 during provisioning is expected, not a failure.
type HTTPSTLSProbe struct {
	Timeout time.Duration
	// ServerName overrides the SNI/hostname checked in the certificate; tests
	// use it together with DialAddress to reach a local listener.
	ServerName string
	// DialAddress overrides the TCP target (host:port); empty means the
	// hostname itself on Port.
	DialAddress string
	// Port defaults to 443; tests may point at a local TLS server.
	Port int
	// RootCAs overrides the trust store in tests.
	RootCAs *x509.CertPool
}

// Probe implements TLSProbe.
func (p HTTPSTLSProbe) Probe(ctx context.Context, hostname string) error {
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	port := p.Port
	if port == 0 {
		port = 443
	}
	serverName := p.ServerName
	if serverName == "" {
		serverName = hostname
	}
	address := p.DialAddress
	if address == "" {
		address = net.JoinHostPort(hostname, strconv.Itoa(port))
	}

	dialer := &net.Dialer{Timeout: timeout}
	rawConn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return fmt.Errorf("%w: cannot reach %s: %v", ErrTLS, address, err)
	}
	// The handshake owns the connection from here on.
	conn := tls.Client(rawConn, &tls.Config{
		ServerName:         serverName,
		MinVersion:         tls.VersionTLS12,
		RootCAs:            p.RootCAs,
		ClientSessionCache: nil,
	})
	handshakeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := conn.HandshakeContext(handshakeCtx); err != nil {
		_ = rawConn.Close()
		return fmt.Errorf("%w: TLS handshake for %s failed: %v", ErrTLS, serverName, err)
	}
	defer func() { _ = conn.Close() }()

	state := conn.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return fmt.Errorf("%w: %s presented no certificate", ErrTLS, serverName)
	}
	leaf := state.PeerCertificates[0]
	now := time.Now()
	if now.After(leaf.NotAfter) {
		return fmt.Errorf("%w: certificate for %s expired on %s", ErrTLS, serverName,
			leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	if now.Before(leaf.NotBefore) {
		return fmt.Errorf("%w: certificate for %s is not valid before %s", ErrTLS, serverName,
			leaf.NotBefore.UTC().Format(time.RFC3339))
	}
	// crypto/tls already checks these for a client handshake; re-checking keeps
	// the reason explicit in last_error instead of a generic Handshake failure.
	if err := leaf.VerifyHostname(serverName); err != nil {
		return fmt.Errorf("%w: certificate is not valid for %s: %v", ErrTLS, serverName, err)
	}
	intermediates := x509.NewCertPool()
	for _, cert := range state.PeerCertificates[1:] {
		intermediates.AddCert(cert)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		DNSName:       serverName,
		Intermediates: intermediates,
		Roots:         p.RootCAs,
		CurrentTime:   now,
	}); err != nil {
		return fmt.Errorf("%w: certificate chain for %s is not trusted: %v", ErrTLS, serverName, err)
	}
	return nil
}

// CanonicalHost returns the single public hostname a site is served under: its
// active custom domain when one exists, otherwise <slug>.<base>. A site never
// answers on the slug host while a custom domain serves it.
func (s *Service) CanonicalHost(ctx context.Context, site model.Site) string {
	if host := s.ActiveHost(ctx, site.ID); host != "" {
		return host
	}
	base := strings.ToLower(strings.TrimSpace(s.cfg.BaseDomain))
	if base == "" {
		return ""
	}
	return site.Slug + "." + base
}

// ActiveHost returns the custom domain that currently serves the site, if any.
func (s *Service) ActiveHost(ctx context.Context, siteID string) string {
	records, err := s.cfg.Store.ListDomainsBySite(ctx, siteID)
	if err != nil {
		return ""
	}
	for _, record := range records {
		if record.Status == StatusActive {
			return record.Hostname
		}
	}
	return ""
}

// ShadowedHost returns the custom domain that has replaced <slug>.<base>, or ""
// while the site is still served under its slug host. A retired slug host never
// serves the site: requests to it are redirected to the single public domain, so
// one site is never reachable — or indexed — under two addresses.
func (s *Service) ShadowedHost(ctx context.Context, slug string) string {
	lookup, ok := s.cfg.Store.(siteLookup)
	if !ok || s.cfg.BaseDomain == "" {
		return ""
	}
	site, err := lookup.SiteBySlug(ctx, strings.ToLower(slug))
	if err != nil {
		return ""
	}
	return s.ActiveHost(ctx, site.ID)
}

// SlugShadowed reports whether <slug>.<base> has been retired in favour of a
// custom domain.
func (s *Service) SlugShadowed(ctx context.Context, slug string) bool {
	return s.ShadowedHost(ctx, slug) != ""
}

// PrimaryHost returns the active primary hostname of a site, if any.
func (s *Service) PrimaryHost(ctx context.Context, siteID string) (string, error) {
	records, err := s.cfg.Store.ListDomainsBySite(ctx, siteID)
	if err != nil {
		return "", err
	}
	for _, record := range records {
		if record.IsPrimary && record.Status == StatusActive {
			return record.Hostname, nil
		}
	}
	return "", nil
}
