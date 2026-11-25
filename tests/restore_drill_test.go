//go:build drill

package tests

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/content"
	"mcp-hosting/internal/security"
)

// TestRestoreDrill measures a full installation restore on an independent data
// directory and verifies that sites and records survive.
func TestRestoreDrill(t *testing.T) {
	h, external := newBackupHarness(t, true)
	admin := h.bootstrapAdmin()
	siteID, _ := h.seedBackupSite(admin, "drill-site")
	h.request("POST", managementHost, "/management/v1/sites/"+siteID+"/collections/products/records:upsert",
		map[string]any{"records": []map[string]any{{"title": "Drill", "slug": "drill", "published": true}}}, withToken(admin))

	snapshotStart := time.Now()
	record, err := h.app.Backup.Create(context.Background())
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	snapshotDuration := time.Since(snapshotStart)
	if record.ExternalState != "verified" {
		t.Fatalf("external state = %q", record.ExternalState)
	}
	if _, err := os.Stat(filepath.Join(external, record.FileName)); err != nil {
		t.Fatalf("external copy: %v", err)
	}

	restoreStart := time.Now()
	target := filepath.Join(t.TempDir(), "drill-restore")
	manifest, err := h.app.Backup.RestoreToDirectory(context.Background(), record.ID, target)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	restoreDuration := time.Since(restoreStart)

	openStart := time.Now()
	cfg := h.cfg
	cfg.DataDir = target
	restored, err := app.Open(context.Background(), cfg, app.Options{SkipRecovery: true})
	if err != nil {
		t.Fatalf("open restored: %v", err)
	}
	defer func() { _ = restored.Close() }()
	adminAccount, err := restored.Accounts.Admin(context.Background())
	if err != nil {
		t.Fatalf("restored admin: %v", err)
	}
	principal := security.Principal{
		ID: "acc:" + adminAccount.ID, AccountID: adminAccount.ID, Role: security.RoleOwner,
		Kind: "account", Audience: "management",
		Scopes: security.ScopeSet{security.ScopeSitesRead: struct{}{}, security.ScopeSitesWrite: struct{}{}},
	}
	site, err := restored.Sites.Get(context.Background(), principal, siteID, "drill")
	if err != nil {
		t.Fatalf("restored site: %v", err)
	}
	_, total, err := restored.Content.ListRecords(context.Background(), siteID, "products", content.RecordQuery{Limit: 10})
	if err != nil || total < 1 {
		t.Fatalf("restored records: total=%d err=%v", total, err)
	}
	openDuration := time.Since(openStart)
	rto := snapshotDuration + restoreDuration + openDuration

	evidence := map[string]any{
		"drill": "installation restore to an independent data directory",
		"host":  "local (same machine)",
		"backup": map[string]any{
			"id": record.ID, "encrypted": record.Encrypted, "external_state": record.ExternalState,
			"size_bytes": record.SizeBytes, "snapshot_seconds": snapshotDuration.Seconds(),
		},
		"restore": map[string]any{
			"files": len(manifest.Files), "restore_seconds": restoreDuration.Seconds(),
			"open_seconds": openDuration.Seconds(), "rto_seconds": rto.Seconds(),
		},
		"verified": map[string]any{"site_id": site.ID, "records": total, "schema": "products"},
	}
	encoded, _ := json.MarshalIndent(evidence, "", "  ")
	t.Logf("DRILL_RESULT %s", encoded)
	if path := os.Getenv("DRILL_REPORT"); path != "" {
		_ = os.WriteFile(path, append(encoded, '\n'), 0o600)
	}
}
