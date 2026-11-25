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
	"net/http"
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
)

// MaxDomainsPerSite bounds custom domains per site.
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

// TLSProbe verifies that the hostname serves a valid certificate for itself and
// that the site answers through this installation; tests inject a fake.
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
	Addresses []string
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
func (s *Service) promote(ctx context.Context, record DomainRecord) (DomainRecord, error) {
	if s.cfg.TLS != nil {
		if err := s.cfg.TLS.Probe(ctx, record.Hostname); err != nil {
			_, _ = s.cfg.Store.UpdateDomainStatus(ctx, record.ID, record.Status, StatusProvisioningTLS,
				"certificate is not ready yet", true, s.cfg.Now().UTC())
			record.Status = StatusProvisioningTLS
			record.LastError = "certificate is not ready yet"
			return record, nil
		}
	}
	now := s.cfg.Now().UTC()
	if _, err := s.cfg.Store.UpdateDomainStatus(ctx, record.ID, record.Status, StatusActive, "", true, now); err != nil {
		return DomainRecord{}, err
	}
	record.Status = StatusActive
	record.LastError = ""
	return record, nil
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
	return s.cfg.Store.DeleteDomain(ctx, record.ID)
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
	return record, nil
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

// HTTPSTLSProbe verifies the certificate chain/hostname, the HTTPS response and
// the platform instance header. A bare TCP listener on :443 is not enough.
type HTTPSTLSProbe struct {
	Timeout time.Duration
	// RequireHeader must be present with a non-empty value (default X-MCP-Hosting).
	RequireHeader string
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
	header := p.RequireHeader
	if header == "" {
		header = "X-MCP-Hosting"
	}
	port := p.Port
	if port == 0 {
		port = 443
	}
	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{ServerName: hostname, MinVersion: tls.VersionTLS12, RootCAs: p.RootCAs},
			DialContext:     (&net.Dialer{Timeout: timeout}).DialContext,
		},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("https://%s/", net.JoinHostPort(hostname, fmt.Sprintf("%d", port))), nil)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrTLS, err)
	}
	request.Host = hostname
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrTLS, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: site returned HTTP %d", ErrTLS, response.StatusCode)
	}
	if response.Header.Get(header) == "" {
		return fmt.Errorf("%w: response did not come from this installation", ErrTLS)
	}
	return nil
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
