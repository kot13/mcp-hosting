package tests

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"mcp-hosting/internal/platform/app"
	"mcp-hosting/internal/platform/backup"
	"mcp-hosting/internal/platform/config"
)

// TestReview_RestoreArchiveWithoutSourceDB restores only from the external file
// and the key, as required for disaster recovery on a clean server.
func TestReview_RestoreArchiveWithoutSourceDB(t *testing.T) {
	h, external := newBackupHarness(t, true)
	admin := h.bootstrapAdmin()
	siteID, _ := h.seedBackupSite(admin, "dr-archive")
	record, err := h.app.Backup.Create(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	key, err := backup.DecodeKey(h.cfg.BackupKey)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the archive surviving the server: copy it outside the data dir.
	offsite := filepath.Join(t.TempDir(), "offsite.tar.gz.enc")
	data, err := os.ReadFile(filepath.Join(external, record.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(offsite, data, 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "clean")
	manifest, err := backup.RestoreArchive(context.Background(), offsite, target, key, time.Now())
	if err != nil {
		t.Fatalf("restore archive: %v", err)
	}
	if manifest.Kind != "installation" {
		t.Fatalf("manifest = %+v", manifest)
	}
	// Releases and media must live under sites/<id>/..., not at the archive root.
	siteDir := filepath.Join(target, "sites", siteID)
	if _, err := os.Stat(filepath.Join(siteDir, "data.sqlite")); err != nil {
		t.Fatalf("restored site db: %v", err)
	}
	if _, err := os.Stat(filepath.Join(siteDir, "deployments")); err != nil {
		t.Fatalf("restored deployments are not under sites/<id>: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "deployments")); !os.IsNotExist(err) {
		t.Fatal("deployments leaked to the archive root")
	}

	// Wrong/missing key fails closed and does not half-restore.
	if _, err := backup.RestoreArchive(context.Background(), offsite, filepath.Join(t.TempDir(), "nokey"), nil, time.Now()); err == nil {
		t.Fatal("encrypted archive restored without a key")
	}
	if _, err := backup.RestoreArchive(context.Background(), offsite, filepath.Join(t.TempDir(), "wrong"), make([]byte, 32), time.Now()); err == nil {
		t.Fatal("encrypted archive restored with a wrong key")
	}
}

// TestReview_RetentionProtectsExternal keeps the newest externally verified copy
// even when later snapshots fail to reach the external target.
func TestReview_RetentionProtectsExternal(t *testing.T) {
	external := t.TempDir()
	h := newHarnessWithOptions(t, app.Options{}, func(cfg *config.Config) {
		cfg.BackupRetention = 2
		cfg.BackupExternalDir = external
		cfg.BackupKey = reviewBackupKey(t)
	})
	admin := h.bootstrapAdmin()
	h.seedBackupSite(admin, "retention-external")

	verified, err := h.app.Backup.Create(context.Background())
	if err != nil || verified.ExternalState != "verified" {
		t.Fatalf("first snapshot = %+v err=%v", verified, err)
	}
	// Break the external target: later snapshots are ready but not verified.
	if err := os.Rename(external, external+".off"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(external, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		record, err := h.app.Backup.Create(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if record.ExternalState == "verified" {
			t.Fatalf("snapshot unexpectedly verified with a broken target: %+v", record)
		}
	}
	if _, err := os.Stat(filepath.Join(external+".off", verified.FileName)); err != nil {
		t.Fatalf("newest externally verified snapshot was deleted: %v", err)
	}
	found := false
	records, err := h.app.Backup.List(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.ID == verified.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("verified snapshot row was removed by retention")
	}
}

// TestReview_RestoreSuppressesOldNotifications proves restored installations do
// not resend pending form emails.
func TestReview_RestoreSuppressesOldNotifications(t *testing.T) {
	h, _ := newBackupHarness(t, false)
	admin := h.bootstrapAdmin()
	siteID := h.publishFormsSite(admin, "outbox-restore", leadsSchema, contactForms)
	if response := h.submitForm("outbox-restore", map[string]any{
		"name": "Ada", "email": "ada@example.com", "message": "Hi",
	}, withHeader("Content-Type", "application/json")); response.Status != http.StatusCreated {
		t.Fatalf("submission: %s", response)
	}
	handle, err := h.app.SiteDB.Acquire(context.Background(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	var pending int
	if err := handle.DB.QueryRow(`SELECT COUNT(*) FROM _outbox WHERE status = 'pending'`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	handle.Release()
	if pending == 0 {
		t.Fatal("test setup produced no pending outbox event")
	}

	record, err := h.app.Backup.Create(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "restored")
	if _, err := h.app.Backup.RestoreToDirectory(context.Background(), record.ID, target); err != nil {
		t.Fatal(err)
	}
	cfg := h.cfg
	cfg.DataDir = target
	restored, err := app.Open(context.Background(), cfg, app.Options{SkipRecovery: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restored.Close() }()
	restoredHandle, err := restored.SiteDB.Acquire(context.Background(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	defer restoredHandle.Release()
	var stillPending, disabled int
	if err := restoredHandle.DB.QueryRow(`SELECT COUNT(*) FROM _outbox WHERE status = 'pending'`).Scan(&stillPending); err != nil {
		t.Fatal(err)
	}
	if err := restoredHandle.DB.QueryRow(`SELECT COUNT(*) FROM _outbox WHERE status = 'disabled'`).Scan(&disabled); err != nil {
		t.Fatal(err)
	}
	if stillPending != 0 {
		t.Fatalf("restored installation kept %d pending notifications", stillPending)
	}
	if disabled == 0 {
		t.Fatal("historical event was not explicitly disabled")
	}
}

// TestReview_RecoveryCompletesSchemaTransition covers a crash between activation
// and CompleteSchemaTransition.
func TestReview_RecoveryCompletesSchemaTransition(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Crash Schema", "crash-schema")
	depID := h.prepareAndUpload(admin, siteID, makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(`{"schema_version":1,"name":"Crash","public_dir":"public"}`)},
		{Name: "public/index.html", Body: []byte(`<h1>crash</h1>`)},
	}))
	if response := h.validateDeployment(admin, siteID, depID); response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, depID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}
	// Simulate the crash window: journal schema_applied, transition not completed.
	if err := h.app.Content.ApplyBundleSchema(context.Background(), siteID, depID, []byte(collectionSchema(""))); err != nil {
		t.Fatalf("apply journal: %v", err)
	}
	if _, err := h.app.Deployments.Recover(context.Background()); err != nil {
		t.Fatalf("recover: %v", err)
	}
	// The public projection must see the new collection immediately.
	public := h.request(http.MethodGet, "crash-schema.localhost", "/_api/v1/collections/products?limit=1", nil)
	if public.Status != http.StatusOK {
		t.Fatalf("public data API after recovery = %d %s", public.Status, public)
	}
	var payload struct {
		Items []map[string]any `json:"items"`
	}
	public.decode(t, &payload)
	if payload.Items == nil {
		t.Fatalf("public API did not expose the recovered collection: %s", public)
	}
}

func reviewBackupKey(t *testing.T) string {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(key)
}

// TestReview_ExportKeepsSiteRelativePaths guards the export copyTree regression.
func TestReview_ExportKeepsSiteRelativePaths(t *testing.T) {
	h, _ := newBackupHarness(t, false)
	admin := h.bootstrapAdmin()
	siteID, _ := h.seedBackupSite(admin, "export-paths")
	record, err := h.app.Backup.ExportSite(context.Background(), siteID, "")
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "export")
	if _, err := h.app.Backup.RestoreToDirectory(context.Background(), record.ID, target); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, "sites", siteID, "deployments")); err != nil {
		t.Fatalf("export lost site releases: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "sites", siteID, "data.sqlite")); err != nil {
		t.Fatalf("export lost site database: %v", err)
	}
}
