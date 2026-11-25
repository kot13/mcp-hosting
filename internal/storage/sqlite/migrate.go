package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Migration is one ordered, checksummed revision of the platform schema.
type Migration struct {
	Version  int
	Name     string
	SQL      string
	Checksum string
}

// LoadMigrations reads and sorts <version>_<name>.sql files from fsys.
func LoadMigrations(fsys fs.FS) ([]Migration, error) {
	names, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return nil, fmt.Errorf("migrations: list: %w", err)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("migrations: no *.sql files in %s", fsys)
	}
	sort.Strings(names)

	seen := make(map[int]string, len(names))
	out := make([]Migration, 0, len(names))
	for _, name := range names {
		base := path.Base(name)
		version, migName, err := parseMigrationName(base)
		if err != nil {
			return nil, err
		}
		if prev, ok := seen[version]; ok {
			return nil, fmt.Errorf("migrations: duplicate version %d (%s and %s)", version, prev, base)
		}
		seen[version] = base
		body, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, fmt.Errorf("migrations: read %s: %w", base, err)
		}
		if strings.TrimSpace(string(body)) == "" {
			return nil, fmt.Errorf("migrations: %s is empty", base)
		}
		sum := sha256.Sum256(body)
		out = append(out, Migration{
			Version:  version,
			Name:     migName,
			SQL:      string(body),
			Checksum: hex.EncodeToString(sum[:]),
		})
	}
	return out, nil
}

func parseMigrationName(base string) (int, string, error) {
	stem, ok := strings.CutSuffix(base, ".sql")
	if !ok {
		return 0, "", fmt.Errorf("migrations: %s does not end with .sql", base)
	}
	num, name, ok := strings.Cut(stem, "_")
	if !ok || num == "" || name == "" {
		return 0, "", fmt.Errorf("migrations: %s must be named <version>_<name>.sql", base)
	}
	version, err := strconv.Atoi(num)
	if err != nil || version <= 0 {
		return 0, "", fmt.Errorf("migrations: %s has an invalid version", base)
	}
	return version, name, nil
}

// Migrate applies all pending migrations exactly once under an exclusive SQLite
// lock. Applied revisions are checksum verified, so an edited, already applied
// migration fails loudly instead of silently diverging between installations.
func Migrate(ctx context.Context, db *sql.DB, fsys fs.FS) error {
	migrations, err := LoadMigrations(fsys)
	if err != nil {
		return err
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("migrations: acquire connection: %w", err)
	}
	defer func() { _ = conn.Close() }()

	// BEGIN EXCLUSIVE serializes concurrent migrators (Core and offline CLI).
	if _, err := conn.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
		return fmt.Errorf("migrations: begin exclusive: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()

	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		name       TEXT NOT NULL,
		checksum   TEXT NOT NULL,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("migrations: create schema_migrations: %w", err)
	}

	applied := make(map[int]string)
	rows, err := conn.QueryContext(ctx, "SELECT version, checksum FROM schema_migrations")
	if err != nil {
		return fmt.Errorf("migrations: read applied revisions: %w", err)
	}
	for rows.Next() {
		var version int
		var checksum string
		if err := rows.Scan(&version, &checksum); err != nil {
			_ = rows.Close()
			return fmt.Errorf("migrations: scan applied revision: %w", err)
		}
		applied[version] = checksum
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("migrations: iterate applied revisions: %w", err)
	}
	_ = rows.Close()

	appliedCount := len(applied)
	for _, migration := range migrations {
		if checksum, ok := applied[migration.Version]; ok {
			if checksum != migration.Checksum {
				return fmt.Errorf("migrations: revision %d was modified after being applied (checksum mismatch)", migration.Version)
			}
			continue
		}
		if _, err := conn.ExecContext(ctx, migration.SQL); err != nil {
			return fmt.Errorf("migrations: apply %d_%s: %w", migration.Version, migration.Name, err)
		}
		if _, err := conn.ExecContext(ctx,
			"INSERT INTO schema_migrations (version, name, checksum, applied_at) VALUES (?, ?, ?, ?)",
			migration.Version, migration.Name, migration.Checksum, formatTime(time.Now()),
		); err != nil {
			return fmt.Errorf("migrations: record %d_%s: %w", migration.Version, migration.Name, err)
		}
		appliedCount++
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("migrations: commit: %w", err)
	}
	committed = true
	return nil
}

// SchemaVersion returns the highest applied migration version (0 when the
// database has not been migrated yet).
func SchemaVersion(ctx context.Context, db *sql.DB) (int, error) {
	var version sql.NullInt64
	err := db.QueryRowContext(ctx,
		"SELECT MAX(version) FROM schema_migrations",
	).Scan(&version)
	if err != nil {
		return 0, err
	}
	return int(version.Int64), nil
}
