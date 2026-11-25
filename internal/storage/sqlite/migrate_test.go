package sqlite

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"

	"mcp-hosting/migrations"
)

func TestEmbeddedMigrationsApplyOnce(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	if err := Migrate(ctx, store.DB(), migrations.FS); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	version, err := SchemaVersion(ctx, store.DB())
	if err != nil {
		t.Fatal(err)
	}
	if version < 1 {
		t.Fatalf("schema version = %d, want >= 1", version)
	}

	// Re-running must be a no-op, not an error (A001-06).
	if err := Migrate(ctx, store.DB(), migrations.FS); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	again, err := SchemaVersion(ctx, store.DB())
	if err != nil {
		t.Fatal(err)
	}
	if again != version {
		t.Fatalf("schema version changed on re-run: %d -> %d", version, again)
	}

	var applied int
	if err := store.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&applied); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadMigrations(migrations.FS)
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	if applied != len(loaded) {
		t.Fatalf("applied migrations = %d, want %d", applied, len(loaded))
	}
}

func TestMigrationChecksumMismatchIsRejected(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	original := fstest.MapFS{
		"0001_init.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE widgets (id TEXT PRIMARY KEY);`)},
	}
	if err := Migrate(ctx, store.DB(), original); err != nil {
		t.Fatalf("migrate original: %v", err)
	}

	modified := fstest.MapFS{
		"0001_init.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE widgets (id TEXT PRIMARY KEY, extra TEXT);`)},
	}
	err := Migrate(ctx, store.DB(), modified)
	if err == nil {
		t.Fatal("expected a checksum mismatch error")
	}
	if !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestBrokenMigrationFails(t *testing.T) {
	store := openTestStore(t)
	broken := fstest.MapFS{
		"0001_broken.sql": &fstest.MapFile{Data: []byte(`CREATE TABLE (`)},
	}
	if err := Migrate(context.Background(), store.DB(), broken); err == nil {
		t.Fatal("expected a migration error")
	}
}

func TestLoadMigrationsOrderAndNames(t *testing.T) {
	fsys := fstest.MapFS{
		"0002_second.sql": &fstest.MapFile{Data: []byte("SELECT 2;")},
		"0001_first.sql":  &fstest.MapFile{Data: []byte("SELECT 1;")},
	}
	loaded, err := LoadMigrations(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 2 || loaded[0].Version != 1 || loaded[1].Version != 2 {
		t.Fatalf("unexpected order: %+v", loaded)
	}
	if loaded[0].Name != "first" || loaded[0].Checksum == "" {
		t.Fatalf("unexpected migration metadata: %+v", loaded[0])
	}

	invalid := map[string]fstest.MapFS{
		"bad name":  {"init.sql": &fstest.MapFile{Data: []byte("SELECT 1;")}},
		"zero":      {"0000_init.sql": &fstest.MapFile{Data: []byte("SELECT 1;")}},
		"duplicate": {"0001_a.sql": &fstest.MapFile{Data: []byte("SELECT 1;")}, "0001_b.sql": &fstest.MapFile{Data: []byte("SELECT 2;")}},
		"empty":     {"0001_empty.sql": &fstest.MapFile{Data: []byte("   ")}},
	}
	for name, fsys := range invalid {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadMigrations(fsys); err == nil {
				t.Fatalf("expected an error for %s", name)
			}
		})
	}
}
