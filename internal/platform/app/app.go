// Package app wires configuration, storage, domain services, jobs and the HTTP
// adapter. It is the single composition root shared by the server and the CLI.
package app

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"mcp-hosting/internal/httpapi"
	"mcp-hosting/internal/jobs"
	"mcp-hosting/internal/platform/account"
	"mcp-hosting/internal/platform/agentknowledge"
	"mcp-hosting/internal/platform/analytics"
	"mcp-hosting/internal/platform/backup"
	"mcp-hosting/internal/platform/buildinfo"
	"mcp-hosting/internal/platform/bundle"
	"mcp-hosting/internal/platform/capabilities"
	"mcp-hosting/internal/platform/commerce"
	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/platform/content"
	"mcp-hosting/internal/platform/dataapi"
	"mcp-hosting/internal/platform/deploy"
	"mcp-hosting/internal/platform/domain"
	"mcp-hosting/internal/platform/dynamic/renderworker"
	"mcp-hosting/internal/platform/dynamic/routes"
	"mcp-hosting/internal/platform/formsapi"
	"mcp-hosting/internal/platform/identity"
	"mcp-hosting/internal/platform/ids"
	"mcp-hosting/internal/platform/integrations"
	"mcp-hosting/internal/platform/mcpapi"
	"mcp-hosting/internal/platform/media"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/notify"
	"mcp-hosting/internal/platform/ops"
	"mcp-hosting/internal/platform/preview"
	"mcp-hosting/internal/platform/schemacontract"
	"mcp-hosting/internal/platform/seo"
	"mcp-hosting/internal/platform/site"
	"mcp-hosting/internal/platform/sitedb"
	"mcp-hosting/internal/platform/tlsmagic"
	"mcp-hosting/internal/security"
	"mcp-hosting/internal/storage/sqlite"
	"mcp-hosting/migrations"
)

// Readiness is the process readiness state observed by /readyz and by the
// management API guard. Migration failure keeps the process alive (liveness)
// while readiness stays negative (FR-003, A001-06).
type Readiness struct {
	mu     sync.RWMutex
	ready  bool
	reason string
}

// Set updates the readiness state.
func (r *Readiness) Set(ready bool, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ready = ready
	r.reason = reason
}

// Get returns the current readiness state.
func (r *Readiness) Get() (bool, string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.ready, r.reason
}

// Options configure application construction.
type Options struct {
	// RenderPool is the isolated self-exec worker verified by hosting-server.
	RenderPool *renderworker.Pool
	// AllowInProcessRenderForTests supports adapter tests on development hosts.
	AllowInProcessRenderForTests bool
	// AllowManagementMCPForTests supports legacy integration fixtures.
	AllowManagementMCPForTests bool
	// Logger receives structured events (default: JSON to stderr).
	Logger *slog.Logger
	// Now overrides the clock in tests.
	Now func() time.Time
	// Migrations overrides the embedded migration set (fault injection in tests).
	Migrations fs.FS
	// DiskFree overrides the free-space probe (fault injection in tests).
	DiskFree func(path string) (uint64, error)
	// SkipRecovery disables startup recovery/cleanup. The offline CLI must not
	// mark in-flight deployments of a running Core as failed.
	SkipRecovery bool
	// DomainResolver and DomainTLS are injected in tests (fake DNS/ACME).
	DomainResolver domain.Resolver
	DomainTLS      domain.TLSProbe
	// TuneIntegrations lets tests inject an email transport, an egress
	// allowlist for loopback test servers and short retry parameters.
	TuneIntegrations func(*integrations.ServiceConfig)
}

// App is a fully wired platform instance without listening sockets.
type App struct {
	Config       config.Config
	Store        *sqlite.Store
	Accounts     *account.Service
	Sites        *site.Service
	Worker       *jobs.Worker
	Deployments  *deploy.Service
	Content      *content.Service
	DataAPI      *dataapi.Service
	Media        *media.Service
	MCP          *mcpapi.Service
	Identity     *identity.Service
	Forms        *formsapi.Service
	Commerce     *commerce.Service
	Integrations *integrations.Service
	Domains      *domain.Service
	Backup       *backup.Service
	Analytics    *analytics.Service
	Notify       *notify.Worker
	OAuth        *identity.OAuth
	SiteDB       *sitedb.Manager
	Server       *httpapi.Server
	// TLS is the in-core certmagic integration (ADR-0030). It is nil when
	// TLSEnable is false (local profile).
	TLS          *tlsmagic.Magic
	Readiness    *Readiness
	MigrationErr error

	logger     *slog.Logger
	now        func() time.Time
	closed     bool
	renderPool *renderworker.Pool
	// certGate is the composed in-core TLS decision (nil without TLSEnable),
	// kept so tests assert eligibility exactly as production decides it.
	certGate func(ctx context.Context, hostname string) bool
}

// CertAllowed reports whether a certificate may be issued for hostname: the same
// composed decision wired into certmagic (ADR-0030).
func (a *App) CertAllowed(ctx context.Context, hostname string) bool {
	if a.certGate == nil {
		return false
	}
	return a.certGate(ctx, hostname)
}

// Open opens storage, applies migrations and wires all services. A migration
// failure does not fail construction: the process must start so readiness can
// report the failure.
func Open(ctx context.Context, cfg config.Config, opts Options) (*App, error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	migrationFS := opts.Migrations
	if migrationFS == nil {
		migrationFS = migrations.FS
	}

	renderPool := opts.RenderPool
	if opts.AllowInProcessRenderForTests && cfg.RenderWorkerPath != "" && renderPool == nil {
		var err error
		renderPool, err = renderworker.NewPool(cfg.RenderWorkerPath, cfg.DynamicRequestTimeout, cfg.RenderWorkers)
		if err != nil {
			return nil, err
		}
	}
	rendererReady := renderPool != nil || opts.AllowInProcessRenderForTests
	catalog := capabilities.Default().WithDynamicRenderer(rendererReady)
	if err := catalog.Validate(); err != nil {
		return nil, fmt.Errorf("app: capability catalog is invalid: %w", err)
	}

	store, err := sqlite.Open(ctx, sqlite.Options{
		Path:         filepath.Join(cfg.DataDir, "platform.sqlite"),
		BusyTimeout:  cfg.SQLiteBusyTimeout,
		Synchronous:  cfg.SQLiteSynchronous,
		MaxOpenConns: cfg.SQLiteMaxOpenConns,
	})
	if err != nil {
		return nil, err
	}

	metrics := httpapi.NewMetrics(now)
	readiness := &Readiness{}
	readiness.Set(false, "migrations_pending")
	migrationErr := sqlite.Migrate(ctx, store.DB(), migrationFS)
	if migrationErr != nil {
		readiness.Set(false, "migrations_failed")
		logger.Error("migrations_failed", "error", migrationErr.Error(), "data_dir", cfg.DataDir)
	} else {
		readiness.Set(true, "")
	}
	metrics.SetReady(migrationErr == nil)

	accounts := account.NewService(store, now)
	sites := site.NewService(store, now)
	authenticator := security.NewAuthenticator(store, now)

	previewKey := randomKey()
	if migrationErr == nil {
		previewKey, err = store.EnsureSetting(ctx, "preview_signing_key", randomKey(), now().UTC())
		if err != nil {
			_ = store.Close()
			return nil, fmt.Errorf("app: ensure preview signing key: %w", err)
		}
	}
	signer, err := preview.NewSigner(previewKey, now)
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("app: preview signer: %w", err)
	}
	var domainService *domain.Service
	// Canonical URLs (sitemap, robots, <link rel=canonical>) name the single
	// public domain of the site, never a secondary one.
	seoPublicURL := func(ctx context.Context, site model.Site) string {
		host := ""
		if domainService != nil {
			host = domainService.CanonicalHost(ctx, site)
		} else if cfg.SiteBaseDomain != "" {
			host = site.Slug + "." + cfg.SiteBaseDomain
		}
		if host == "" {
			return ""
		}
		return cfg.HostURL(host)
	}
	deployments, err := deploy.New(store, signer, deploy.Config{
		DataDir: cfg.DataDir,
		Limits: bundle.Limits{
			DisableDynamicPages: !rendererReady,
			MaxBytes:            cfg.BundleMaxBytes,
			MaxExtractedBytes:   cfg.BundleMaxExtractedBytes,
			MaxFileBytes:        cfg.BundleMaxFileBytes,
			MaxFiles:            cfg.BundleMaxFiles,
			MaxCompressionRatio: cfg.BundleMaxCompressionRatio,
			MaxManifestBytes:    64 * 1024,
		},
		UploadTTL:            cfg.UploadTTL,
		PreviewTTL:           cfg.PreviewTTL,
		Retention:            cfg.DeploymentRetention,
		CleanupGrace:         cfg.DeploymentCleanupGrace,
		MaxConcurrentUploads: cfg.MaxConcurrentUploads,
		DiskFreeReserveBytes: cfg.DiskFreeReserveBytes,
		DiskFree:             opts.DiskFree,
		Now:                  now,
		Logger:               logger,
		Metrics:              metrics,
		SEO: func(ctx context.Context, siteID string, release deploy.Release) error {
			site, siteErr := store.GetSite(ctx, siteID)
			if siteErr != nil {
				return siteErr
			}
			_, seoErr := seo.Process(release.PublicDir, release.OverlayDir, release.Manifest, seoPublicURL(ctx, site))
			return seoErr
		},
	})
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("app: deployment service: %w", err)
	}
	// Deployment recovery runs AFTER the schema integrator is attached. It used to
	// run before, so every journal decision in it was silently skipped (the
	// integrator was still nil) and an open journal could survive a restart,
	// blocking schema changes until the next startup (review P1).

	siteDatabases, err := sitedb.NewManager(sitedb.Options{
		DataDir:     cfg.DataDir,
		MaxOpen:     cfg.SiteDBMaxOpen,
		IdleTimeout: cfg.SiteDBIdleTimeout,
		BusyTimeout: cfg.SiteDBBusyTimeout,
		Synchronous: cfg.SQLiteSynchronous,
		QuotaBytes:  cfg.SiteDBQuotaBytes,
		Now:         now,
	})
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("app: site database manager: %w", err)
	}
	contentService, err := content.New(content.Options{
		Manager:     siteDatabases,
		Logger:      logger,
		Now:         now,
		Metrics:     metrics,
		Audit:       store.InsertAudit,
		Idempotency: store,
	})
	if err != nil {
		_ = siteDatabases.Close()
		_ = store.Close()
		return nil, fmt.Errorf("app: content service: %w", err)
	}
	deployments.SetSchemaIntegrator(contentService)
	deployments.SetDynamicChecker(dynamicChecker{content: contentService})
	if !opts.SkipRecovery {
		if recovery, recoverErr := deployments.Recover(ctx); recoverErr != nil {
			logger.Error("deployment_recovery_failed", "error", recoverErr.Error())
		} else if recovery.Expired+recovery.Failed+recovery.Repaired+recovery.SitesWithoutRelease > 0 {
			logger.Warn("deployment_recovered",
				"expired", recovery.Expired, "failed", recovery.Failed,
				"repaired", recovery.Repaired, "sites_without_release", recovery.SitesWithoutRelease)
		}
	}

	dataService, err := dataapi.New(dataapi.Config{
		Manager:          siteDatabases,
		ReleaseCommitted: deployments.ReleaseCommitted,
		MaxLimit:         cfg.DataMaxLimit,
		MaxOffset:        cfg.DataMaxOffset,
		Timeout:          cfg.DataQueryTimeout,
		Now:              now,
	})
	if err != nil {
		_ = siteDatabases.Close()
		_ = store.Close()
		return nil, fmt.Errorf("app: public data service: %w", err)
	}
	mediaKey := randomKey()
	if migrationErr == nil {
		mediaKey, err = store.EnsureSetting(ctx, "media_signing_key", randomKey(), now().UTC())
		if err != nil {
			_ = siteDatabases.Close()
			_ = store.Close()
			return nil, fmt.Errorf("app: ensure media signing key: %w", err)
		}
	}
	mediaService, err := media.New(media.Config{
		Manager:       siteDatabases,
		SigningKey:    mediaKey,
		MaxBytes:      cfg.MediaMaxBytes,
		QuotaBytes:    cfg.MediaQuotaBytes,
		UploadTTL:     cfg.MediaUploadTTL,
		Logger:        logger,
		Now:           now,
		UploadAllowed: store.SiteAccountActive,
	})
	if err != nil {
		_ = siteDatabases.Close()
		_ = store.Close()
		return nil, fmt.Errorf("app: media service: %w", err)
	}

	worker := jobs.New(store, jobs.Options{
		Workers:       cfg.JobsWorkers,
		Lease:         cfg.JobsLease,
		PollInterval:  cfg.JobsPollInterval,
		RetryBase:     cfg.JobsRetryBase,
		HandleTimeout: 30 * time.Second,
		Logger:        logger,
		Now:           now,
		OnResult:      metrics.ObserveJob,
	})
	if err := worker.Register(jobs.SystemHandlers()...); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("app: register system jobs: %w", err)
	}
	if err := worker.Register(jobs.HandlerFunc{
		JobType: "core.deployment.cleanup",
		Fn: func(ctx context.Context, _ []byte) error {
			_, err := deployments.Cleanup(ctx)
			return err
		},
	}); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("app: register deployment cleanup job: %w", err)
	}

	confirmKey := randomKey()
	if migrationErr == nil {
		confirmKey, err = store.EnsureSetting(ctx, "mcp_confirm_signing_key", randomKey(), now().UTC())
		if err != nil {
			_ = siteDatabases.Close()
			_ = store.Close()
			return nil, fmt.Errorf("app: ensure mcp confirmation key: %w", err)
		}
	}
	var inviteKey []byte
	if migrationErr == nil {
		inviteKey, err = invitationSigningKey(cfg.DataDir)
		if err != nil {
			_ = siteDatabases.Close()
			_ = store.Close()
			return nil, fmt.Errorf("app: open invitation signing key: %w", err)
		}
	}
	identityService := identity.New(store.DB(), now, inviteKey)
	oauthService, err := identity.NewOAuth(store.DB(), identity.OAuthConfig{
		Issuer:    cfg.OAuthIssuer,
		Resource:  cfg.OAuthResource,
		AccessTTL: time.Hour,
		Now:       now,
	})
	if err != nil {
		_ = siteDatabases.Close()
		_ = store.Close()
		return nil, fmt.Errorf("app: oauth server: %w", err)
	}
	authenticator.WithOAuth(oauthService)

	resolver := opts.DomainResolver
	if resolver == nil {
		resolver = domain.SystemResolver{}
	}
	tlsProbe := opts.DomainTLS
	if tlsProbe == nil {
		tlsProbe = domain.HTTPSTLSProbe{Timeout: 5 * time.Second}
	}
	domainService = domain.New(domain.Config{
		Store:           store,
		Resolver:        resolver,
		TLS:             tlsProbe,
		Now:             now,
		ManagementHosts: cfg.ManagementHosts,
		BaseDomain:      cfg.SiteBaseDomain,
		Addresses:       cfg.PublicAddresses,
		OnCanonicalChange: func(ctx context.Context, siteID string) {
			if err := deployments.RegenerateSEO(ctx, siteID); err != nil && !errors.Is(err, deploy.ErrNotPublished) {
				logger.Warn("seo_regeneration_failed", "site_id", siteID, "error", err.Error())
			}
		},
	})

	// Self-contained TLS (ADR-0030). Only configured when the operator enables
	// the public listeners; the local profile keeps certmagic uninitialized so no
	// CA is ever contacted and nothing tries to bind 80/443.
	var tlsMagic *tlsmagic.Magic
	// certGate is the single in-core TLS decision; exposed for tests via
	// App.CertAllowed so eligibility is asserted, not re-derived.
	certGate := func(ctx context.Context, hostname string) bool {
		return certAllowed(ctx, hostname, cfg, domainService, deployments)
	}
	if cfg.TLSEnable {
		tlsMagic, err = tlsmagic.New(tlsmagic.Config{
			StorageDir: cfg.ACMEStoragePath(),
			Email:      cfg.ACMEEmail,
			CA:         cfg.ACMECA,
			Allowed:    certGate,
		})
		if err != nil {
			_ = siteDatabases.Close()
			_ = store.Close()
			return nil, fmt.Errorf("app: tlsmagic: %w", err)
		}
	}

	analyticsService, err := analytics.Open(filepath.Join(cfg.DataDir, "analytics"), now)
	if err != nil {
		_ = siteDatabases.Close()
		_ = store.Close()
		return nil, fmt.Errorf("app: analytics: %w", err)
	}

	backupKey, err := backup.DecodeKey(cfg.BackupKey)
	if err != nil {
		_ = siteDatabases.Close()
		_ = store.Close()
		return nil, fmt.Errorf("app: backup key: %w", err)
	}
	backupService, err := backup.New(backup.Config{
		DataDir:     cfg.DataDir,
		PlatformDB:  store.DB(),
		SiteDB:      siteDatabases,
		Store:       store,
		Locker:      deployments,
		Key:         backupKey,
		ExternalDir: cfg.BackupExternalDir,
		Now:         now,
		Retention:   cfg.BackupRetention,
		Version:     buildinfo.Version,
		CertDir:     cfg.ACMEStoragePath(),
	})
	if err != nil {
		_ = siteDatabases.Close()
		_ = store.Close()
		return nil, fmt.Errorf("app: backup service: %w", err)
	}

	opsService := ops.New(store, backupService, analyticsService, siteDatabases, cfg.DataDir, now)

	commerceService, err := commerce.New(commerce.Config{
		Manager: siteDatabases,
		DataAPI: dataService,
		ActiveDeployment: func(ctx context.Context, siteID string) (string, error) {
			site, err := store.GetSite(ctx, siteID)
			return site.ActiveDeploymentID, err
		},
		Audit: func(ctx context.Context, action, siteID, principalID, requestID, note string) {
			_ = store.InsertAudit(ctx, model.AuditEvent{
				OccurredAt: now().UTC(), ActorPrincipalID: principalID, SiteID: siteID,
				Action: action, Result: model.AuditResultSuccess, RequestID: requestID, Note: note,
			})
		},
		Definition: func(ctx context.Context, siteID, activeDeploymentID string) (commerce.Definition, string, error) {
			definition, deploymentID, definitionErr := contentService.Commerce(ctx, siteID, activeDeploymentID)
			if errors.Is(definitionErr, content.ErrCommerceUnavailable) {
				return commerce.Definition{}, "", commerce.ErrNotActive
			}
			return definition, deploymentID, definitionErr
		},
		Now: now,
	})
	if err != nil {
		_ = siteDatabases.Close()
		_ = store.Close()
		return nil, fmt.Errorf("app: commerce service: %w", err)
	}

	formsService := formsapi.New(formsapi.Config{
		Manager: siteDatabases,
		Content: contentService,
		Now:     now,
		MaxBody: cfg.FormsMaxBody,
		ActiveDeployment: func(ctx context.Context, siteID string) (string, error) {
			site, err := store.GetSite(ctx, siteID)
			return site.ActiveDeploymentID, err
		},
		Audit: func(ctx context.Context, siteID, form, submissionID, requestID string) {
			_ = store.InsertAudit(ctx, model.AuditEvent{
				OccurredAt: now().UTC(), SiteID: siteID, Action: "form.submitted",
				Result: model.AuditResultSuccess, RequestID: requestID, Note: form + " " + submissionID,
			})
		},
	})

	var mailer notify.Mailer
	if cfg.SMTPAddr != "" && cfg.SMTPFrom != "" {
		smtpMailer, mailErr := notify.NewSMTPMailer(notify.SMTPConfig{
			Addr: cfg.SMTPAddr, From: cfg.SMTPFrom,
			Username: cfg.SMTPUsername, Password: cfg.SMTPPassword,
			Insecure: cfg.SMTPInsecure,
		})
		if mailErr != nil {
			return nil, fmt.Errorf("app: smtp: %w", mailErr)
		}
		mailer = smtpMailer
	}
	notifyWorker := notify.New(notify.Config{
		Manager: siteDatabases,
		Sites:   store,
		Recipient: func(ctx context.Context, accountID string) (string, error) {
			return identityService.OwnerEmail(ctx, accountID)
		},
		Mailer:  mailer,
		Logger:  logger,
		Now:     now,
		SiteURL: func(site model.Site) string { return "http://" + site.Slug + ".localhost:8080" },
	})
	operatorSecrets := integrations.NewFileSecretStore(filepath.Join(cfg.DataDir, "integration-secrets.json"))
	var integrationResolver integrations.SecretResolver = operatorSecrets
	var integrationSecretSetup *integrations.SecretSetup
	if migrationErr == nil {
		key, keyErr := integrationSecretsKey(ctx, store.DB(), cfg.DataDir, logger)
		if keyErr == nil {
			integrationSecretSetup, keyErr = integrations.NewSecretSetup(store.DB(), key, operatorSecrets, now)
		}
		if keyErr != nil {
			_ = siteDatabases.Close()
			_ = store.Close()
			return nil, fmt.Errorf("app: open integration secret store: %w", keyErr)
		}
		integrationResolver = integrationSecretSetup
	}
	integrationCfg := integrations.ServiceConfig{
		Manager:            siteDatabases,
		Sites:              store,
		ConfirmationKey:    confirmKey,
		ConfirmationTTL:    cfg.MCPConfirmTTL,
		Secrets:            integrationResolver,
		Mailer:             mailer,
		Logger:             logger,
		Now:                now,
		ShutdownGrace:      cfg.ShutdownTimeout,
		Workers:            cfg.IntegrationSettings.Workers,
		PerSite:            cfg.IntegrationSettings.PerSite,
		PerIntegration:     cfg.IntegrationSettings.PerIntegration,
		Batch:              cfg.IntegrationSettings.Batch,
		MaxAttempts:        cfg.IntegrationSettings.MaxAttempts,
		RetryBase:          cfg.IntegrationSettings.RetryBase,
		RetryMax:           cfg.IntegrationSettings.RetryMax,
		AttemptTimeout:     cfg.IntegrationSettings.AttemptTimeout,
		PollInterval:       cfg.IntegrationSettings.PollInterval,
		RetentionDelivered: cfg.IntegrationSettings.RetentionDelivered,
		RetentionFailed:    cfg.IntegrationSettings.RetentionFailed,
		Audit: func(ctx context.Context, action, siteID, principalID, requestID, note string, success bool) {
			auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			result := model.AuditResultError
			if success {
				result = model.AuditResultSuccess
			}
			_ = store.InsertAudit(auditCtx, model.AuditEvent{
				OccurredAt: now().UTC(), ActorPrincipalID: principalID, SiteID: siteID,
				Action: action, Result: result, RequestID: requestID, Note: note,
			})
		},
	}
	var allowPrivate []netip.Prefix
	for _, raw := range cfg.IntegrationAllowPrivateCIDRs {
		prefix, parseErr := netip.ParsePrefix(strings.TrimSpace(raw))
		if parseErr != nil {
			return nil, fmt.Errorf("app: integration egress allowlist entry %q is invalid", raw)
		}
		allowPrivate = append(allowPrivate, prefix)
	}
	if len(allowPrivate) > 0 {
		integrationCfg.Egress = &integrations.EgressPolicy{AllowPrivate: allowPrivate}
	}
	if opts.TuneIntegrations != nil {
		opts.TuneIntegrations(&integrationCfg)
	}
	integrationService, err := integrations.New(integrationCfg)
	if err != nil {
		_ = siteDatabases.Close()
		_ = store.Close()
		return nil, fmt.Errorf("app: integrations service: %w", err)
	}
	for i := range catalog.Capabilities {
		if catalog.Capabilities[i].ID == "core.integrations" {
			catalog.Capabilities[i].Adapters = integrationService.AdapterAvailability()
		}
	}

	mcpService, err := mcpapi.New(mcpapi.Deps{
		Config:       cfg,
		Sites:        sites,
		Deployments:  deployments,
		Content:      contentService,
		Media:        mediaService,
		Forms:        formsService,
		Commerce:     commerceService,
		Integrations: integrationService,
		SecretSetup:  integrationSecretSetup,
		Domains:      domainService,
		Backup:       backupService,
		Analytics:    analyticsService,
		Ops:          opsService,
		Catalog:      catalog,
		Knowledge:    agentknowledge.New(),
		SigningKey:   confirmKey,
		Logger:       logger,
		Metrics:      metrics,
		Now:          now,
		Version:      buildinfo.Version,
		Commit:       buildinfo.Commit,
	})
	if err != nil {
		_ = siteDatabases.Close()
		_ = store.Close()
		return nil, fmt.Errorf("app: mcp service: %w", err)
	}

	server, err := httpapi.New(httpapi.Deps{
		Config:                       cfg,
		RenderPool:                   renderPool,
		AllowInProcessRenderForTests: opts.AllowInProcessRenderForTests,
		AllowManagementMCPForTests:   opts.AllowManagementMCPForTests,
		Sites:                        sites,
		Deployments:                  deployments,
		Content:                      contentService,
		DataAPI:                      dataService,
		Media:                        mediaService,
		MCP:                          mcpService,
		Identity:                     identityService,
		OAuth:                        oauthService,
		Forms:                        formsService,
		Commerce:                     commerceService,
		Integrations:                 integrationService,
		SecretSetup:                  integrationSecretSetup,
		Domains:                      domainService,
		Analytics:                    analyticsService,
		Backup:                       backupService,
		Ops:                          opsService,
		Authenticator:                authenticator,
		Catalog:                      catalog,
		Readiness:                    readiness.Get,
		PingStorage:                  store.Ping,
		Logger:                       logger,
		Metrics:                      metrics,
		Now:                          now,
	})
	if err != nil {
		_ = store.Close()
		return nil, err
	}

	mcpService.SetSEOAuditor(server.AuditSEO)

	if !opts.SkipRecovery {
		if cleanup, cleanupErr := deployments.Cleanup(ctx); cleanupErr != nil {
			logger.Error("deployment_cleanup_failed", "error", cleanupErr.Error())
		} else if cleanup.Deleted > 0 {
			logger.Info("deployment_cleanup", "deleted", cleanup.Deleted)
		}
	}

	application := &App{
		Config:       cfg,
		Store:        store,
		Accounts:     accounts,
		Sites:        sites,
		Worker:       worker,
		Deployments:  deployments,
		Content:      contentService,
		DataAPI:      dataService,
		Media:        mediaService,
		MCP:          mcpService,
		Identity:     identityService,
		OAuth:        oauthService,
		Forms:        formsService,
		Commerce:     commerceService,
		Integrations: integrationService,
		Domains:      domainService,
		Backup:       backupService,
		Analytics:    analyticsService,
		Notify:       notifyWorker,
		SiteDB:       siteDatabases,
		Server:       server,
		TLS:          tlsMagic,
		Readiness:    readiness,
		MigrationErr: migrationErr,
		certGate:     certGate,
		renderPool:   renderPool,
		logger:       logger,
		now:          now,
	}
	return application, nil
}

// EnsureAdminUser creates the portal identity of the installation admin and
// returns a one-time password. The bootstrap token remains the automation
// credential; the password is only for the Account Portal.
func (a *App) EnsureAdminUser(ctx context.Context) (string, error) {
	if a.Identity == nil {
		return "", errors.New("app: identity service is unavailable")
	}
	admin, err := a.Accounts.Admin(ctx)
	if err != nil {
		return "", err
	}
	email := "admin@localhost"
	if existing, lookupErr := a.Identity.UserByEmail(ctx, email); lookupErr == nil {
		if _, roleErr := a.Identity.RoleIn(ctx, existing.ID, admin.ID); roleErr == nil {
			return "", nil
		}
		if _, roleErr := a.Identity.EnsureMembership(ctx, existing.ID, admin.ID, "owner"); roleErr != nil {
			return "", roleErr
		}
		return "", nil
	}
	password, err := identity.RandomPassword()
	if err != nil {
		return "", err
	}
	user, err := a.Identity.CreateUser(ctx, email, "Installation Admin", password)
	if err != nil {
		return "", err
	}
	if _, err := a.Identity.EnsureMembership(ctx, user.ID, admin.ID, "owner"); err != nil {
		return "", err
	}
	return password, nil
}

func randomKey() []byte {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic("app: crypto/rand failed: " + err.Error())
	}
	return key
}

// Handler returns the management/site handler.
func (a *App) Handler() http.Handler { return a.Server.Handler() }

// OperatorHandler returns the internal metrics handler.
func (a *App) OperatorHandler() http.Handler { return a.Server.OperatorHandler() }

// StartJobs runs the worker pool until ctx is cancelled. It is a no-op when
// migrations failed, because no job can be trusted on an unmigrated schema.
func (a *App) StartJobs(ctx context.Context) {
	if a.MigrationErr != nil {
		a.logger.Warn("jobs_not_started", "reason", "migrations_failed")
		return
	}
	a.Worker.Run(ctx)
}

// StartBackups runs the daily snapshot scheduler. External copies are verified
// by the service; a failure is logged and never blocks HTTP serving.
func (a *App) StartBackups(ctx context.Context) {
	if a.Backup == nil || a.MigrationErr != nil {
		return
	}
	a.Backup.RunScheduler(ctx, a.Config.BackupInterval, func(record model.BackupRecord, err error) {
		if err != nil {
			a.logger.Error("backup_failed", "error", err.Error())
			return
		}
		a.logger.Info("backup_created", "backup_id", record.ID, "external_state", record.ExternalState,
			"encrypted", record.Encrypted, "size_bytes", record.SizeBytes)
	})
}

// StartNotifications runs the outbox dispatcher until ctx is cancelled.
func (a *App) StartNotifications(ctx context.Context) {
	if a.MigrationErr != nil || a.Notify == nil {
		return
	}
	a.Notify.Run(ctx)
}

// StartIntegrations runs the bounded integrations dispatcher until ctx is
// cancelled. It uses the same site SQLite files as forms and Commerce.
func (a *App) StartIntegrations(ctx context.Context) {
	if a.MigrationErr != nil || a.Integrations == nil {
		return
	}
	a.Integrations.Run(ctx)
}

// StartCommerce runs bounded, idempotent cleanup of expired anonymous carts.
// It only removes _commerce_carts rows (items cascade); orders and checkout
// idempotency records are never touched.
func (a *App) StartCommerce(ctx context.Context) {
	if a.Commerce == nil || a.MigrationErr != nil {
		return
	}
	run := func() {
		sites, err := a.Store.ListSites(ctx, "", true)
		if err != nil {
			a.logger.Warn("commerce_cleanup_list_sites_failed", "error", err.Error())
			return
		}
		for _, site := range sites {
			if ctx.Err() != nil {
				return
			}
			if _, err := a.Commerce.CleanupSite(ctx, site.ID, 200); err != nil {
				a.logger.Warn("commerce_cleanup_failed", "site_id", site.ID, "error", err.Error())
			}
		}
	}
	run()
	ticker := time.NewTicker(30 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

// certAllowed is the in-core on-demand TLS gate (ADR-0030). It composes three
// legitimate cert sources so plain slug sites and the management origin can get
// certificates, not only customer-added custom domains:
//
//  1. the management host (admin.example.org — Portal/OAuth/MCP);
//  2. a slug site <slug>.<site-base-domain> with an active published deployment;
//  3. a custom domain in the registry (domain.AskAllowed: verified/provisioning/
//     active with an active release).
//
// Anything else is denied before any ACME request (fail-closed).
func certAllowed(ctx context.Context, raw string, cfg config.Config, domains *domain.Service, deployments *deploy.Service) bool {
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
	if host == "" {
		return false
	}

	for _, management := range cfg.ManagementHosts {
		if strings.EqualFold(strings.TrimSpace(management), host) {
			return true
		}
	}

	if domains.AskAllowed(ctx, host) {
		return true
	}

	base := strings.ToLower(strings.TrimSpace(cfg.SiteBaseDomain))
	suffix := "." + base
	if base != "" && strings.HasSuffix(host, suffix) {
		slug := strings.TrimSuffix(host, suffix)
		// Any existing site is cert-eligible, published or not. The host always
		// has something to serve over TLS: the release, a 301 to the site's own
		// domain for a retired slug host, or the 404 page of an unpublished
		// site. Without the certificate the handshake fails before any of that,
		// so <slug>.<base> answered nothing at all. Eligibility is bounded by
		// the registry (an unknown slug is refused, so no ACME for random names).
		if _, err := deployments.SiteIDBySlug(ctx, slug); err == nil {
			return true
		}
	}

	return false
}

// EnqueueJob inserts a durable job. dedupKey may be empty.
func (a *App) EnqueueJob(ctx context.Context, jobType string, payload []byte, dedupKey string, maxAttempts int) (model.Job, bool, error) {
	jobID, err := ids.New("job")
	if err != nil {
		return model.Job{}, false, err
	}
	return a.Store.EnqueueJob(ctx, sqlite.NewJob{
		ID:          jobID,
		Type:        jobType,
		Payload:     payload,
		MaxAttempts: maxAttempts,
		DedupKey:    dedupKey,
	})
}

// Close releases storage. It is safe to call once.
func (a *App) Close() error {
	if a.closed {
		return nil
	}
	a.closed = true
	if a.renderPool != nil {
		a.renderPool.Close()
	}
	if a.TLS != nil {
		a.TLS.Stop()
	}
	if a.Analytics != nil {
		_ = a.Analytics.Close()
	}
	return a.Store.Close()
}

// dynamicChecker re-validates a release's declarative routes against the site's
// current effective schema and public access policy (FR-270/272/273).
type dynamicChecker struct {
	content *content.Service
}

func (c dynamicChecker) CheckRoutes(ctx context.Context, siteID string, body, desiredSchema []byte) error {
	doc, issues := routes.Parse(body, 64<<10)
	for _, issue := range issues {
		if issue.Severity == "error" {
			return fmt.Errorf("dynamic routes are invalid: %s", issue.Code)
		}
	}
	// Validation checks against the schema that becomes effective at publish
	// (the bundle declaration) when one is supplied; otherwise the current
	// effective schema (FR-270).
	var schema *schemacontract.Schema
	if len(desiredSchema) > 0 {
		parsed, problems := schemacontract.Parse(desiredSchema)
		if len(problems) > 0 {
			return fmt.Errorf("dynamic routes: bundle schema is invalid")
		}
		schema = parsed
	} else {
		revision, err := c.content.Schema(ctx, siteID)
		if err != nil {
			return fmt.Errorf("dynamic routes: effective schema unavailable: %w", err)
		}
		schema = revision.Schema
	}
	if issues := routes.CheckAgainstSchema(doc, schema); len(issues) != 0 {
		return &deploy.DynamicValidationError{Issues: issues}
	}
	return nil
}
