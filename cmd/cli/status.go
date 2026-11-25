package main

import (
	"fmt"
	"net/http"
	"time"

	"mcp-hosting/internal/platform/buildinfo"
)

// cmdStatus reports the installation state, optionally through the live API.
func (e *env) cmdStatus(args []string) int {
	flags := newFlagSet("status", e.stderr)
	dataDir := flags.String("data-dir", "", "data directory (defaults to configuration)")
	url := flags.String("url", "", "management URL for an online probe")
	token := flags.String("token", "", "management token for usage details (never logged)")
	host := flags.String("host", "localhost", "Host header for the management origin")
	jsonOut := flags.Bool("json", false, "print machine-readable output")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	report := map[string]any{
		"version": buildinfo.Version,
		"commit":  buildinfo.Commit,
		"built":   buildinfo.Date,
		"ok":      true,
	}
	if *url != "" {
		return e.onlineStatus(*url, *host, *token, report, *jsonOut)
	}

	cfg, err := e.loadConfig(*dataDir)
	if err != nil {
		report["ok"] = false
		report["error"] = err.Error()
		e.printStatus(report, *jsonOut)
		return 1
	}
	ctx, cancel := contextWithSignals()
	defer cancel()
	application, closeFn, err := e.openApp(ctx, cfg)
	if err != nil {
		report["ok"] = false
		report["error"] = err.Error()
		e.printStatus(report, *jsonOut)
		return 1
	}
	defer closeFn()
	ready, reason := application.Readiness.Get()
	report["ready"] = ready
	if reason != "" {
		report["readiness_reason"] = reason
	}
	report["data_dir"] = cfg.DataDir
	if sites, err := application.Store.CountSites(ctx); err == nil {
		report["sites"] = sites
	}
	if backups, err := application.Backup.List(ctx, 1); err == nil && len(backups) > 0 {
		report["backup_state"] = backups[0].State
		report["backup_external_state"] = backups[0].ExternalState
		report["backup_age_seconds"] = int64(time.Since(backups[0].CreatedAt).Seconds())
	} else {
		report["backup_state"] = "none"
		report["warnings"] = []string{"no_backup"}
	}
	if !ready {
		report["ok"] = false
	}
	e.printStatus(report, *jsonOut)
	if report["ok"] == false {
		return 1
	}
	return 0
}

// onlineStatus probes /readyz and optionally /management/v1/usage.
func (e *env) onlineStatus(url, host, token string, report map[string]any, jsonOut bool) int {
	client := &http.Client{Timeout: 5 * time.Second}
	probe, err := http.NewRequest(http.MethodGet, url+"/readyz", nil)
	if err != nil {
		report["ok"] = false
		report["error"] = err.Error()
		e.printStatus(report, jsonOut)
		return 1
	}
	probe.Host = host
	response, err := client.Do(probe)
	if err != nil {
		report["ok"] = false
		report["error"] = err.Error()
		e.printStatus(report, jsonOut)
		return 1
	}
	defer func() { _ = response.Body.Close() }()
	report["ready"] = response.StatusCode == http.StatusOK
	report["ready_status"] = response.StatusCode
	if token != "" {
		usageRequest, err := http.NewRequest(http.MethodGet, url+"/management/v1/usage", nil)
		if err == nil {
			usageRequest.Host = host
			usageRequest.Header.Set("Authorization", "Bearer "+token)
			usageResponse, usageErr := client.Do(usageRequest)
			if usageErr == nil {
				defer func() { _ = usageResponse.Body.Close() }()
				report["usage_status"] = usageResponse.StatusCode
			}
		}
	}
	if response.StatusCode != http.StatusOK {
		report["ok"] = false
	}
	e.printStatus(report, jsonOut)
	if report["ok"] == false {
		return 1
	}
	return 0
}

func (e *env) printStatus(report map[string]any, jsonOut bool) {
	if jsonOut {
		_ = printJSON(e.stdout, report)
		return
	}
	keys := []string{"ok", "version", "commit", "ready", "readiness_reason", "data_dir", "sites",
		"backup_state", "backup_external_state", "backup_age_seconds", "usage_status", "error"}
	for _, key := range keys {
		if value, present := report[key]; present {
			fmt.Fprintf(e.stdout, "%s=%v\n", key, value)
		}
	}
	if warnings, ok := report["warnings"].([]string); ok && len(warnings) > 0 {
		fmt.Fprintf(e.stdout, "warnings=%v\n", warnings)
	}
}
