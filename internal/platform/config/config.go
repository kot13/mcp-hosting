// Package config loads, validates and redacts platform configuration.
//
// Precedence is defaults < config file (CONFIG_FILE, JSON) < environment
// (ADR-0009). The same loader is used by the server and the CLI so both see an
// identical configuration.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DefaultConfigFile is used when CONFIG_FILE is not set.
const DefaultConfigFile = "/var/lib/mcp-hosting/config.json"

// Config is the fully resolved runtime configuration.
type Config struct {
	// DataDir holds platform.sqlite and, from later stages, site data.
	DataDir string
	// ConfigFile is the resolved configuration file path (may not exist).
	ConfigFile string
	// HTTPAddr is the management/site listener address.
	HTTPAddr string
	// OperatorAddr is the internal listener for metrics only.
	OperatorAddr string
	// ManagementHosts is the allowlist of management origins (port-insensitive).
	ManagementHosts []string
	// SiteBaseDomain is the base domain for <slug>.<base> site origins.
	SiteBaseDomain string
	// PublicScheme and PublicPort build potential site URLs for the API.
	PublicScheme string
	PublicPort   int
	// TrustedProxyCIDRs lists proxies whose X-Forwarded-* headers are trusted.
	TrustedProxyCIDRs []string

	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	ShutdownTimeout   time.Duration

	HTTPMaxBodyBytes   int64
	RateLimitPerMinute int

	// Website Bundle and hosting limits (stage 002).
	BundleMaxBytes            int64
	BundleMaxExtractedBytes   int64
	BundleMaxFiles            int
	BundleMaxFileBytes        int64
	BundleMaxCompressionRatio int
	UploadTTL                 time.Duration
	PreviewTTL                time.Duration
	DeploymentRetention       int
	DeploymentCleanupGrace    time.Duration
	MaxConcurrentUploads      int
	DiskFreeReserveBytes      int64

	// Stage 003 (Data): per-site databases, public data API and media.
	SiteDBMaxOpen     int
	SiteDBIdleTimeout time.Duration
	SiteDBBusyTimeout time.Duration
	SiteDBQuotaBytes  int64
	MediaQuotaBytes   int64
	MediaMaxBytes     int64
	MediaUploadTTL    time.Duration
	DataQueryTimeout  time.Duration
	DataMaxLimit      int
	DataMaxOffset     int
	// DynamicSitemapMaxURLs bounds the merged sitemap document (A010-17 needs
	// up to 20000 URLs, so this is configurable, not a constant).
	DynamicSitemapMaxURLs       int
	DynamicRequestTimeout       time.Duration
	DynamicSitemapMaxBytes      int
	DynamicMaxConcurrentPerSite int
	// RenderWorkerPath is retained for legacy config compatibility and tests.
	// hosting-server always starts its own isolated worker.
	RenderWorkerPath string
	// RenderWorkers bounds simultaneous render processes.
	RenderWorkers int

	// Stage 004 (MCP): endpoint limits and confirmation tokens.
	MCPEnabled          bool
	MCPMaxRequestBytes  int64
	MCPToolTimeout      time.Duration
	MCPMaxResponseBytes int
	MCPConfirmTTL       time.Duration
	MCPPageSize         int

	// Multi-tenancy and OAuth for MCP.
	OAuthIssuer         string
	OAuthResource       string
	AccountRegistration string
	FormsMaxBody        int64
	SMTPAddr            string
	SMTPFrom            string
	SMTPUsername        string
	SMTPPassword        string
	SMTPInsecure        bool
	// IntegrationAllowPrivateCIDRs is the explicit operator allowlist for
	// Webhook egress. It is never read from a Website Bundle.
	IntegrationAllowPrivateCIDRs []string
	IntegrationSettings          IntegrationSettings
	TLSAskToken                  string
	// Deprecated (ADR-0030): the old on-demand TLS ask endpoint is gone; TLS is
	// terminated in-core by certmagic. These fields are retained only so existing
	// environment files keep loading; they are ignored at runtime.
	TLSAskHosts        []string
	TLSAskRequireProxy bool
	// TLSEnable turns on the self-contained public 80/443 listeners driven by
	// certmagic. When false (local profile), no public listener is opened and no
	// ACME/CA contact is attempted.
	TLSEnable bool
	// AllowExternalProxy opts into terminating TLS at an external reverse proxy
	// (operator's own TLS terminator) instead of in-core. It is the only
	// supported way to keep public_scheme=https with tls_enable=false;
	// X-Forwarded-* is then only honored from trusted_proxy_cidrs.
	AllowExternalProxy bool
	// TLSListenAddr binds the public HTTPS listener (certmagic TLS).
	TLSListenAddr string
	// HTTPListenAddr binds the public HTTP listener (ACME http-01 + HTTPS redirect).
	HTTPListenAddr string
	// ACMEEmail is the ACME account contact email.
	ACMEEmail string
	// ACMECA is the ACME directory URL. Defaults to Let's Encrypt production;
	// tests and private installations point it at staging/local CA.
	ACMECA string
	// ACMEStorageDir holds certmagic FileStorage (certificates, keys, ACME
	// account). Defaults to <DataDir>/certs.
	ACMEStorageDir    string
	BackupKey         string
	BackupExternalDir string
	BackupRetention   int
	BackupInterval    time.Duration
	PublicAddresses   []string

	JobsWorkers      int
	JobsLease        time.Duration
	JobsPollInterval time.Duration
	JobsRetryBase    time.Duration

	SQLiteBusyTimeout  time.Duration
	SQLiteSynchronous  string
	SQLiteMaxOpenConns int

	LogLevel string
	// AllowNonLoopbackBind explicitly permits binding HTTPAddr to a non-loopback
	// address (containers set this; accidental exposure is otherwise refused).
	AllowNonLoopbackBind bool
}

// Default returns the built-in configuration.
func Default() Config {
	return Config{
		DataDir:            "/var/lib/mcp-hosting",
		ConfigFile:         DefaultConfigFile,
		HTTPAddr:           "127.0.0.1:8080",
		OperatorAddr:       "127.0.0.1:9090",
		ManagementHosts:    []string{"localhost", "127.0.0.1"},
		SiteBaseDomain:     "localhost",
		PublicScheme:       "http",
		PublicPort:         8080,
		TrustedProxyCIDRs:  nil,
		ReadHeaderTimeout:  5 * time.Second,
		ReadTimeout:        30 * time.Second,
		WriteTimeout:       30 * time.Second,
		IdleTimeout:        120 * time.Second,
		ShutdownTimeout:    10 * time.Second,
		HTTPMaxBodyBytes:   256 * 1024,
		RateLimitPerMinute: 600,

		BundleMaxBytes:              100 << 20, // 100 MiB ZIP
		BundleMaxExtractedBytes:     500 << 20, // 500 MiB extracted
		BundleMaxFiles:              20000,
		BundleMaxFileBytes:          100 << 20,
		BundleMaxCompressionRatio:   100,
		UploadTTL:                   time.Hour,
		PreviewTTL:                  30 * time.Minute,
		DeploymentRetention:         10,
		DeploymentCleanupGrace:      0,
		MaxConcurrentUploads:        4,
		DiskFreeReserveBytes:        1 << 30, // 1 GiB reserve
		SiteDBMaxOpen:               16,
		SiteDBIdleTimeout:           5 * time.Minute,
		SiteDBBusyTimeout:           5 * time.Second,
		SiteDBQuotaBytes:            1 << 30,
		MediaQuotaBytes:             1 << 30,
		MediaMaxBytes:               25 << 20,
		MediaUploadTTL:              time.Hour,
		DataQueryTimeout:            2 * time.Second,
		DataMaxLimit:                100,
		DataMaxOffset:               10000,
		DynamicSitemapMaxURLs:       10000,
		RenderWorkers:               32,
		DynamicRequestTimeout:       2 * time.Second,
		DynamicSitemapMaxBytes:      10 << 20,
		DynamicMaxConcurrentPerSite: 4,
		MCPEnabled:                  true,
		MCPMaxRequestBytes:          1 << 20,
		MCPToolTimeout:              30 * time.Second,
		MCPMaxResponseBytes:         256 << 10,
		MCPConfirmTTL:               5 * time.Minute,
		MCPPageSize:                 50,
		OAuthIssuer:                 "http://localhost:8080",
		OAuthResource:               "http://localhost:8080/mcp",
		AccountRegistration:         "invite",
		FormsMaxBody:                64 << 10,
		IntegrationSettings:         DefaultIntegrationSettings(),
		BackupRetention:             7,
		BackupInterval:              24 * time.Hour,
		TLSAskHosts:                 []string{"core"},
		TLSEnable:                   false,
		TLSListenAddr:               "0.0.0.0:443",
		HTTPListenAddr:              "0.0.0.0:80",
		ACMECA:                      "https://acme-v02.api.letsencrypt.org/directory",
		JobsWorkers:                 2,
		JobsLease:                   60 * time.Second,
		JobsPollInterval:            time.Second,
		JobsRetryBase:               10 * time.Second,
		SQLiteBusyTimeout:           5 * time.Second,
		SQLiteSynchronous:           "NORMAL",
		SQLiteMaxOpenConns:          8,
		LogLevel:                    "info",
	}
}

// Load resolves configuration from the given environment accessor.
func Load(getenv func(string) (string, bool)) (Config, error) {
	cfg := Default()

	if path, ok := getenv("CONFIG_FILE"); ok && strings.TrimSpace(path) != "" {
		cfg.ConfigFile = strings.TrimSpace(path)
	}
	if err := applyFile(&cfg); err != nil {
		return Config{}, err
	}
	if err := applyEnv(&cfg, getenv); err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// LoadFromEnv is Load over the process environment.
func LoadFromEnv() (Config, error) { return Load(os.LookupEnv) }

type fileConfig struct {
	DataDir                   *string   `json:"data_dir"`
	HTTPAddr                  *string   `json:"http_addr"`
	OperatorAddr              *string   `json:"operator_addr"`
	ManagementHosts           *[]string `json:"management_hosts"`
	SiteBaseDomain            *string   `json:"site_base_domain"`
	PublicScheme              *string   `json:"public_scheme"`
	PublicPort                *int      `json:"public_port"`
	TrustedProxyCIDRs         *[]string `json:"trusted_proxy_cidrs"`
	ReadHeaderTimeoutMS       *int      `json:"read_header_timeout_ms"`
	ReadTimeoutMS             *int      `json:"read_timeout_ms"`
	WriteTimeoutMS            *int      `json:"write_timeout_ms"`
	IdleTimeoutMS             *int      `json:"idle_timeout_ms"`
	ShutdownTimeoutMS         *int      `json:"shutdown_timeout_ms"`
	HTTPMaxBodyBytes          *int64    `json:"http_max_body_bytes"`
	RateLimitPerMinute        *int      `json:"rate_limit_per_minute"`
	BundleMaxBytes            *int64    `json:"bundle_max_bytes"`
	BundleMaxExtractedBytes   *int64    `json:"bundle_max_extracted_bytes"`
	BundleMaxFiles            *int      `json:"bundle_max_files"`
	BundleMaxFileBytes        *int64    `json:"bundle_max_file_bytes"`
	BundleMaxCompressionRatio *int      `json:"bundle_max_compression_ratio"`
	UploadTTLMS               *int      `json:"upload_ttl_ms"`
	PreviewTTLMS              *int      `json:"preview_ttl_ms"`
	DeploymentRetention       *int      `json:"deployment_retention"`
	DeploymentCleanupGraceMS  *int      `json:"deployment_cleanup_grace_ms"`
	MaxConcurrentUploads      *int      `json:"max_concurrent_uploads"`
	DiskFreeReserveBytes      *int64    `json:"disk_free_reserve_bytes"`
	SiteDBMaxOpen             *int      `json:"sitedb_max_open"`
	SiteDBIdleTimeoutMS       *int      `json:"sitedb_idle_timeout_ms"`
	SiteDBBusyTimeoutMS       *int      `json:"sitedb_busy_timeout_ms"`
	SiteDBQuotaBytes          *int64    `json:"sitedb_quota_bytes"`
	MediaQuotaBytes           *int64    `json:"media_quota_bytes"`
	MediaMaxBytes             *int64    `json:"media_max_bytes"`
	MediaUploadTTLMS          *int      `json:"media_upload_ttl_ms"`
	DataQueryTimeoutMS        *int      `json:"data_query_timeout_ms"`
	DataMaxLimit              *int      `json:"data_max_limit"`
	DataMaxOffset             *int      `json:"data_max_offset"`

	DynamicSitemapMaxURLs       *int    `json:"dynamic_sitemap_max_urls"`
	DynamicSitemapMaxBytes      *int    `json:"dynamic_sitemap_max_bytes"`
	DynamicMaxConcurrentPerSite *int    `json:"dynamic_max_concurrent_per_site"`
	DynamicRequestTimeout       *string `json:"dynamic_request_timeout"`
	RenderWorkerPath            *string `json:"render_worker_path"`
	RenderWorkers               *int    `json:"render_workers"`

	MCPEnabled                      *bool     `json:"mcp_enabled"`
	MCPMaxRequestBytes              *int64    `json:"mcp_max_request_bytes"`
	MCPToolTimeoutMS                *int      `json:"mcp_tool_timeout_ms"`
	MCPMaxResponseBytes             *int      `json:"mcp_max_response_bytes"`
	MCPConfirmTTLMS                 *int      `json:"mcp_confirm_ttl_ms"`
	MCPPageSize                     *int      `json:"mcp_page_size"`
	OAuthIssuer                     *string   `json:"oauth_issuer"`
	OAuthResource                   *string   `json:"oauth_resource"`
	AccountRegistration             *string   `json:"account_registration"`
	FormsMaxBody                    *int64    `json:"forms_max_body"`
	SMTPAddr                        *string   `json:"smtp_addr"`
	SMTPFrom                        *string   `json:"smtp_from"`
	SMTPInsecure                    *bool     `json:"smtp_insecure"`
	IntegrationAllowPrivateCIDRs    *[]string `json:"integration_allow_private_cidrs"`
	IntegrationWorkers              *int      `json:"integration_workers"`
	IntegrationPerSite              *int      `json:"integration_per_site"`
	IntegrationPerIntegration       *int      `json:"integration_per_integration"`
	IntegrationBatch                *int      `json:"integration_batch"`
	IntegrationMaxAttempts          *int      `json:"integration_max_attempts"`
	IntegrationRetryBaseMS          *int      `json:"integration_retry_base_ms"`
	IntegrationRetryMaxMS           *int      `json:"integration_retry_max_ms"`
	IntegrationAttemptTimeoutMS     *int      `json:"integration_attempt_timeout_ms"`
	IntegrationPollIntervalMS       *int      `json:"integration_poll_interval_ms"`
	IntegrationRetentionDeliveredMS *int      `json:"integration_retention_delivered_ms"`
	IntegrationRetentionFailedMS    *int      `json:"integration_retention_failed_ms"`
	TLSAskRequireProxy              *bool     `json:"tls_ask_require_proxy"`
	TLSAskHosts                     *[]string `json:"tls_ask_hosts"`
	TLSEnable                       *bool     `json:"tls_enable"`
	AllowExternalProxy              *bool     `json:"allow_external_proxy"`
	TLSListenAddr                   *string   `json:"tls_listen_addr"`
	HTTPListenAddr                  *string   `json:"http_listen_addr"`
	ACMEEmail                       *string   `json:"acme_email"`
	ACMECA                          *string   `json:"acme_ca"`
	ACMEStorageDir                  *string   `json:"acme_storage_dir"`
	PublicAddresses                 *[]string `json:"public_addresses"`
	BackupExternalDir               *string   `json:"backup_external_dir"`
	BackupRetention                 *int      `json:"backup_retention"`
	BackupIntervalHours             *int      `json:"backup_interval_hours"`
	JobsWorkers                     *int      `json:"jobs_workers"`
	JobsLeaseMS                     *int      `json:"jobs_lease_ms"`
	JobsPollIntervalMS              *int      `json:"jobs_poll_interval_ms"`
	JobsRetryBaseMS                 *int      `json:"jobs_retry_base_ms"`
	SQLiteBusyTimeoutMS             *int      `json:"sqlite_busy_timeout_ms"`
	SQLiteSynchronous               *string   `json:"sqlite_synchronous"`
	SQLiteMaxOpenConns              *int      `json:"sqlite_max_open_conns"`
	LogLevel                        *string   `json:"log_level"`
	AllowNonLoopback                *bool     `json:"allow_non_loopback_bind"`
}

func applyFile(cfg *Config) error {
	body, err := os.ReadFile(cfg.ConfigFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// The file is optional unless the default path was explicitly
			// overridden; a missing default is a normal first-run state.
			if cfg.ConfigFile != DefaultConfigFile {
				return fmt.Errorf("config: read %s: %w", cfg.ConfigFile, err)
			}
			return nil
		}
		return fmt.Errorf("config: read %s: %w", cfg.ConfigFile, err)
	}

	var fc fileConfig
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fc); err != nil {
		return fmt.Errorf("config: parse %s: %w", cfg.ConfigFile, err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("config: parse %s: trailing data after JSON object", cfg.ConfigFile)
	}

	if fc.DataDir != nil {
		cfg.DataDir = *fc.DataDir
	}
	if fc.HTTPAddr != nil {
		cfg.HTTPAddr = *fc.HTTPAddr
	}
	if fc.OperatorAddr != nil {
		cfg.OperatorAddr = *fc.OperatorAddr
	}
	if fc.ManagementHosts != nil {
		cfg.ManagementHosts = *fc.ManagementHosts
	}
	if fc.SiteBaseDomain != nil {
		cfg.SiteBaseDomain = *fc.SiteBaseDomain
	}
	if fc.PublicScheme != nil {
		cfg.PublicScheme = *fc.PublicScheme
	}
	if fc.PublicPort != nil {
		cfg.PublicPort = *fc.PublicPort
	}
	if fc.TrustedProxyCIDRs != nil {
		cfg.TrustedProxyCIDRs = *fc.TrustedProxyCIDRs
	}
	applyMS := func(dst *time.Duration, src *int) {
		if src != nil {
			*dst = time.Duration(*src) * time.Millisecond
		}
	}
	applyMS(&cfg.ReadHeaderTimeout, fc.ReadHeaderTimeoutMS)
	applyMS(&cfg.ReadTimeout, fc.ReadTimeoutMS)
	applyMS(&cfg.WriteTimeout, fc.WriteTimeoutMS)
	applyMS(&cfg.IdleTimeout, fc.IdleTimeoutMS)
	applyMS(&cfg.ShutdownTimeout, fc.ShutdownTimeoutMS)
	applyMS(&cfg.JobsLease, fc.JobsLeaseMS)
	applyMS(&cfg.JobsPollInterval, fc.JobsPollIntervalMS)
	applyMS(&cfg.JobsRetryBase, fc.JobsRetryBaseMS)
	applyMS(&cfg.SQLiteBusyTimeout, fc.SQLiteBusyTimeoutMS)
	if fc.HTTPMaxBodyBytes != nil {
		cfg.HTTPMaxBodyBytes = *fc.HTTPMaxBodyBytes
	}
	if fc.RateLimitPerMinute != nil {
		cfg.RateLimitPerMinute = *fc.RateLimitPerMinute
	}
	if fc.BundleMaxBytes != nil {
		cfg.BundleMaxBytes = *fc.BundleMaxBytes
	}
	if fc.BundleMaxExtractedBytes != nil {
		cfg.BundleMaxExtractedBytes = *fc.BundleMaxExtractedBytes
	}
	if fc.BundleMaxFiles != nil {
		cfg.BundleMaxFiles = *fc.BundleMaxFiles
	}
	if fc.BundleMaxFileBytes != nil {
		cfg.BundleMaxFileBytes = *fc.BundleMaxFileBytes
	}
	if fc.BundleMaxCompressionRatio != nil {
		cfg.BundleMaxCompressionRatio = *fc.BundleMaxCompressionRatio
	}
	applyMS(&cfg.UploadTTL, fc.UploadTTLMS)
	applyMS(&cfg.PreviewTTL, fc.PreviewTTLMS)
	applyMS(&cfg.DeploymentCleanupGrace, fc.DeploymentCleanupGraceMS)
	if fc.DeploymentRetention != nil {
		cfg.DeploymentRetention = *fc.DeploymentRetention
	}
	if fc.MaxConcurrentUploads != nil {
		cfg.MaxConcurrentUploads = *fc.MaxConcurrentUploads
	}
	if fc.DiskFreeReserveBytes != nil {
		cfg.DiskFreeReserveBytes = *fc.DiskFreeReserveBytes
	}
	if fc.SiteDBMaxOpen != nil {
		cfg.SiteDBMaxOpen = *fc.SiteDBMaxOpen
	}
	applyMS(&cfg.SiteDBIdleTimeout, fc.SiteDBIdleTimeoutMS)
	applyMS(&cfg.SiteDBBusyTimeout, fc.SiteDBBusyTimeoutMS)
	if fc.SiteDBQuotaBytes != nil {
		cfg.SiteDBQuotaBytes = *fc.SiteDBQuotaBytes
	}
	if fc.MediaQuotaBytes != nil {
		cfg.MediaQuotaBytes = *fc.MediaQuotaBytes
	}
	if fc.MediaMaxBytes != nil {
		cfg.MediaMaxBytes = *fc.MediaMaxBytes
	}
	applyMS(&cfg.MediaUploadTTL, fc.MediaUploadTTLMS)
	applyMS(&cfg.DataQueryTimeout, fc.DataQueryTimeoutMS)
	if fc.DataMaxLimit != nil {
		cfg.DataMaxLimit = *fc.DataMaxLimit
	}
	if fc.DataMaxOffset != nil {
		cfg.DataMaxOffset = *fc.DataMaxOffset
	}
	if fc.DynamicSitemapMaxURLs != nil {
		cfg.DynamicSitemapMaxURLs = *fc.DynamicSitemapMaxURLs
	}
	if fc.DynamicSitemapMaxBytes != nil {
		cfg.DynamicSitemapMaxBytes = *fc.DynamicSitemapMaxBytes
	}
	if fc.DynamicMaxConcurrentPerSite != nil {
		cfg.DynamicMaxConcurrentPerSite = *fc.DynamicMaxConcurrentPerSite
	}
	if fc.DynamicRequestTimeout != nil {
		d, err := time.ParseDuration(*fc.DynamicRequestTimeout)
		if err != nil {
			return fmt.Errorf("dynamic_request_timeout: %w", err)
		}
		cfg.DynamicRequestTimeout = d
	}
	if fc.RenderWorkerPath != nil {
		cfg.RenderWorkerPath = *fc.RenderWorkerPath
	}
	if fc.RenderWorkers != nil {
		cfg.RenderWorkers = *fc.RenderWorkers
	}
	if fc.MCPEnabled != nil {
		cfg.MCPEnabled = *fc.MCPEnabled
	}
	if fc.MCPMaxRequestBytes != nil {
		cfg.MCPMaxRequestBytes = *fc.MCPMaxRequestBytes
	}
	applyMS(&cfg.MCPToolTimeout, fc.MCPToolTimeoutMS)
	if fc.MCPMaxResponseBytes != nil {
		cfg.MCPMaxResponseBytes = *fc.MCPMaxResponseBytes
	}
	applyMS(&cfg.MCPConfirmTTL, fc.MCPConfirmTTLMS)
	if fc.MCPPageSize != nil {
		cfg.MCPPageSize = *fc.MCPPageSize
	}
	if fc.OAuthIssuer != nil {
		cfg.OAuthIssuer = *fc.OAuthIssuer
	}
	if fc.OAuthResource != nil {
		cfg.OAuthResource = *fc.OAuthResource
	}
	if fc.AccountRegistration != nil {
		cfg.AccountRegistration = *fc.AccountRegistration
	}
	if fc.FormsMaxBody != nil {
		cfg.FormsMaxBody = *fc.FormsMaxBody
	}
	if fc.SMTPAddr != nil {
		cfg.SMTPAddr = *fc.SMTPAddr
	}
	if fc.SMTPFrom != nil {
		cfg.SMTPFrom = *fc.SMTPFrom
	}
	if fc.SMTPInsecure != nil {
		cfg.SMTPInsecure = *fc.SMTPInsecure
	}
	if fc.IntegrationAllowPrivateCIDRs != nil {
		cfg.IntegrationAllowPrivateCIDRs = append([]string(nil), (*fc.IntegrationAllowPrivateCIDRs)...)
	}
	if fc.IntegrationWorkers != nil {
		cfg.IntegrationSettings.Workers = *fc.IntegrationWorkers
	}
	if fc.IntegrationPerSite != nil {
		cfg.IntegrationSettings.PerSite = *fc.IntegrationPerSite
	}
	if fc.IntegrationPerIntegration != nil {
		cfg.IntegrationSettings.PerIntegration = *fc.IntegrationPerIntegration
	}
	if fc.IntegrationBatch != nil {
		cfg.IntegrationSettings.Batch = *fc.IntegrationBatch
	}
	if fc.IntegrationMaxAttempts != nil {
		cfg.IntegrationSettings.MaxAttempts = *fc.IntegrationMaxAttempts
	}
	applyMS(&cfg.IntegrationSettings.RetryBase, fc.IntegrationRetryBaseMS)
	applyMS(&cfg.IntegrationSettings.RetryMax, fc.IntegrationRetryMaxMS)
	applyMS(&cfg.IntegrationSettings.AttemptTimeout, fc.IntegrationAttemptTimeoutMS)
	applyMS(&cfg.IntegrationSettings.PollInterval, fc.IntegrationPollIntervalMS)
	applyMS(&cfg.IntegrationSettings.RetentionDelivered, fc.IntegrationRetentionDeliveredMS)
	applyMS(&cfg.IntegrationSettings.RetentionFailed, fc.IntegrationRetentionFailedMS)
	if fc.TLSAskRequireProxy != nil {
		cfg.TLSAskRequireProxy = *fc.TLSAskRequireProxy
	}
	if fc.TLSAskHosts != nil {
		cfg.TLSAskHosts = *fc.TLSAskHosts
	}
	if fc.TLSEnable != nil {
		cfg.TLSEnable = *fc.TLSEnable
	}
	if fc.AllowExternalProxy != nil {
		cfg.AllowExternalProxy = *fc.AllowExternalProxy
	}
	if fc.TLSListenAddr != nil {
		cfg.TLSListenAddr = *fc.TLSListenAddr
	}
	if fc.HTTPListenAddr != nil {
		cfg.HTTPListenAddr = *fc.HTTPListenAddr
	}
	if fc.ACMEEmail != nil {
		cfg.ACMEEmail = *fc.ACMEEmail
	}
	if fc.ACMECA != nil {
		cfg.ACMECA = *fc.ACMECA
	}
	if fc.ACMEStorageDir != nil {
		cfg.ACMEStorageDir = *fc.ACMEStorageDir
	}
	if fc.BackupExternalDir != nil {
		cfg.BackupExternalDir = *fc.BackupExternalDir
	}
	if fc.BackupRetention != nil {
		cfg.BackupRetention = *fc.BackupRetention
	}
	if fc.BackupIntervalHours != nil {
		cfg.BackupInterval = time.Duration(*fc.BackupIntervalHours) * time.Hour
	}
	if fc.JobsWorkers != nil {
		cfg.JobsWorkers = *fc.JobsWorkers
	}
	if fc.SQLiteSynchronous != nil {
		cfg.SQLiteSynchronous = *fc.SQLiteSynchronous
	}
	if fc.SQLiteMaxOpenConns != nil {
		cfg.SQLiteMaxOpenConns = *fc.SQLiteMaxOpenConns
	}
	if fc.LogLevel != nil {
		cfg.LogLevel = *fc.LogLevel
	}
	if fc.AllowNonLoopback != nil {
		cfg.AllowNonLoopbackBind = *fc.AllowNonLoopback
	}
	return nil
}

func applyEnv(cfg *Config, getenv func(string) (string, bool)) error {
	str := func(key string, dst *string) {
		if v, ok := getenv(key); ok && strings.TrimSpace(v) != "" {
			*dst = strings.TrimSpace(v)
		}
	}
	list := func(key string, dst *[]string) {
		if v, ok := getenv(key); ok {
			if strings.TrimSpace(v) == "" {
				*dst = nil
				return
			}
			parts := strings.Split(v, ",")
			out := make([]string, 0, len(parts))
			for _, part := range parts {
				if p := strings.TrimSpace(part); p != "" {
					out = append(out, p)
				}
			}
			*dst = out
		}
	}
	intVal := func(key string, dst *int) error {
		v, ok := getenv(key)
		if !ok || strings.TrimSpace(v) == "" {
			return nil
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("config: %s must be an integer", key)
		}
		*dst = n
		return nil
	}
	durationVal := func(key string, dst *time.Duration) error {
		v, ok := getenv(key)
		if !ok || strings.TrimSpace(v) == "" {
			return nil
		}
		d, err := time.ParseDuration(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("config: %s must be a duration (e.g. 5s)", key)
		}
		*dst = d
		return nil
	}
	boolVal := func(key string, dst *bool) error {
		v, ok := getenv(key)
		if !ok || strings.TrimSpace(v) == "" {
			return nil
		}
		parsed, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("config: %s must be a boolean", key)
		}
		*dst = parsed
		return nil
	}
	int64Val := func(key string, dst *int64) error {
		v, ok := getenv(key)
		if !ok || strings.TrimSpace(v) == "" {
			return nil
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return fmt.Errorf("config: %s must be an integer", key)
		}
		*dst = n
		return nil
	}

	str("OAUTH_ISSUER", &cfg.OAuthIssuer)
	str("OAUTH_RESOURCE", &cfg.OAuthResource)
	str("ACCOUNT_REGISTRATION", &cfg.AccountRegistration)
	str("SMTP_ADDR", &cfg.SMTPAddr)
	str("SMTP_FROM", &cfg.SMTPFrom)
	str("SMTP_USERNAME", &cfg.SMTPUsername)
	str("SMTP_PASSWORD", &cfg.SMTPPassword)
	str("TLS_ASK_TOKEN", &cfg.TLSAskToken)
	list("TLS_ASK_HOSTS", &cfg.TLSAskHosts)
	str("TLS_LISTEN_ADDR", &cfg.TLSListenAddr)
	str("HTTP_LISTEN_ADDR", &cfg.HTTPListenAddr)
	str("ACME_EMAIL", &cfg.ACMEEmail)
	str("ACME_CA", &cfg.ACMECA)
	str("ACME_STORAGE_DIR", &cfg.ACMEStorageDir)
	list("PUBLIC_ADDRESSES", &cfg.PublicAddresses)
	str("BACKUP_KEY", &cfg.BackupKey)
	str("BACKUP_EXTERNAL_DIR", &cfg.BackupExternalDir)
	str("DATA_DIR", &cfg.DataDir)
	str("RENDER_WORKER_PATH", &cfg.RenderWorkerPath)
	str("HTTP_ADDR", &cfg.HTTPAddr)
	str("OPERATOR_ADDR", &cfg.OperatorAddr)
	list("MANAGEMENT_HOSTS", &cfg.ManagementHosts)
	str("SITE_BASE_DOMAIN", &cfg.SiteBaseDomain)
	str("PUBLIC_SCHEME", &cfg.PublicScheme)
	str("SQLITE_SYNCHRONOUS", &cfg.SQLiteSynchronous)
	str("LOG_LEVEL", &cfg.LogLevel)
	list("TRUSTED_PROXY_CIDRS", &cfg.TrustedProxyCIDRs)
	list("INTEGRATION_ALLOW_PRIVATE_CIDRS", &cfg.IntegrationAllowPrivateCIDRs)

	steps := []error{
		intVal("PUBLIC_PORT", &cfg.PublicPort),
		intVal("RATE_LIMIT_PER_MINUTE", &cfg.RateLimitPerMinute),
		intVal("JOBS_WORKERS", &cfg.JobsWorkers),
		intVal("INTEGRATION_WORKERS", &cfg.IntegrationSettings.Workers),
		intVal("INTEGRATION_PER_SITE", &cfg.IntegrationSettings.PerSite),
		intVal("INTEGRATION_PER_INTEGRATION", &cfg.IntegrationSettings.PerIntegration),
		intVal("INTEGRATION_BATCH", &cfg.IntegrationSettings.Batch),
		intVal("INTEGRATION_MAX_ATTEMPTS", &cfg.IntegrationSettings.MaxAttempts),
		durationVal("INTEGRATION_RETRY_BASE", &cfg.IntegrationSettings.RetryBase),
		durationVal("INTEGRATION_RETRY_MAX", &cfg.IntegrationSettings.RetryMax),
		durationVal("INTEGRATION_ATTEMPT_TIMEOUT", &cfg.IntegrationSettings.AttemptTimeout),
		durationVal("INTEGRATION_POLL_INTERVAL", &cfg.IntegrationSettings.PollInterval),
		durationVal("INTEGRATION_RETENTION_DELIVERED", &cfg.IntegrationSettings.RetentionDelivered),
		durationVal("INTEGRATION_RETENTION_FAILED", &cfg.IntegrationSettings.RetentionFailed),
		intVal("SQLITE_MAX_OPEN_CONNS", &cfg.SQLiteMaxOpenConns),
		durationVal("HTTP_READ_HEADER_TIMEOUT", &cfg.ReadHeaderTimeout),
		durationVal("HTTP_READ_TIMEOUT", &cfg.ReadTimeout),
		durationVal("HTTP_WRITE_TIMEOUT", &cfg.WriteTimeout),
		durationVal("HTTP_IDLE_TIMEOUT", &cfg.IdleTimeout),
		durationVal("HTTP_SHUTDOWN_TIMEOUT", &cfg.ShutdownTimeout),
		durationVal("JOBS_LEASE", &cfg.JobsLease),
		durationVal("JOBS_POLL_INTERVAL", &cfg.JobsPollInterval),
		durationVal("JOBS_RETRY_BASE", &cfg.JobsRetryBase),
		durationVal("SQLITE_BUSY_TIMEOUT", &cfg.SQLiteBusyTimeout),
		durationVal("UPLOAD_TTL", &cfg.UploadTTL),
		durationVal("PREVIEW_TTL", &cfg.PreviewTTL),
		durationVal("DEPLOYMENT_CLEANUP_GRACE", &cfg.DeploymentCleanupGrace),
		durationVal("SITEDB_IDLE_TIMEOUT", &cfg.SiteDBIdleTimeout),
		durationVal("SITEDB_BUSY_TIMEOUT", &cfg.SiteDBBusyTimeout),
		durationVal("MEDIA_UPLOAD_TTL", &cfg.MediaUploadTTL),
		durationVal("DATA_QUERY_TIMEOUT", &cfg.DataQueryTimeout),
		durationVal("MCP_TOOL_TIMEOUT", &cfg.MCPToolTimeout),
		durationVal("MCP_CONFIRM_TTL", &cfg.MCPConfirmTTL),
		boolVal("MCP_ENABLED", &cfg.MCPEnabled),
		int64Val("MCP_MAX_REQUEST_BYTES", &cfg.MCPMaxRequestBytes),
		intVal("MCP_MAX_RESPONSE_BYTES", &cfg.MCPMaxResponseBytes),
		intVal("MCP_PAGE_SIZE", &cfg.MCPPageSize),
		int64Val("FORMS_MAX_BODY", &cfg.FormsMaxBody),
		intVal("BACKUP_RETENTION", &cfg.BackupRetention),
		durationVal("BACKUP_INTERVAL", &cfg.BackupInterval),
		boolVal("SMTP_INSECURE", &cfg.SMTPInsecure),
		boolVal("TLS_ASK_REQUIRE_PROXY", &cfg.TLSAskRequireProxy),
		boolVal("TLS_ENABLE", &cfg.TLSEnable),
		boolVal("ALLOW_EXTERNAL_PROXY", &cfg.AllowExternalProxy),
		// str is applied below, before the step list is evaluated.
		intVal("SITEDB_MAX_OPEN", &cfg.SiteDBMaxOpen),
		intVal("DATA_MAX_LIMIT", &cfg.DataMaxLimit),
		intVal("DATA_MAX_OFFSET", &cfg.DataMaxOffset),
		intVal("DYNAMIC_SITEMAP_MAX_URLS", &cfg.DynamicSitemapMaxURLs),
		intVal("RENDER_WORKERS", &cfg.RenderWorkers),
		intVal("DYNAMIC_MAX_CONCURRENT_GLOBAL", &cfg.RenderWorkers),
		intVal("DYNAMIC_MAX_CONCURRENT_PER_SITE", &cfg.DynamicMaxConcurrentPerSite),
		intVal("DYNAMIC_SITEMAP_MAX_BYTES", &cfg.DynamicSitemapMaxBytes),
		durationVal("DYNAMIC_REQUEST_TIMEOUT", &cfg.DynamicRequestTimeout),
		intVal("BUNDLE_MAX_FILES", &cfg.BundleMaxFiles),
		intVal("BUNDLE_MAX_COMPRESSION_RATIO", &cfg.BundleMaxCompressionRatio),
		intVal("DEPLOYMENT_RETENTION", &cfg.DeploymentRetention),
		intVal("MAX_CONCURRENT_UPLOADS", &cfg.MaxConcurrentUploads),
	}
	for _, err := range steps {
		if err != nil {
			return err
		}
	}

	for key, dst := range map[string]*int64{
		"BUNDLE_MAX_BYTES":           &cfg.BundleMaxBytes,
		"BUNDLE_MAX_EXTRACTED_BYTES": &cfg.BundleMaxExtractedBytes,
		"BUNDLE_MAX_FILE_BYTES":      &cfg.BundleMaxFileBytes,
		"DISK_FREE_RESERVE_BYTES":    &cfg.DiskFreeReserveBytes,
		"SITEDB_QUOTA_BYTES":         &cfg.SiteDBQuotaBytes,
		"MEDIA_QUOTA_BYTES":          &cfg.MediaQuotaBytes,
		"MEDIA_MAX_BYTES":            &cfg.MediaMaxBytes,
	} {
		if err := int64Val(key, dst); err != nil {
			return err
		}
	}
	if v, ok := getenv("HTTP_MAX_BODY_BYTES"); ok && strings.TrimSpace(v) != "" {
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return errors.New("config: HTTP_MAX_BODY_BYTES must be an integer")
		}
		cfg.HTTPMaxBodyBytes = n
	}
	if v, ok := getenv("ALLOW_NON_LOOPBACK_BIND"); ok && strings.TrimSpace(v) != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return errors.New("config: ALLOW_NON_LOOPBACK_BIND must be a boolean")
		}
		cfg.AllowNonLoopbackBind = b
	}
	return nil
}

var dnsNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

// Validate rejects configurations that would be unsafe or ambiguous.
func (c Config) Validate() error {
	if err := c.IntegrationSettings.validate(); err != nil {
		return err
	}
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	if strings.TrimSpace(c.DataDir) == "" {
		add("data_dir must not be empty")
	} else if !filepath.IsAbs(c.DataDir) {
		add("data_dir must be an absolute path")
	}

	if err := validateAddr("http_addr", c.HTTPAddr, &c.AllowNonLoopbackBind); err != nil {
		add("%v", err)
	}
	if err := validateAddr("operator_addr", c.OperatorAddr, nil); err != nil {
		add("%v", err)
	}

	// Self-contained TLS (ADR-0030). The addresses are always well-formed so a
	// misconfigured public listener never binds a surprising address.
	if err := validateHostPort("tls_listen_addr", c.TLSListenAddr); err != nil {
		add("%v", err)
	}
	if err := validateHostPort("http_listen_addr", c.HTTPListenAddr); err != nil {
		add("%v", err)
	}
	// Listener ports must be unique (FR-205). The always-bound listeners
	// (http_addr, operator_addr) are checked in every mode; the public TLS
	// listeners are included only when TLS is enabled. Ports are compared
	// numerically, so :8080 and :08080 collide.
	active := []struct{ name, addr string }{
		{"http_addr", c.HTTPAddr},
		{"operator_addr", c.OperatorAddr},
	}
	if c.TLSEnable {
		active = append(active,
			struct{ name, addr string }{"tls_listen_addr", c.TLSListenAddr},
			struct{ name, addr string }{"http_listen_addr", c.HTTPListenAddr},
		)
	}
	for i := 0; i < len(active); i++ {
		for j := i + 1; j < len(active); j++ {
			if listenersConflict(active[i].addr, active[j].addr) {
				add("%s and %s conflict on port: %s vs %s", active[i].name, active[j].name, active[i].addr, active[j].addr)
			}
		}
	}
	if c.TLSEnable {
		if err := validateACMEDirectory("acme_ca", c.ACMECA); err != nil {
			add("%v", err)
		}
		if isPublicCA(c.ACMECA) && strings.TrimSpace(c.ACMEEmail) == "" {
			// A public CA requires an account email for expiry notices and abuse
			// contact; a local/staging CA does not.
			add("tls_enable with a public ACME CA requires acme_email")
		}
	} else if c.PublicScheme == "https" && !c.AllowExternalProxy {
		// HTTPS URLs without in-core TLS and without an explicit external
		// reverse-proxy opt-in would advertise endpoints that never listen.
		add("public_scheme=https requires tls_enable=true (or allow_external_proxy=true for an external TLS terminator)")
	}
	if c.ACMEStorageDir != "" {
		if !filepath.IsAbs(c.ACMEStorageDir) {
			add("acme_storage_dir must be an absolute path")
		}
	}

	if len(c.ManagementHosts) == 0 {
		add("management_hosts must not be empty")
	}
	seen := make(map[string]struct{}, len(c.ManagementHosts))
	for _, raw := range c.ManagementHosts {
		host := strings.ToLower(strings.TrimSpace(raw))
		if host != raw {
			add("management_hosts entry %q must be lowercase without spaces", raw)
		}
		if !dnsNamePattern.MatchString(host) && net.ParseIP(host) == nil {
			add("management_hosts entry %q must be a bare hostname or IP address", raw)
		}
		if _, dup := seen[host]; dup {
			add("management_hosts entry %q is duplicated", raw)
		}
		seen[host] = struct{}{}
	}

	baseDomain := strings.ToLower(strings.TrimSpace(c.SiteBaseDomain))
	if !dnsNamePattern.MatchString(baseDomain) {
		add("site_base_domain %q must be a DNS name", c.SiteBaseDomain)
	}
	for _, host := range c.ManagementHosts {
		if strings.HasSuffix(host, "."+baseDomain) {
			add("management host %q is inside site_base_domain %q and would be shadowed by the site origin rule", host, baseDomain)
		}
	}

	if c.PublicScheme != "http" && c.PublicScheme != "https" {
		add("public_scheme must be http or https")
	}
	if c.PublicPort < 1 || c.PublicPort > 65535 {
		add("public_port must be between 1 and 65535")
	}

	for _, raw := range c.TrustedProxyCIDRs {
		if _, _, err := net.ParseCIDR(strings.TrimSpace(raw)); err != nil {
			add("trusted_proxy_cidrs entry %q is not a CIDR", raw)
		}
	}

	positiveDurations := map[string]time.Duration{
		"read_header_timeout": c.ReadHeaderTimeout,
		"read_timeout":        c.ReadTimeout,
		"write_timeout":       c.WriteTimeout,
		"idle_timeout":        c.IdleTimeout,
		"shutdown_timeout":    c.ShutdownTimeout,
		"jobs_lease":          c.JobsLease,
		"jobs_poll_interval":  c.JobsPollInterval,
		"jobs_retry_base":     c.JobsRetryBase,
		"sqlite_busy_timeout": c.SQLiteBusyTimeout,
	}
	for name, value := range positiveDurations {
		if value <= 0 {
			add("%s must be positive", name)
		}
	}

	if c.HTTPMaxBodyBytes <= 0 {
		add("http_max_body_bytes must be positive")
	}
	if c.RateLimitPerMinute < 0 {
		add("rate_limit_per_minute must not be negative")
	}
	if c.BundleMaxBytes < 1024 {
		add("bundle_max_bytes must be at least 1024")
	}
	if c.BundleMaxExtractedBytes < c.BundleMaxBytes {
		add("bundle_max_extracted_bytes must be >= bundle_max_bytes")
	}
	if c.BundleMaxFiles < 1 || c.BundleMaxFiles > 1000000 {
		add("bundle_max_files must be between 1 and 1000000")
	}
	if c.BundleMaxFileBytes < 1 {
		add("bundle_max_file_bytes must be positive")
	}
	if c.BundleMaxCompressionRatio < 1 || c.BundleMaxCompressionRatio > 100000 {
		add("bundle_max_compression_ratio must be between 1 and 100000")
	}
	if c.UploadTTL < time.Minute || c.UploadTTL > 24*time.Hour {
		add("upload_ttl must be between 1m and 24h")
	}
	if c.PreviewTTL < time.Minute || c.PreviewTTL > 24*time.Hour {
		add("preview_ttl must be between 1m and 24h")
	}
	if c.DeploymentRetention < 2 || c.DeploymentRetention > 1000 {
		add("deployment_retention must be between 2 and 1000")
	}
	if c.SiteDBMaxOpen < 1 || c.SiteDBMaxOpen > 512 {
		return fmt.Errorf("SITEDB_MAX_OPEN must be between 1 and 512")
	}
	if c.SiteDBQuotaBytes < 1<<20 {
		return fmt.Errorf("SITEDB_QUOTA_BYTES must be at least 1 MiB")
	}
	if c.MediaQuotaBytes < 1<<20 {
		return fmt.Errorf("MEDIA_QUOTA_BYTES must be at least 1 MiB")
	}
	if c.MediaMaxBytes < 1 || c.MediaMaxBytes > c.MediaQuotaBytes {
		return fmt.Errorf("MEDIA_MAX_BYTES must be between 1 and MEDIA_QUOTA_BYTES")
	}
	if c.MCPMaxRequestBytes < 1024 || c.MCPMaxRequestBytes > 64<<20 {
		return fmt.Errorf("MCP_MAX_REQUEST_BYTES must be between 1 KiB and 64 MiB")
	}
	if c.MCPMaxResponseBytes < 1024 || c.MCPMaxResponseBytes > 8<<20 {
		return fmt.Errorf("MCP_MAX_RESPONSE_BYTES must be between 1 KiB and 8 MiB")
	}
	switch c.AccountRegistration {
	case "open", "invite", "closed":
	default:
		return fmt.Errorf("ACCOUNT_REGISTRATION must be open, invite or closed")
	}
	if c.OAuthIssuer == "" || c.OAuthResource == "" {
		return fmt.Errorf("OAUTH_ISSUER and OAUTH_RESOURCE must not be empty")
	}
	if c.MCPPageSize < 1 || c.MCPPageSize > 500 {
		return fmt.Errorf("MCP_PAGE_SIZE must be between 1 and 500")
	}
	if c.MCPToolTimeout < 100*time.Millisecond || c.MCPToolTimeout > 5*time.Minute {
		return fmt.Errorf("MCP_TOOL_TIMEOUT must be between 100ms and 5m")
	}
	if c.DataMaxLimit < 1 || c.DataMaxLimit > 1000 {
		return fmt.Errorf("DATA_MAX_LIMIT must be between 1 and 1000")
	}
	if c.DynamicSitemapMaxURLs < 1 || c.DynamicSitemapMaxURLs > 50000 {
		return fmt.Errorf("DYNAMIC_SITEMAP_MAX_URLS must be between 1 and 50000")
	}
	if c.DynamicSitemapMaxBytes < 1024 || c.DynamicSitemapMaxBytes > 50<<20 {
		return fmt.Errorf("DYNAMIC_SITEMAP_MAX_BYTES must be between 1024 and 52428800")
	}
	if c.RenderWorkers < 1 || c.RenderWorkers > 128 || c.DynamicMaxConcurrentPerSite < 1 || c.DynamicMaxConcurrentPerSite > 128 {
		return fmt.Errorf("dynamic concurrency limits must be between 1 and 128")
	}
	if c.DynamicRequestTimeout < 100*time.Millisecond || c.DynamicRequestTimeout > 3*time.Second {
		return fmt.Errorf("DYNAMIC_REQUEST_TIMEOUT must be between 100ms and 3s")
	}
	if c.DataMaxOffset < 0 || c.DataMaxOffset > 1000000 {
		return fmt.Errorf("DATA_MAX_OFFSET must be between 0 and 1000000")
	}
	if c.MaxConcurrentUploads < 1 || c.MaxConcurrentUploads > 64 {
		add("max_concurrent_uploads must be between 1 and 64")
	}
	if c.DiskFreeReserveBytes < 0 {
		add("disk_free_reserve_bytes must not be negative")
	}
	if c.JobsWorkers < 1 || c.JobsWorkers > 64 {
		add("jobs_workers must be between 1 and 64")
	}
	if c.SQLiteMaxOpenConns < 1 || c.SQLiteMaxOpenConns > 64 {
		add("sqlite_max_open_conns must be between 1 and 64")
	}
	switch strings.ToUpper(c.SQLiteSynchronous) {
	case "NORMAL", "FULL":
	default:
		add("sqlite_synchronous must be NORMAL or FULL")
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		add("log_level must be debug, info, warn or error")
	}

	if len(problems) > 0 {
		return fmt.Errorf("config: invalid configuration: %s", strings.Join(problems, "; "))
	}
	return nil
}

func validateAddr(name, addr string, nonLoopbackAllowed *bool) error {
	if err := validateHostPort(name, addr); err != nil {
		return err
	}
	host, _, _ := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	loopback := strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback())
	if loopback {
		return nil
	}
	if nonLoopbackAllowed != nil && *nonLoopbackAllowed {
		return nil
	}
	return fmt.Errorf("%s %q is not loopback; set allow_non_loopback_bind (ALLOW_NON_LOOPBACK_BIND=1) explicitly", name, addr)
}

// validateHostPort checks addr is a host:port with a numeric port in the valid
// range 1-65535 and a non-empty host. It does not enforce loopback: public
// listeners (TLS 443) may legitimately bind 0.0.0.0.
func validateHostPort(name, addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s %q must be host:port", name, addr)
	}
	if host == "" {
		return fmt.Errorf("%s %q must name a host", name, addr)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return fmt.Errorf("%s %q has an invalid port", name, addr)
	}
	if n < 1 || n > 65535 {
		return fmt.Errorf("%s %q port must be between 1 and 65535", name, addr)
	}
	return nil
}

// validateACMEDirectory ensures the ACME CA directory is a well-formed absolute
// http(s) URL. It runs at startup so a malformed acme_ca surfaces before any
// ACME contact is attempted.
func validateACMEDirectory(name, directory string) error {
	if strings.TrimSpace(directory) == "" {
		return fmt.Errorf("%s must not be empty", name)
	}
	u, err := url.Parse(directory)
	if err != nil {
		return fmt.Errorf("%s %q is not a valid URL", name, directory)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("%s %q must use an http or https scheme", name, directory)
	}
	if u.Host == "" {
		return fmt.Errorf("%s %q must include a host", name, directory)
	}
	return nil
}

// listenersConflict reports whether two listen addresses share a numeric port.
// FR-205 requires unique ports: the comparison is numeric, so :8080 and :08080
// collide, and the host form (localhost vs 127.0.0.1 vs 0.0.0.0) is ignored
// because any of them can bind the same port number at runtime.
func listenersConflict(a, b string) bool {
	na, oka := portNumber(a)
	nb, okb := portNumber(b)
	if !oka || !okb {
		return false
	}
	return na == nb
}

// portNumber parses the numeric port of a listen address, normalizing leading
// zeros (e.g. :08080 == 8080).
func portNumber(addr string) (int, bool) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return 0, false
	}
	return n, true
}

// isPublicCA reports whether the ACME directory URL is a public CA endpoint that
// requires an account email. Local/staging CAs (pebble, Let's Encrypt staging and
// other non-production hosts) are not public.
func isPublicCA(directory string) bool {
	u, err := url.Parse(directory)
	if err != nil {
		// Unparseable directory is treated as non-public to avoid spurious
		// email-requirement rejections; URL validity is checked elsewhere.
		return false
	}
	switch {
	case u.Scheme != "https":
		return false
	case u.Hostname() == "acme-v02.api.letsencrypt.org":
		return true
	case u.Hostname() == "acme-v02.api.pki.goog":
		return true
	}
	// Hosts containing the staging marker are staging, not public production.
	return !strings.Contains(u.Hostname(), "staging")
}

// ACMEStoragePath resolves the certmagic FileStorage directory. An explicitly
// configured acme_storage_dir wins; otherwise it defaults to <data_dir>/certs.
func (c Config) ACMEStoragePath() string {
	if strings.TrimSpace(c.ACMEStorageDir) != "" {
		return c.ACMEStorageDir
	}
	return filepath.Join(c.DataDir, "certs")
}

// SiteURL builds the slug-host URL of a site. It is the address a site uses
// until it is served under its own domain; once a custom domain is active the
// public URL is computed from that domain (domain.Service.CanonicalHost).
func (c Config) SiteURL(slug string) string {
	return c.HostURL(slug + "." + c.SiteBaseDomain)
}

// HostURL builds the public URL of an absolute hostname, omitting the port only
// for the default 80/443 of the configured scheme.
func (c Config) HostURL(host string) string {
	scheme := c.PublicScheme
	if scheme == "" {
		scheme = "http"
	}
	port := ""
	if !(scheme == "http" && c.PublicPort == 80) && !(scheme == "https" && c.PublicPort == 443) {
		port = ":" + strconv.Itoa(c.PublicPort)
	}
	return scheme + "://" + host + port
}

var secretKeyPattern = regexp.MustCompile(`(?i)(token|secret|password|passwd|private[_-]?key|credential)`)

// IsSecretKey reports whether a configuration key name must be redacted.
func IsSecretKey(key string) bool { return secretKeyPattern.MatchString(key) }

// RedactMap masks values of secret-looking keys. Stage 001 has no secrets in the
// configuration, but the mechanism is required before secrets appear in 006.
func RedactMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for key, value := range in {
		if IsSecretKey(key) {
			if value == "" {
				out[key] = "<unset>"
			} else {
				out[key] = fmt.Sprintf("<redacted:len=%d>", len(value))
			}
			continue
		}
		out[key] = value
	}
	return out
}

// Map renders the configuration for `hosting doctor` and startup logs.
func (c Config) Map() map[string]string {
	return map[string]string{
		"data_dir":                        c.DataDir,
		"config_file":                     c.ConfigFile,
		"http_addr":                       c.HTTPAddr,
		"operator_addr":                   c.OperatorAddr,
		"management_hosts":                strings.Join(c.ManagementHosts, ","),
		"site_base_domain":                c.SiteBaseDomain,
		"public_scheme":                   c.PublicScheme,
		"public_port":                     strconv.Itoa(c.PublicPort),
		"trusted_proxy_cidrs":             strings.Join(c.TrustedProxyCIDRs, ","),
		"integration_allow_private_cidrs": strings.Join(c.IntegrationAllowPrivateCIDRs, ","),
		"integration_workers":             strconv.Itoa(c.IntegrationSettings.Workers),
		"integration_per_site":            strconv.Itoa(c.IntegrationSettings.PerSite),
		"integration_per_integration":     strconv.Itoa(c.IntegrationSettings.PerIntegration),
		"integration_batch":               strconv.Itoa(c.IntegrationSettings.Batch),
		"integration_max_attempts":        strconv.Itoa(c.IntegrationSettings.MaxAttempts),
		"integration_retry_base":          c.IntegrationSettings.RetryBase.String(),
		"integration_retry_max":           c.IntegrationSettings.RetryMax.String(),
		"integration_attempt_timeout":     c.IntegrationSettings.AttemptTimeout.String(),
		"integration_poll_interval":       c.IntegrationSettings.PollInterval.String(),
		"integration_retention_delivered": c.IntegrationSettings.RetentionDelivered.String(),
		"integration_retention_failed":    c.IntegrationSettings.RetentionFailed.String(),
		"read_header_timeout":             c.ReadHeaderTimeout.String(),
		"read_timeout":                    c.ReadTimeout.String(),
		"write_timeout":                   c.WriteTimeout.String(),
		"idle_timeout":                    c.IdleTimeout.String(),
		"shutdown_timeout":                c.ShutdownTimeout.String(),
		"http_max_body_bytes":             strconv.FormatInt(c.HTTPMaxBodyBytes, 10),
		"rate_limit_per_minute":           strconv.Itoa(c.RateLimitPerMinute),
		"bundle_max_bytes":                strconv.FormatInt(c.BundleMaxBytes, 10),
		"bundle_max_extracted_bytes":      strconv.FormatInt(c.BundleMaxExtractedBytes, 10),
		"bundle_max_files":                strconv.Itoa(c.BundleMaxFiles),
		"bundle_max_file_bytes":           strconv.FormatInt(c.BundleMaxFileBytes, 10),
		"bundle_max_compression_ratio":    strconv.Itoa(c.BundleMaxCompressionRatio),
		"upload_ttl":                      c.UploadTTL.String(),
		"preview_ttl":                     c.PreviewTTL.String(),
		"deployment_retention":            strconv.Itoa(c.DeploymentRetention),
		"deployment_cleanup_grace":        c.DeploymentCleanupGrace.String(),
		"max_concurrent_uploads":          strconv.Itoa(c.MaxConcurrentUploads),
		"disk_free_reserve_bytes":         strconv.FormatInt(c.DiskFreeReserveBytes, 10),
		"sitedb_max_open":                 strconv.Itoa(c.SiteDBMaxOpen),
		"sitedb_idle_timeout":             c.SiteDBIdleTimeout.String(),
		"sitedb_busy_timeout":             c.SiteDBBusyTimeout.String(),
		"sitedb_quota_bytes":              strconv.FormatInt(c.SiteDBQuotaBytes, 10),
		"media_quota_bytes":               strconv.FormatInt(c.MediaQuotaBytes, 10),
		"media_max_bytes":                 strconv.FormatInt(c.MediaMaxBytes, 10),
		"media_upload_ttl":                c.MediaUploadTTL.String(),
		"data_query_timeout":              c.DataQueryTimeout.String(),
		"data_max_limit":                  strconv.Itoa(c.DataMaxLimit),
		"data_max_offset":                 strconv.Itoa(c.DataMaxOffset),
		"dynamic_sitemap_max_urls":        strconv.Itoa(c.DynamicSitemapMaxURLs),
		"mcp_enabled":                     strconv.FormatBool(c.MCPEnabled),
		"mcp_max_request_bytes":           strconv.FormatInt(c.MCPMaxRequestBytes, 10),
		"mcp_tool_timeout":                c.MCPToolTimeout.String(),
		"mcp_max_response_bytes":          strconv.Itoa(c.MCPMaxResponseBytes),
		"mcp_confirm_ttl":                 c.MCPConfirmTTL.String(),
		"mcp_page_size":                   strconv.Itoa(c.MCPPageSize),
		"oauth_issuer":                    c.OAuthIssuer,
		"oauth_resource":                  c.OAuthResource,
		"tls_ask_hosts":                   strings.Join(c.TLSAskHosts, ","),
		"tls_enable":                      strconv.FormatBool(c.TLSEnable),
		"allow_external_proxy":            strconv.FormatBool(c.AllowExternalProxy),
		"tls_listen_addr":                 c.TLSListenAddr,
		"http_listen_addr":                c.HTTPListenAddr,
		"acme_ca":                         c.ACMECA,
		"acme_storage_dir":                c.ACMEStorageDir,
		"account_registration":            c.AccountRegistration,
		"jobs_workers":                    strconv.Itoa(c.JobsWorkers),
		"jobs_lease":                      c.JobsLease.String(),
		"jobs_poll_interval":              c.JobsPollInterval.String(),
		"jobs_retry_base":                 c.JobsRetryBase.String(),
		"sqlite_busy_timeout":             c.SQLiteBusyTimeout.String(),
		"sqlite_synchronous":              c.SQLiteSynchronous,
		"sqlite_max_open_conns":           strconv.Itoa(c.SQLiteMaxOpenConns),
		"log_level":                       c.LogLevel,
		"allow_non_loopback_bind":         strconv.FormatBool(c.AllowNonLoopbackBind),
	}
}

// RedactedMap is Map with secret-looking keys masked.
func (c Config) RedactedMap() map[string]string { return RedactMap(c.Map()) }
