// Command server runs the platform Core: management/site HTTP listener, internal
// metrics listener and the durable job worker pool.
package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/buildinfo"
	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/platform/dynamic/renderworker"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == renderworker.WorkerModeFlag {
		if err := renderworker.Isolate(); err != nil {
			os.Exit(1)
		}
		os.Exit(renderworker.Serve(os.Stdin, os.Stdout))
	}
	os.Exit(run(os.Stdout, os.Stderr))
}

func run(stdout, stderr io.Writer) int {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		// Logging is not yet configured; print only the validated message.
		_, _ = io.WriteString(stderr, "startup_failed: "+err.Error()+"\n")
		return 1
	}

	logger := newLogger(cfg.LogLevel, stdout)
	logger.Info("platform_starting",
		"commit", buildinfo.Commit,
		"data_dir", cfg.DataDir,
		"http_addr", cfg.HTTPAddr,
		"operator_addr", cfg.OperatorAddr,
		"management_hosts", cfg.ManagementHosts,
		"site_base_domain", cfg.SiteBaseDomain,
	)
	logger.Debug("configuration", "values", cfg.RedactedMap())

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var pool *renderworker.Pool
	if runtime.GOOS == "linux" {
		candidate, workerErr := renderworker.NewPool("/proc/self/exe", cfg.DynamicRequestTimeout, cfg.RenderWorkers)
		if workerErr == nil {
			workerErr = candidate.Probe(ctx)
		}
		if workerErr == nil {
			pool = candidate
		} else {
			logger.Warn("dynamic_pages_unavailable", "reason", "renderer_isolation_probe_failed")
		}
	}
	application, err := app.Open(ctx, cfg, app.Options{Logger: logger, RenderPool: pool})
	if err != nil {
		logger.Error("startup_failed", "error", err.Error())
		return 1
	}
	defer func() { _ = application.Close() }()

	if ready, reason := application.Readiness.Get(); !ready {
		logger.Warn("platform_not_ready", "reason", reason)
	}

	httpServer := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           application.Handler(),
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	operatorServer := &http.Server{
		Addr:              cfg.OperatorAddr,
		Handler:           application.OperatorHandler(),
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		MaxHeaderBytes:    8 << 10,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	// Public TLS listeners (ADR-0030): only when the operator enables the
	// self-contained profile. The HTTPS listener terminates TLS with certmagic
	// and serves the same handler as the internal listener; the HTTP listener
	// solves ACME http-01 and redirects everything else to HTTPS.
	var publicTLS, publicHTTP *http.Server
	if application.TLS != nil {
		tlsConfig := application.TLS.TLSConfig()
		tlsConfig.NextProtos = append([]string{"h2", "http/1.1"}, tlsConfig.NextProtos...)
		publicTLS = &http.Server{
			Addr:              cfg.TLSListenAddr,
			Handler:           application.Handler(),
			TLSConfig:         tlsConfig,
			ReadHeaderTimeout: cfg.ReadHeaderTimeout,
			ReadTimeout:       cfg.ReadTimeout,
			WriteTimeout:      cfg.WriteTimeout,
			IdleTimeout:       cfg.IdleTimeout,
			MaxHeaderBytes:    64 << 10,
			ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
		}
		publicHTTP = &http.Server{
			Addr:              cfg.HTTPListenAddr,
			Handler:           application.TLS.HTTPHandler(),
			ReadHeaderTimeout: cfg.ReadHeaderTimeout,
			ReadTimeout:       cfg.ReadTimeout,
			WriteTimeout:      cfg.WriteTimeout,
			IdleTimeout:       cfg.IdleTimeout,
			MaxHeaderBytes:    64 << 10,
			ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
		}
	}

	jobsCtx, stopJobs := context.WithCancel(context.Background())
	defer stopJobs()
	var jobsWG sync.WaitGroup
	jobsWG.Add(4)
	go func() {
		defer jobsWG.Done()
		application.StartJobs(jobsCtx)
	}()
	go func() {
		defer jobsWG.Done()
		application.StartNotifications(jobsCtx)
	}()
	go func() {
		defer jobsWG.Done()
		application.StartBackups(jobsCtx)
	}()
	go func() {
		defer jobsWG.Done()
		application.StartCommerce(jobsCtx)
	}()
	integrationsDone := make(chan struct{})
	integrationCtx, stopIntegrations := context.WithCancel(context.Background())
	defer stopIntegrations()
	go func() {
		defer close(integrationsDone)
		application.StartIntegrations(integrationCtx)
	}()

	listenerErrors := make(chan error, 4)
	go func() {
		logger.Info("http_listening", "addr", cfg.HTTPAddr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			listenerErrors <- err
		}
	}()
	go func() {
		logger.Info("operator_listening", "addr", cfg.OperatorAddr)
		if err := operatorServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			listenerErrors <- err
		}
	}()
	if publicTLS != nil {
		go func() {
			logger.Info("tls_listening", "addr", cfg.TLSListenAddr)
			if err := publicTLS.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
				listenerErrors <- err
			}
		}()
	}
	if publicHTTP != nil {
		go func() {
			logger.Info("http_redirect_listening", "addr", cfg.HTTPListenAddr)
			if err := publicHTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				listenerErrors <- err
			}
		}()
	}

	exitCode := 0
	select {
	case <-ctx.Done():
		logger.Info("shutdown_requested", "signal", "interrupt_or_terminate")
	case err := <-listenerErrors:
		logger.Error("listener_failed", "error", err.Error())
		exitCode = 1
	}
	// Stop claiming work as soon as shutdown starts. Integrations drain with
	// the same grace period as HTTP and join before storage closes.
	stopIntegrations()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("http_shutdown_failed", "error", err.Error())
		exitCode = 1
	}
	if err := operatorServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("operator_shutdown_failed", "error", err.Error())
		exitCode = 1
	}
	if publicTLS != nil {
		if err := publicTLS.Shutdown(shutdownCtx); err != nil {
			logger.Error("tls_shutdown_failed", "error", err.Error())
			exitCode = 1
		}
	}
	if publicHTTP != nil {
		if err := publicHTTP.Shutdown(shutdownCtx); err != nil {
			logger.Error("http_redirect_shutdown_failed", "error", err.Error())
			exitCode = 1
		}
	}

	// Wait for the current job handlers before the deferred Close releases SQLite.
	stopJobs()
	workersDone := make(chan struct{})
	go func() {
		jobsWG.Wait()
		close(workersDone)
	}()
	select {
	case <-workersDone:
	case <-time.After(cfg.ShutdownTimeout):
		logger.Warn("job_workers_shutdown_timeout")
	}
	<-integrationsDone
	logger.Info("platform_stopped")
	return exitCode
}

func newLogger(level string, out io.Writer) *slog.Logger {
	var slogLevel slog.Level
	switch level {
	case "debug":
		slogLevel = slog.LevelDebug
	case "warn":
		slogLevel = slog.LevelWarn
	case "error":
		slogLevel = slog.LevelError
	default:
		slogLevel = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{Level: slogLevel})).
		With("service", "core", "version", buildinfo.Version)
}
