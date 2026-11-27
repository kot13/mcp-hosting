package sqlite

import (
	"context"
	"crypto/sha256"
	"io/fs"
	"testing"
	"testing/fstest"
	"time"

	"mcp-hosting/migrations"
)

// TestMigration0002PreservesStageOneData proves that rebuilding the sites table
// keeps existing sites, tokens and their foreign keys intact.
func TestMigration0002PreservesStageOneData(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	stageOneSQL, err := fs.ReadFile(migrations.FS, "0001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	onlyStageOne := fstest.MapFS{"0001_init.sql": &fstest.MapFile{Data: stageOneSQL}}
	if err := Migrate(ctx, store.DB(), onlyStageOne); err != nil {
		t.Fatalf("apply 0001: %v", err)
	}
	if version, _ := SchemaVersion(ctx, store.DB()); version != 1 {
		t.Fatalf("schema version = %d", version)
	}

	now := formatTime(time.Now())
	statements := []string{
		`INSERT INTO accounts (id, name, kind, created_at, updated_at) VALUES ('acc_old', 'legacy', 'owner', '` + now + `', '` + now + `')`,
		`INSERT INTO principals (id, account_id, kind, name, created_at) VALUES ('prn_old', 'acc_old', 'account', 'legacy', '` + now + `')`,
		`INSERT INTO sites (id, account_id, slug, name, status, created_at, updated_at) VALUES ('site_old', 'acc_old', 'legacy', 'Legacy', 'unpublished', '` + now + `', '` + now + `')`,
	}
	for _, statement := range statements {
		if _, err := store.DB().ExecContext(ctx, statement); err != nil {
			t.Fatalf("insert stage one data: %v", err)
		}
	}
	sum := sha256.Sum256([]byte("legacy-token"))
	if _, err := store.DB().ExecContext(ctx,
		`INSERT INTO tokens (id, principal_id, site_id, token_hash, token_prefix, scopes, created_at)
		 VALUES ('tok_old', 'prn_old', 'site_old', ?, 'mch_legacy', '["sites:read"]', ?)`,
		sum[:], now); err != nil {
		t.Fatalf("insert token: %v", err)
	}

	if err := Migrate(ctx, store.DB(), migrations.FS); err != nil {
		t.Fatalf("apply 0002: %v", err)
	}
	if version, _ := SchemaVersion(ctx, store.DB()); version != 6 {
		t.Fatalf("schema version after all migrations = %d", version)
	}

	var slug, status, active string
	if err := store.DB().QueryRowContext(ctx,
		`SELECT slug, status, COALESCE(active_deployment_id, '') FROM sites WHERE id = 'site_old'`).Scan(&slug, &status, &active); err != nil {
		t.Fatalf("read migrated site: %v", err)
	}
	if slug != "legacy" || status != "unpublished" || active != "" {
		t.Fatalf("migrated site = %q %q %q", slug, status, active)
	}

	// The token still references the recreated sites table.
	if _, err := store.DB().ExecContext(ctx, `UPDATE tokens SET site_id = 'site_missing' WHERE id = 'tok_old'`); err == nil {
		t.Fatal("foreign key from tokens to sites was lost")
	}
	if _, err := store.DB().ExecContext(ctx, `UPDATE accounts SET kind = 'owner' WHERE id = 'acc_old'`); err != nil {
		t.Fatalf("accounts damaged by migration: %v", err)
	}
	// New stage 002 objects exist.
	var settings int
	if err := store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM platform_settings`).Scan(&settings); err != nil {
		t.Fatalf("platform_settings missing: %v", err)
	}
	var deployments int
	if err := store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM deployments`).Scan(&deployments); err != nil {
		t.Fatalf("deployments missing: %v", err)
	}
}
