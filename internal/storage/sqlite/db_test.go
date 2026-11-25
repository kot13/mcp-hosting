package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"mcp-hosting/internal/platform/model"
	"mcp-hosting/migrations"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(context.Background(), Options{Path: filepath.Join(t.TempDir(), "platform.sqlite")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func migrateTestStore(t *testing.T, store *Store) {
	t.Helper()
	if err := Migrate(context.Background(), store.DB(), migrations.FS); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
}

// TestPragmasApplyToEveryConnection proves that settings are per-connection and
// not only applied to the first pooled connection (FR-003, ADR-0002).
func TestPragmasApplyToEveryConnection(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	first, err := store.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	second, err := store.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Close() }()

	check := func(name string, conn *sql.Conn) {
		t.Helper()
		var journal string
		if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal); err != nil {
			t.Fatalf("%s journal_mode: %v", name, err)
		}
		if journal != "wal" {
			t.Fatalf("%s journal_mode = %q, want wal", name, journal)
		}
		var foreignKeys int
		if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
			t.Fatalf("%s foreign_keys: %v", name, err)
		}
		if foreignKeys != 1 {
			t.Fatalf("%s foreign_keys = %d, want 1", name, foreignKeys)
		}
		var busyTimeout int
		if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
			t.Fatalf("%s busy_timeout: %v", name, err)
		}
		if busyTimeout != 5000 {
			t.Fatalf("%s busy_timeout = %d, want 5000", name, busyTimeout)
		}
		var synchronous int
		if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
			t.Fatalf("%s synchronous: %v", name, err)
		}
		if synchronous != 1 {
			t.Fatalf("%s synchronous = %d, want 1 (NORMAL)", name, synchronous)
		}
	}
	check("connection-1", first)
	check("connection-2", second)
}

func TestForeignKeysAreEnforced(t *testing.T) {
	store := openTestStore(t)
	migrateTestStore(t, store)

	_, err := store.DB().ExecContext(context.Background(),
		`INSERT INTO principals (id, account_id, kind, name, created_at)
		 VALUES ('prn_x', 'acc_missing', 'account', 'x', ?)`, formatTime(time.Now()))
	if err == nil {
		t.Fatal("expected a foreign key violation")
	}
	if isUniqueViolation(err) {
		t.Fatal("foreign key violation must not be reported as a unique violation")
	}
}

func TestUniqueViolationIsDetected(t *testing.T) {
	store := openTestStore(t)
	migrateTestStore(t, store)
	ctx := context.Background()

	account := model.Account{ID: "acc_1", Name: "one", Kind: model.KindOwner, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	principal := model.Principal{ID: "prn_1", AccountID: account.ID, Kind: model.PrincipalKindAccount, Name: "one", CreatedAt: time.Now()}
	if _, _, err := store.CreateAccountWithPrincipal(ctx, account, principal, model.AuditEvent{
		OccurredAt: time.Now(), Action: "test", Result: model.AuditResultSuccess, RequestID: "req_test",
	}); err != nil {
		t.Fatalf("CreateAccountWithPrincipal: %v", err)
	}

	duplicate := model.Account{ID: "acc_2", Name: "one", Kind: model.KindOwner, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	duplicatePrincipal := model.Principal{ID: "prn_2", AccountID: duplicate.ID, Kind: model.PrincipalKindAccount, Name: "two", CreatedAt: time.Now()}
	_, _, err := store.CreateAccountWithPrincipal(ctx, duplicate, duplicatePrincipal, model.AuditEvent{
		OccurredAt: time.Now(), Action: "test", Result: model.AuditResultSuccess, RequestID: "req_test",
	})
	if !errors.Is(err, ErrUniqueViolation) {
		t.Fatalf("expected ErrUniqueViolation, got %v", err)
	}
}

func TestOpenRejectsInvalidSynchronous(t *testing.T) {
	_, err := Open(context.Background(), Options{Path: filepath.Join(t.TempDir(), "x.sqlite"), Synchronous: "OFF"})
	if err == nil {
		t.Fatal("expected an error for an unsupported synchronous level")
	}
}

func TestTimestampsRoundTrip(t *testing.T) {
	want := time.Date(2026, 11, 24, 12, 34, 56, 789_000_000, time.UTC)
	encoded := formatTime(want)
	got, err := parseTime(encoded)
	if err != nil {
		t.Fatalf("parseTime: %v", err)
	}
	if !got.Equal(want) {
		t.Fatalf("round trip = %v, want %v", got, want)
	}
	if encoded != "2026-11-24T12:34:56.789Z" {
		t.Fatalf("unexpected encoding: %q", encoded)
	}
}
