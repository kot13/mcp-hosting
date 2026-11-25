// Package sqlite implements platform persistence on SQLite. It is the only
// package that knows the database driver (ADR-0002).
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver

	"mcp-hosting/internal/platform/model"
)

// Store is the platform database handle.
type Store struct {
	db   *sql.DB
	path string
}

// Options configures the SQLite connection.
type Options struct {
	// Path is the database file path. Required.
	Path string
	// BusyTimeout is applied to every connection (default 5s).
	BusyTimeout time.Duration
	// Synchronous is NORMAL or FULL (default NORMAL).
	Synchronous string
	// MaxOpenConns bounds the pool (default 8).
	MaxOpenConns int
}

// Sentinel errors are the domain errors, so callers can match them without
// importing this adapter package.
var (
	// ErrNotFound is returned when a requested row does not exist.
	ErrNotFound = model.ErrNotFound
	// ErrUniqueViolation is returned when a uniqueness constraint is violated.
	ErrUniqueViolation = model.ErrUniqueViolation
	// ErrConflict is returned for optimistic/conditional failures.
	ErrConflict = model.ErrConflict
)

// Open opens (and creates if needed) the platform database, applies connection
// pragmas and verifies that WAL mode is active.
func Open(ctx context.Context, opts Options) (*Store, error) {
	if strings.TrimSpace(opts.Path) == "" {
		return nil, errors.New("sqlite: empty database path")
	}
	abs, err := filepath.Abs(opts.Path)
	if err != nil {
		return nil, fmt.Errorf("sqlite: resolve path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
		return nil, fmt.Errorf("sqlite: create data directory: %w", err)
	}
	dsn, err := buildDSN(abs, opts)
	if err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open: %w", err)
	}
	maxConns := opts.MaxOpenConns
	if maxConns <= 0 {
		maxConns = 8
	}
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(maxConns)
	db.SetConnMaxIdleTime(5 * time.Minute)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: ping: %w", err)
	}

	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: read journal_mode: %w", err)
	}
	if !strings.EqualFold(mode, "wal") {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: WAL mode is not active (journal_mode=%s)", mode)
	}

	// The database holds credential hashes and audit records; keep it private to
	// the process user. Best effort: some filesystems/containers do not allow it.
	_ = os.Chmod(abs, 0o600)

	return &Store{db: db, path: abs}, nil
}

func buildDSN(path string, opts Options) (string, error) {
	synchronous := strings.ToUpper(strings.TrimSpace(opts.Synchronous))
	if synchronous == "" {
		synchronous = "NORMAL"
	}
	if synchronous != "NORMAL" && synchronous != "FULL" {
		return "", fmt.Errorf("sqlite: unsupported synchronous level %q", opts.Synchronous)
	}
	busy := opts.BusyTimeout
	if busy <= 0 {
		busy = 5 * time.Second
	}

	// _pragma values are applied to every new connection, not just the first.
	params := url.Values{}
	params.Add("_pragma", "journal_mode(WAL)")
	params.Add("_pragma", "synchronous("+synchronous+")")
	params.Add("_pragma", "busy_timeout("+strconv.FormatInt(busy.Milliseconds(), 10)+")")
	params.Add("_pragma", "foreign_keys(ON)")
	params.Add("_pragma", "temp_store(MEMORY)")
	params.Add("_pragma", "journal_size_limit(67108864)")
	// All explicit transactions take the write lock immediately, which avoids
	// lock-upgrade deadlocks between HTTP handlers, jobs and the CLI.
	params.Set("_txlock", "immediate")

	escaped := (&url.URL{Path: path}).EscapedPath()
	return "file:" + escaped + "?" + params.Encode(), nil
}

// DB exposes the underlying handle for migrations and tests. Callers must not
// bypass the store for domain writes.
func (s *Store) DB() *sql.DB { return s.db }

// Path returns the database file path.
func (s *Store) Path() string { return s.path }

// Ping checks storage availability for readiness probes.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// Close closes all pooled connections.
func (s *Store) Close() error { return s.db.Close() }

// timestampLayout is fixed-width so stored timestamps sort chronologically as
// text and compare correctly in SQL.
const timestampLayout = "2006-01-02T15:04:05.000Z"

func formatTime(t time.Time) string {
	return t.UTC().Format(timestampLayout)
}

func parseTime(raw string) (time.Time, error) {
	t, err := time.Parse(timestampLayout, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("sqlite: parse timestamp %q: %w", raw, err)
	}
	return t.UTC(), nil
}

func parseTimePtr(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid || ns.String == "" {
		return nil, nil
	}
	t, err := parseTime(ns.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func isUniqueViolation(err error) bool {
	var serr interface{ Code() int }
	if errors.As(err, &serr) {
		code := serr.Code()
		// SQLITE_CONSTRAINT_UNIQUE (2067) and SQLITE_CONSTRAINT_PRIMARYKEY (1555)
		return code == 2067 || code == 1555
	}
	return false
}

func isBusy(err error) bool {
	var serr interface{ Code() int }
	if errors.As(err, &serr) {
		code := serr.Code()
		return code == 5 || code == 6 || code == 261 || code == 262 // BUSY / LOCKED families
	}
	return false
}
