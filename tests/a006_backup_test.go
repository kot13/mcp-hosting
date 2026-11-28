package tests

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/backup"
	"mcp-hosting/internal/platform/config"
	"mcp-hosting/internal/platform/content"
	"mcp-hosting/internal/security"
)

func newBackupHarness(t *testing.T, key bool) (*harness, string) {
	t.Helper()
	external := t.TempDir()
	options := []func(*config.Config){
		func(cfg *config.Config) {
			cfg.BackupExternalDir = external
			if key {
				secret := make([]byte, 32)
				if _, err := rand.Read(secret); err != nil {
					t.Fatal(err)
				}
				cfg.BackupKey = base64.StdEncoding.EncodeToString(secret)
			}
		},
	}
	return newHarnessWithOptions(t, app.Options{}, options...), external
}

func (h *harness) seedBackupSite(admin, slug string) (string, string) {
	h.t.Helper()
	siteID := h.newSite(admin, "Backup Site", slug)
	depID := h.prepareAndUpload(admin, siteID, makeZip(h.t, []zipEntry{
		{Name: "manifest.json", Body: []byte(`{"schema_version":1,"name":"Backup Site","public_dir":"public"}`)},
		{Name: "public/index.html", Body: []byte(`<!doctype html><h1>backup</h1>`)},
	}))
	if response := h.validateDeployment(admin, siteID, depID); response.Status != http.StatusOK {
		h.t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, depID, ""); response.Status != http.StatusOK {
		h.t.Fatalf("publish: %s", response)
	}
	h.applySchema(admin, siteID, collectionSchema(""))
	return siteID, depID
}

// TestA006_03_ConsistentSnapshot creates a snapshot while writes are running,
// then restores it into a fresh installation and checks the data.
func TestA006_03_ConsistentSnapshot(t *testing.T) {
	h, _ := newBackupHarness(t, false)
	admin := h.bootstrapAdmin()
	siteID, _ := h.seedBackupSite(admin, "backup-site")

	var wait sync.WaitGroup
	stop := make(chan struct{})
	for worker := 0; worker < 3; worker++ {
		wait.Add(1)
		go func(worker int) {
			defer wait.Done()
			for index := 0; ; index++ {
				select {
				case <-stop:
					return
				default:
				}
				payload := map[string]any{"records": []map[string]any{{
					"title": "Concurrent", "slug": "concurrent-" + string(rune('a'+worker)) + "-" + time.Now().Format("150405.000000"),
				}}}
				h.request(http.MethodPost, managementHost,
					"/management/v1/sites/"+siteID+"/collections/products/records:upsert", payload, withToken(admin))
			}
		}(worker)
	}
	record, err := h.app.Backup.Create(context.Background())
	close(stop)
	wait.Wait()
	if err != nil {
		t.Fatalf("create backup: %v", err)
	}
	if record.State != "ready" && record.State != "verified" {
		t.Fatalf("state = %q", record.State)
	}
	if err := h.app.Backup.Verify(context.Background(), record.ID); err != nil {
		t.Fatalf("verify: %v", err)
	}

	target := filepath.Join(t.TempDir(), "restored")
	manifest, err := h.app.Backup.RestoreToDirectory(context.Background(), record.ID, target)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if manifest.Kind != "installation" || manifest.Metadata.Sites == 0 {
		t.Fatalf("manifest = %+v", manifest)
	}
	if _, err := os.Stat(filepath.Join(target, "platform.sqlite")); err != nil {
		t.Fatalf("restored platform db: %v", err)
	}

	cfg := h.cfg
	cfg.DataDir = target
	restored, err := app.Open(context.Background(), cfg, app.Options{SkipRecovery: true})
	if err != nil {
		t.Fatalf("open restored installation: %v", err)
	}
	defer func() { _ = restored.Close() }()
	account, err := restored.Accounts.Admin(context.Background())
	if err != nil {
		t.Fatalf("restored admin account: %v", err)
	}
	principal := security.Principal{
		ID: "acc:" + account.ID, AccountID: account.ID, Role: security.RoleOwner, Kind: "account",
		Audience: "management",
		Scopes:   security.ScopeSet{security.ScopeSitesRead: struct{}{}, security.ScopeSitesWrite: struct{}{}},
	}
	records, total, err := restored.Content.ListRecords(context.Background(), siteID, "products",
		content.RecordQuery{Limit: 10, Offset: 0})
	if err != nil {
		t.Fatalf("restored records: %v", err)
	}
	if total < 1 || len(records) < 1 {
		t.Fatalf("restored record count = %d", total)
	}
	found := false
	for _, site := range []string{siteID} {
		if _, err := restored.Sites.Get(context.Background(), principal, site, "restore-check"); err == nil {
			found = true
		}
	}
	if !found {
		t.Fatal("restored installation lost the site")
	}
}

// TestA006_03_EncryptionAndExternalTarget covers encrypted external copies,
// wrong-key detection and corruption detection.
func TestA006_03_EncryptionAndExternalTarget(t *testing.T) {
	h, external := newBackupHarness(t, true)
	admin := h.bootstrapAdmin()
	h.seedBackupSite(admin, "encrypted-site")

	record, err := h.app.Backup.Create(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !record.Encrypted || !strings.HasSuffix(record.FileName, ".enc") {
		t.Fatalf("record is not encrypted: %+v", record)
	}
	if record.ExternalState != "verified" {
		t.Fatalf("external state = %q", record.ExternalState)
	}
	if _, err := os.Stat(filepath.Join(external, record.FileName)); err != nil {
		t.Fatalf("external copy is missing: %v", err)
	}

	// A wrong key cannot decrypt: restore fails closed.
	wrongKey := make([]byte, 32)
	broken, err := backup.New(backup.Config{
		DataDir: h.cfg.DataDir, PlatformDB: h.app.Store.DB(), SiteDB: h.app.SiteDB, Store: h.app.Store,
		Key: wrongKey, Now: time.Now, Retention: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := broken.RestoreToDirectory(context.Background(), record.ID, filepath.Join(t.TempDir(), "wrong")); err == nil {
		t.Fatal("wrong key restored an encrypted snapshot")
	}

	// Corrupting the archive is detected by checksum verification.
	path := filepath.Join(h.cfg.DataDir, "backups", record.FileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 0xff
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.app.Backup.Verify(context.Background(), record.ID); err == nil {
		t.Fatal("corrupted snapshot verified")
	}
}

// TestA006_05_ExportHasNoSecrets proves a site export is portable and excludes
// platform credentials.
func TestA006_05_ExportHasNoSecrets(t *testing.T) {
	h, _ := newBackupHarness(t, false)
	admin := h.bootstrapAdmin()
	siteID, _ := h.seedBackupSite(admin, "export-site")
	h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/collections/products/records:upsert",
		map[string]any{"records": []map[string]any{{"title": "Exported", "slug": "exported"}}}, withToken(admin))

	record, err := h.app.Backup.ExportSite(context.Background(), siteID, "")
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if record.Kind != "site" || record.SHA256 == "" {
		t.Fatalf("export record = %+v", record)
	}
	path := filepath.Join(h.cfg.DataDir, "exports", record.FileName)
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "export")
	manifest, err := h.app.Backup.RestoreToDirectory(context.Background(), record.ID, target)
	if err != nil {
		t.Fatalf("extract export: %v", err)
	}
	if manifest.Kind != "site" || manifest.SiteID != siteID {
		t.Fatalf("export manifest = %+v", manifest)
	}
	if _, err := os.Stat(filepath.Join(target, "platform.sqlite")); !os.IsNotExist(err) {
		t.Fatal("export contains the platform database")
	}
	records, err := os.ReadFile(filepath.Join(target, "records.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(records), "Exported") {
		t.Fatal("export lost business records")
	}
	if strings.Contains(string(records), "token_hash") || strings.Contains(string(records), "mch_") {
		t.Fatal("export contains credentials")
	}
}

// TestA006_03_RetentionAndMCPTools covers retention trimming and the MCP tools.
func TestA006_03_RetentionAndMCPTools(t *testing.T) {
	external := t.TempDir()
	h := newHarnessWithOptions(t, app.Options{}, func(cfg *config.Config) {
		cfg.BackupRetention = 2
		cfg.BackupExternalDir = external
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			t.Fatal(err)
		}
		cfg.BackupKey = base64.StdEncoding.EncodeToString(secret)
	})
	admin := h.bootstrapAdmin()
	siteID, _ := h.seedBackupSite(admin, "retention-site")
	ctx := context.Background()

	first, err := h.app.Backup.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	second, err := h.app.Backup.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	session := h.mcpConnect(t, admin)
	exported := callToolOK(t, session, "prepare_export", map[string]any{"site_id": siteID})["export"].(map[string]any)
	exportID := exported["id"].(string)
	if got := exported["file_name"]; got != exportID+".tar.gz" {
		t.Fatalf("export filename = %v, want %s.tar.gz", got, exportID)
	}
	third, err := h.app.Backup.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	records, err := h.app.Backup.List(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 || records[0].ID != third.ID || records[1].ID != second.ID {
		t.Fatalf("retention must keep the two newest installation snapshots: %+v", records)
	}
	for _, dir := range []string{filepath.Join(h.cfg.DataDir, "backups"), external} {
		if _, err := os.Stat(filepath.Join(dir, first.FileName)); !os.IsNotExist(err) {
			t.Fatalf("trimmed snapshot still exists in %s", dir)
		}
		if _, err := os.Stat(filepath.Join(dir, second.FileName)); err != nil {
			t.Fatalf("retained snapshot missing from %s: %v", dir, err)
		}
	}
	if err := h.app.Backup.Verify(ctx, exportID); err != nil {
		t.Fatalf("verify export after installation retention: %v", err)
	}

	// MCP: create_backup and get_backup are available to the installation admin.
	created := callToolOK(t, session, "create_backup", map[string]any{})
	record, _ := created["backup"].(map[string]any)
	id, _ := record["id"].(string)
	if id == "" {
		t.Fatalf("create_backup returned %+v", created)
	}
	got := callToolOK(t, session, "get_backup", map[string]any{"backup_id": id})
	if got["backup"].(map[string]any)["id"] != id {
		t.Fatalf("get_backup = %+v", got)
	}
	listed := callToolOK(t, session, "get_backup", map[string]any{})
	if len(listed["items"].([]any)) == 0 {
		t.Fatal("get_backup list is empty")
	}
}
