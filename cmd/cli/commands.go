package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"syscall"
	"time"

	"mcp-hosting/internal/jobs"
	"mcp-hosting/internal/platform/account"
	"mcp-hosting/internal/platform/identity"
	"mcp-hosting/internal/security"
	"mcp-hosting/internal/storage/sqlite"
)

func (e *env) cmdBootstrap(args []string) int {
	flags := newFlagSet("bootstrap", e.stderr)
	name := flags.String("name", account.DefaultAdminName, "installation admin account name")
	dataDir := flags.String("data-dir", "", "data directory (defaults to configuration)")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	cfg, err := e.loadConfig(*dataDir)
	if err != nil {
		return e.fail(err)
	}
	ctx, cancel := contextWithSignals()
	defer cancel()

	application, closeFn, err := e.openApp(ctx, cfg)
	if err != nil {
		return e.fail(err)
	}
	defer closeFn()

	if ready, reason := application.Readiness.Get(); !ready {
		if application.MigrationErr != nil {
			return e.failf("platform is not ready (%s): %v", reason, application.MigrationErr)
		}
		return e.failf("platform is not ready (%s)", reason)
	}

	result, err := application.Accounts.Bootstrap(ctx, *name)
	if err != nil {
		if errors.Is(err, account.ErrAlreadyBootstrapped) {
			fmt.Fprintln(e.stderr, "installation already bootstrapped; nothing was changed")
			return 1
		}
		return e.fail(err)
	}

	// The portal identity is separate from the bootstrap token: the token is the
	// automation credential, the password is for the browser Account Portal.
	password, identityErr := application.EnsureAdminUser(ctx)
	if identityErr != nil {
		fmt.Fprintf(e.stderr, "warning: portal admin identity: %v\n", identityErr)
	}
	if *jsonOut {
		payload := map[string]any{
			"account_id":         result.Account.ID,
			"account_name":       result.Account.Name,
			"principal_id":       result.Principal.ID,
			"token":              result.Token,
			"token_visible_once": true,
			"scopes":             []string{string(security.ScopeAdmin)},
			"data_dir":           cfg.DataDir,
			"portal_url":         "/portal",
			"portal_email":       "admin@localhost",
		}
		if password != "" {
			payload["portal_password"] = password
			payload["portal_password_visible_once"] = true
		}
		_ = printJSON(e.stdout, payload)
		return 0
	}
	fmt.Fprintf(e.stdout, "installation admin created\n\naccount_id:   %s\nprincipal_id: %s\ntoken:        %s\n\n", result.Account.ID, result.Principal.ID, result.Token)
	fmt.Fprintln(e.stdout, "Store this token now: it is shown only once and cannot be recovered.")
	if password != "" {
		fmt.Fprintf(e.stdout, "Account Portal: admin@localhost / %s (shown once)\n", password)
		fmt.Fprintln(e.stdout, "Sign in at /portal and connect MCP clients via OAuth.")
	}
	fmt.Fprintln(e.stdout, "Next: issue an owner credential with 'hosting token create --account <id> --scope sites:read,sites:write'.")
	return 0
}

func (e *env) cmdAccount(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(e.stderr, "usage: hosting account create --name <name>")
		return 2
	}
	switch args[0] {
	case "create":
		return e.cmdAccountCreate(args[1:])
	default:
		fmt.Fprintf(e.stderr, "unknown account subcommand %q\n", args[0])
		return 2
	}
}

func (e *env) cmdInviteCreate(args []string) int {
	flags := newFlagSet("invite create", e.stderr)
	email := flags.String("email", "", "email address of the new user (required)")
	dataDir := flags.String("data-dir", "", "data directory (defaults to configuration)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*email) == "" {
		fmt.Fprintln(e.stderr, "error: --email is required")
		return 2
	}
	cfg, err := e.loadConfig(*dataDir)
	if err != nil {
		return e.fail(err)
	}
	if cfg.AccountRegistration != "invite" {
		return e.failf("ACCOUNT_REGISTRATION must be invite to issue a registration code")
	}
	ctx, cancel := contextWithSignals()
	defer cancel()
	application, closeFn, err := e.openApp(ctx, cfg)
	if err != nil {
		return e.fail(err)
	}
	defer closeFn()
	if ready, reason := application.Readiness.Get(); !ready {
		return e.failf("platform is not ready (%s)", reason)
	}
	code, expiresAt, err := application.Identity.CreateRegistrationInvite(ctx, *email)
	if err != nil {
		return e.fail(err)
	}
	fmt.Fprintf(e.stdout, "Registration link (shown once): %s\nExpires: %s\n",
		identity.RegistrationURL(cfg.OAuthIssuer, code), expiresAt.Format(time.RFC3339))
	return 0
}

func (e *env) cmdAccountCreate(args []string) int {
	flags := newFlagSet("account create", e.stderr)
	name := flags.String("name", "", "account name (required)")
	dataDir := flags.String("data-dir", "", "data directory (defaults to configuration)")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*name) == "" {
		fmt.Fprintln(e.stderr, "error: --name is required")
		return 2
	}

	cfg, err := e.loadConfig(*dataDir)
	if err != nil {
		return e.fail(err)
	}
	ctx, cancel := contextWithSignals()
	defer cancel()

	application, closeFn, err := e.openApp(ctx, cfg)
	if err != nil {
		return e.fail(err)
	}
	defer closeFn()

	created, principal, err := application.Accounts.Create(ctx, security.OperatorPrincipal(), *name)
	if err != nil {
		return e.fail(err)
	}

	if *jsonOut {
		_ = printJSON(e.stdout, map[string]any{
			"account_id":   created.ID,
			"account_name": created.Name,
			"account_kind": created.Kind,
			"principal_id": principal.ID,
		})
		return 0
	}
	fmt.Fprintf(e.stdout, "account created\n\naccount_id:   %s\naccount_name: %s\nprincipal_id: %s\n", created.ID, created.Name, principal.ID)
	fmt.Fprintln(e.stdout, "Next: hosting token create --account "+created.ID+" --scope sites:read,sites:write")
	return 0
}

func (e *env) cmdToken(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(e.stderr, "usage: hosting token create|revoke|list")
		return 2
	}
	switch args[0] {
	case "create":
		return e.cmdTokenCreate(args[1:])
	case "revoke":
		return e.cmdTokenRevoke(args[1:])
	case "list":
		return e.cmdTokenList(args[1:])
	default:
		fmt.Fprintf(e.stderr, "unknown token subcommand %q\n", args[0])
		return 2
	}
}

func (e *env) cmdTokenCreate(args []string) int {
	flags := newFlagSet("token create", e.stderr)
	accountID := flags.String("account", "", "account ID (required)")
	scopeList := flags.String("scope", "", "comma separated scopes, e.g. sites:read,sites:write")
	siteID := flags.String("site", "", "restrict the credential to one site")
	expires := flags.String("expires", "", "lifetime, e.g. 720h (default: no expiry)")
	dataDir := flags.String("data-dir", "", "data directory (defaults to configuration)")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*accountID) == "" {
		fmt.Fprintln(e.stderr, "error: --account is required")
		return 2
	}
	if strings.TrimSpace(*scopeList) == "" {
		fmt.Fprintln(e.stderr, "error: --scope is required")
		return 2
	}

	scopes, err := security.ParseScopeArgs([]string{*scopeList})
	if err != nil {
		return e.fail(err)
	}
	var ttl time.Duration
	if *expires != "" {
		ttl, err = time.ParseDuration(*expires)
		if err != nil || ttl <= 0 {
			return e.failf("--expires must be a positive duration, e.g. 720h")
		}
	}

	cfg, err := e.loadConfig(*dataDir)
	if err != nil {
		return e.fail(err)
	}
	ctx, cancel := contextWithSignals()
	defer cancel()

	application, closeFn, err := e.openApp(ctx, cfg)
	if err != nil {
		return e.fail(err)
	}
	defer closeFn()

	issued, err := application.Accounts.IssueToken(ctx, security.OperatorPrincipal(), account.IssueTokenInput{
		AccountID: *accountID,
		SiteID:    *siteID,
		Scopes:    scopes.Strings(),
		TTL:       ttl,
	})
	if err != nil {
		return e.fail(err)
	}

	if *jsonOut {
		_ = printJSON(e.stdout, map[string]any{
			"token_id":           issued.Token.ID,
			"token":              issued.Plaintext,
			"token_visible_once": true,
			"scopes":             issued.Scopes,
			"site_id":            issued.Token.SiteID,
			"expires_at":         formatOptionalTime(issued.Token.ExpiresAt),
		})
		return 0
	}
	fmt.Fprintf(e.stdout, "credential issued\n\ntoken_id:  %s\nscopes:    %s\n", issued.Token.ID, strings.Join(issued.Scopes, ","))
	if issued.Token.SiteID != "" {
		fmt.Fprintf(e.stdout, "site_id:   %s\n", issued.Token.SiteID)
	}
	if issued.Token.ExpiresAt != nil {
		fmt.Fprintf(e.stdout, "expires_at: %s\n", issued.Token.ExpiresAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(e.stdout, "token:     %s\n\n", issued.Plaintext)
	fmt.Fprintln(e.stdout, "Store this token now: it is shown only once and cannot be recovered.")
	return 0
}

func (e *env) cmdTokenRevoke(args []string) int {
	flags := newFlagSet("token revoke", e.stderr)
	tokenID := flags.String("id", "", "token ID (required)")
	note := flags.String("note", "", "audit note")
	dataDir := flags.String("data-dir", "", "data directory (defaults to configuration)")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*tokenID) == "" {
		fmt.Fprintln(e.stderr, "error: --id is required")
		return 2
	}

	cfg, err := e.loadConfig(*dataDir)
	if err != nil {
		return e.fail(err)
	}
	ctx, cancel := contextWithSignals()
	defer cancel()

	application, closeFn, err := e.openApp(ctx, cfg)
	if err != nil {
		return e.fail(err)
	}
	defer closeFn()

	if err := application.Accounts.RevokeToken(ctx, security.OperatorPrincipal(), *tokenID, *note); err != nil {
		return e.fail(err)
	}
	if *jsonOut {
		_ = printJSON(e.stdout, map[string]any{"token_id": *tokenID, "revoked": true})
		return 0
	}
	fmt.Fprintf(e.stdout, "credential revoked: %s\n", *tokenID)
	return 0
}

func (e *env) cmdTokenList(args []string) int {
	flags := newFlagSet("token list", e.stderr)
	accountID := flags.String("account", "", "account ID (required)")
	dataDir := flags.String("data-dir", "", "data directory (defaults to configuration)")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*accountID) == "" {
		fmt.Fprintln(e.stderr, "error: --account is required")
		return 2
	}

	cfg, err := e.loadConfig(*dataDir)
	if err != nil {
		return e.fail(err)
	}
	ctx, cancel := contextWithSignals()
	defer cancel()

	application, closeFn, err := e.openApp(ctx, cfg)
	if err != nil {
		return e.fail(err)
	}
	defer closeFn()

	tokens, err := application.Accounts.Tokens(ctx, security.OperatorPrincipal(), *accountID)
	if err != nil {
		return e.fail(err)
	}

	type tokenView struct {
		ID        string   `json:"id"`
		Prefix    string   `json:"prefix"`
		Scopes    []string `json:"scopes"`
		SiteID    string   `json:"site_id,omitempty"`
		CreatedAt string   `json:"created_at"`
		ExpiresAt string   `json:"expires_at,omitempty"`
		RevokedAt string   `json:"revoked_at,omitempty"`
		Active    bool     `json:"active"`
	}
	views := make([]tokenView, 0, len(tokens))
	now := time.Now().UTC()
	for _, token := range tokens {
		view := tokenView{
			ID:        token.ID,
			Prefix:    token.Prefix,
			Scopes:    token.Scopes,
			SiteID:    token.SiteID,
			CreatedAt: token.CreatedAt.UTC().Format(time.RFC3339),
			Active:    token.RevokedAt == nil && (token.ExpiresAt == nil || token.ExpiresAt.After(now)),
		}
		view.ExpiresAt = formatOptionalTime(token.ExpiresAt)
		view.RevokedAt = formatOptionalTime(token.RevokedAt)
		views = append(views, view)
	}

	if *jsonOut {
		_ = printJSON(e.stdout, views)
		return 0
	}
	if len(views) == 0 {
		fmt.Fprintln(e.stdout, "no credentials")
		return 0
	}
	for _, view := range views {
		state := "active"
		if !view.Active {
			state = "inactive"
		}
		fmt.Fprintf(e.stdout, "%s  prefix=%s  scopes=%s  state=%s\n", view.ID, view.Prefix, strings.Join(view.Scopes, ","), state)
	}
	return 0
}

func (e *env) cmdSites(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(e.stderr, "usage: hosting sites list")
		return 2
	}
	switch args[0] {
	case "list":
		return e.cmdSitesList(args[1:])
	default:
		fmt.Fprintf(e.stderr, "unknown sites subcommand %q\n", args[0])
		return 2
	}
}

func (e *env) cmdSitesList(args []string) int {
	flags := newFlagSet("sites list", e.stderr)
	dataDir := flags.String("data-dir", "", "data directory (defaults to configuration)")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	cfg, err := e.loadConfig(*dataDir)
	if err != nil {
		return e.fail(err)
	}
	ctx, cancel := contextWithSignals()
	defer cancel()

	application, closeFn, err := e.openApp(ctx, cfg)
	if err != nil {
		return e.fail(err)
	}
	defer closeFn()

	sites, err := application.Store.ListSites(ctx, "", true)
	if err != nil {
		return e.fail(err)
	}

	type siteView struct {
		ID           string `json:"id"`
		Slug         string `json:"slug"`
		Name         string `json:"name"`
		OwnerAccount string `json:"owner_account_id"`
		Status       string `json:"status"`
		PotentialURL string `json:"potential_url"`
		CreatedAt    string `json:"created_at"`
	}
	views := make([]siteView, 0, len(sites))
	for _, site := range sites {
		views = append(views, siteView{
			ID:           site.ID,
			Slug:         site.Slug,
			Name:         site.Name,
			OwnerAccount: site.AccountID,
			Status:       site.PublicationStatus(),
			PotentialURL: cfg.SiteURL(site.Slug),
			CreatedAt:    site.CreatedAt.UTC().Format(time.RFC3339),
		})
	}

	if *jsonOut {
		_ = printJSON(e.stdout, views)
		return 0
	}
	if len(views) == 0 {
		fmt.Fprintln(e.stdout, "no sites")
		return 0
	}
	for _, view := range views {
		fmt.Fprintf(e.stdout, "%s  slug=%s  owner=%s  status=%s  name=%q  url=%s\n",
			view.ID, view.Slug, view.OwnerAccount, view.Status, view.Name, view.PotentialURL)
	}
	return 0
}

func (e *env) cmdJobs(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(e.stderr, "usage: hosting jobs enqueue-test [--message text]")
		return 2
	}
	switch args[0] {
	case "enqueue-test":
		return e.cmdJobsEnqueueTest(args[1:])
	default:
		fmt.Fprintf(e.stderr, "unknown jobs subcommand %q\n", args[0])
		return 2
	}
}

func (e *env) cmdJobsEnqueueTest(args []string) int {
	flags := newFlagSet("jobs enqueue-test", e.stderr)
	message := flags.String("message", "stage-001 job foundation check", "payload message")
	dedup := flags.String("dedup-key", "", "optional deduplication key")
	dataDir := flags.String("data-dir", "", "data directory (defaults to configuration)")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	cfg, err := e.loadConfig(*dataDir)
	if err != nil {
		return e.fail(err)
	}
	ctx, cancel := contextWithSignals()
	defer cancel()

	application, closeFn, err := e.openApp(ctx, cfg)
	if err != nil {
		return e.fail(err)
	}
	defer closeFn()

	payload, err := json.Marshal(jobs.SystemTestPayload{Message: *message})
	if err != nil {
		return e.fail(err)
	}
	job, created, err := application.EnqueueJob(ctx, jobs.SystemTestJobType, payload, *dedup, 3)
	if err != nil {
		return e.fail(err)
	}

	if *jsonOut {
		_ = printJSON(e.stdout, map[string]any{
			"job_id":  job.ID,
			"type":    job.Type,
			"state":   job.State,
			"created": created,
		})
		return 0
	}
	fmt.Fprintf(e.stdout, "job enqueued\n\njob_id: %s\ntype:   %s\nstate:  %s\ncreated: %t\n", job.ID, job.Type, job.State, created)
	if !created {
		fmt.Fprintln(e.stdout, "dedup key already existed: existing job returned")
	}
	return 0
}

func (e *env) cmdDoctor(args []string) int {
	flags := newFlagSet("doctor", e.stderr)
	dataDir := flags.String("data-dir", "", "data directory (defaults to configuration)")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	staticDowngrade := flags.Bool("check-static-downgrade", false, "require all active releases to serve without dynamic pages")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	report := map[string]any{"warnings": []string{}}
	cfg, err := e.loadConfig(*dataDir)
	if err != nil {
		report["ok"] = false
		report["config_error"] = err.Error()
		e.printDoctor(report, *jsonOut)
		return 1
	}
	report["ok"] = true
	report["config"] = cfg.RedactedMap()

	ctx, cancel := contextWithSignals()
	defer cancel()

	application, closeFn, err := e.openApp(ctx, cfg)
	if err != nil {
		report["ok"] = false
		report["storage_error"] = err.Error()
		e.printDoctor(report, *jsonOut)
		return 1
	}
	defer closeFn()

	ready, reason := application.Readiness.Get()
	report["ready"] = ready
	report["readiness_reason"] = reason
	report["database_path"] = application.Store.Path()
	if application.MigrationErr != nil {
		report["migration_error"] = application.MigrationErr.Error()
		report["ok"] = false
	}
	if version, err := sqlite.SchemaVersion(ctx, application.Store.DB()); err == nil {
		report["schema_version"] = version
	} else {
		report["schema_version_error"] = err.Error()
		report["ok"] = false
	}
	if err := application.Store.Ping(ctx); err != nil {
		report["storage_ping_error"] = err.Error()
		report["ok"] = false
	}
	if admin, err := application.Accounts.Admin(ctx); err == nil {
		report["installation_admin_account_id"] = admin.ID
		report["bootstrapped"] = true
	} else {
		report["bootstrapped"] = false
	}

	if *staticDowngrade {
		dynamic, err := application.Deployments.ActiveDynamicSites(ctx)
		if err != nil {
			report["ok"] = false
			report["downgrade_error"] = "active releases could not be verified"
		} else if len(dynamic) != 0 {
			report["ok"] = false
			report["downgrade_error"] = "activate compatible static releases before downgrading"
			report["active_dynamic_sites"] = dynamic
		}
	}

	// Disk headroom: below 1 GiB the platform cannot accept bundles or backups.
	if free, err := diskFree(cfg.DataDir); err == nil {
		report["disk_free_bytes"] = free
		if free < 1<<30 {
			report["warnings"] = append(report["warnings"].([]string), "low_disk_space")
		}
	}
	// Backup visibility: an installation without a verified snapshot is degraded.
	if backups, err := application.Backup.List(ctx, 1); err == nil {
		if len(backups) == 0 {
			report["backup_state"] = "none"
			report["warnings"] = append(report["warnings"].([]string), "no_backup")
		} else {
			report["backup_state"] = backups[0].State
			report["backup_external_state"] = backups[0].ExternalState
			report["backup_age_seconds"] = int64(time.Since(backups[0].CreatedAt).Seconds())
		}
	}
	e.printDoctor(report, *jsonOut)
	if report["ok"] == false {
		return 1
	}
	return 0
}

func (e *env) printDoctor(report map[string]any, jsonOut bool) {
	if jsonOut {
		_ = printJSON(e.stdout, report)
		return
	}
	keys := make([]string, 0, len(report))
	for key := range report {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := report[key]
		if key == "config" {
			fmt.Fprintln(e.stdout, "config:")
			configMap, ok := value.(map[string]string)
			if !ok {
				continue
			}
			configKeys := make([]string, 0, len(configMap))
			for configKey := range configMap {
				configKeys = append(configKeys, configKey)
			}
			sort.Strings(configKeys)
			for _, configKey := range configKeys {
				fmt.Fprintf(e.stdout, "  %s=%s\n", configKey, configMap[configKey])
			}
			continue
		}
		fmt.Fprintf(e.stdout, "%s=%v\n", key, value)
	}
}

// diskFree reports available bytes on the filesystem holding path.
func diskFree(path string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return uint64(stat.Bavail) * uint64(stat.Bsize), nil
}

func formatOptionalTime(value *time.Time) string {
	if value == nil {
		return ""
	}
	return value.UTC().Format(time.RFC3339)
}
