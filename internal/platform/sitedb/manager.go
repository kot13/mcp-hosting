// Package sitedb owns per-site SQLite databases: the bounded connection manager
// (ADR-0016), generated DDL for collections (ADR-0017) and the record store.
package sitedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"mcp-hosting/internal/platform/schemacontract"
	"mcp-hosting/internal/storage/sqlite"
)

// Errors returned by the manager and store.
var (
	ErrClosed        = errors.New("sitedb: manager is closed")
	ErrBusy          = errors.New("sitedb: all site databases are busy")
	ErrNotFound      = errors.New("sitedb: not found")
	ErrDuplicate     = errors.New("sitedb: unique constraint violated")
	ErrForeignKey    = errors.New("sitedb: foreign key violated")
	ErrQuotaExceeded = errors.New("sitedb: quota exceeded")
)

// Options configure the Manager.
type Options struct {
	DataDir     string
	MaxOpen     int
	IdleTimeout time.Duration
	BusyTimeout time.Duration
	Synchronous string
	QuotaBytes  int64
	Now         func() time.Time
}

// Manager opens site databases on demand and keeps at most MaxOpen of them open.
type Manager struct {
	options Options
	now     func() time.Time

	mu            sync.Mutex
	entries       map[string]*entry
	initMu        map[string]*contextMutex
	deliveryLocks map[string]*deliveryLock
	sem           chan struct{}
	inspection    chan struct{}
	closed        bool

	evicted int64
	busy    int64
	opened  int64
}

type entry struct {
	db           *sql.DB
	refs         int
	lastUsed     time.Time
	writeLock    *contextMutex
	schemaChange chan struct{}
	openToken    bool
}

// Handle is a referenced site database. Callers must Release it.
type Handle struct {
	DB       *sql.DB
	SiteID   string
	WriteMu  *contextMutex
	manager  *Manager
	entry    *entry
	released bool
}

// LockSchemaChange serializes publication with management schema and access
// changes for this site. Holding a database lease keeps the lock stable.
func (m *Manager) LockSchemaChange(ctx context.Context, siteID string) (func(), error) {
	handle, err := m.Acquire(ctx, siteID)
	if err != nil {
		return nil, err
	}
	select {
	case handle.entry.schemaChange <- struct{}{}:
		return func() {
			<-handle.entry.schemaChange
			handle.Release()
		}, nil
	case <-ctx.Done():
		handle.Release()
		return nil, ctx.Err()
	}
}

// NewManager creates the manager.
func NewManager(options Options) (*Manager, error) {
	if strings.TrimSpace(options.DataDir) == "" {
		return nil, errors.New("sitedb: data dir is required")
	}
	if options.MaxOpen <= 0 {
		options.MaxOpen = 8
	}
	if options.IdleTimeout <= 0 {
		options.IdleTimeout = 5 * time.Minute
	}
	if options.BusyTimeout <= 0 {
		options.BusyTimeout = 5 * time.Second
	}
	if options.Synchronous == "" {
		options.Synchronous = "NORMAL"
	}
	if options.QuotaBytes <= 0 {
		options.QuotaBytes = 1 << 30
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	return &Manager{
		options:       options,
		now:           now,
		entries:       make(map[string]*entry),
		initMu:        make(map[string]*contextMutex),
		deliveryLocks: make(map[string]*deliveryLock),
		sem:           make(chan struct{}, options.MaxOpen),
		inspection:    make(chan struct{}, 1),
	}, nil
}

// SiteDBPath returns the data.sqlite path of a site.
func (m *Manager) SiteDBPath(siteID string) string {
	return filepath.Join(m.options.DataDir, "sites", siteID, "data.sqlite")
}

// InspectExisting reads an existing site DB without creating service tables,
// occupying a cached database slot, or updating the cached handle's LRU age.
func (m *Manager) InspectExisting(ctx context.Context, siteID string, inspect func(*sql.DB) error) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	if existing := m.entries[siteID]; existing != nil {
		existing.refs++
		m.mu.Unlock()
		defer func() {
			m.mu.Lock()
			existing.refs--
			m.mu.Unlock()
		}()
		return inspect(existing.db)
	}
	m.mu.Unlock()

	path := m.SiteDBPath(siteID)
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	select {
	case m.inspection <- struct{}{}:
		defer func() { <-m.inspection }()
	case <-ctx.Done():
		return ctx.Err()
	}
	db, err := sqlite.OpenSiteDBReadOnly(path)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	return inspect(db)
}

// SiteMediaDir returns the media directory of a site.
func (m *Manager) SiteMediaDir(siteID string) string {
	return filepath.Join(m.options.DataDir, "sites", siteID, "media")
}

func (m *Manager) siteInitLock(siteID string) *contextMutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	lock, ok := m.initMu[siteID]
	if !ok {
		lock = newContextMutex()
		m.initMu[siteID] = lock
	}
	return lock
}

// Acquire returns a referenced handle for a site database, initializing the file
// and service tables on first use.
func (m *Manager) Acquire(ctx context.Context, siteID string) (*Handle, error) {
	for attempt := 0; attempt < 2; attempt++ {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, ErrClosed
		}
		if existing, ok := m.entries[siteID]; ok {
			existing.refs++
			existing.lastUsed = m.now()
			m.mu.Unlock()
			return &Handle{DB: existing.db, SiteID: siteID, WriteMu: existing.writeLock, manager: m, entry: existing}, nil
		}
		m.mu.Unlock()

		// Reserve a slot (max open databases) before opening a new file.
		select {
		case m.sem <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
			if m.evictIdle() {
				continue
			}
			select {
			case m.sem <- struct{}{}:
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(50 * time.Millisecond):
				m.mu.Lock()
				m.busy++
				m.mu.Unlock()
				return nil, ErrBusy
			}
		}

		handle, err := m.openLocked(ctx, siteID)
		if err != nil {
			<-m.sem
			return nil, err
		}
		return handle, nil
	}
	return nil, ErrBusy
}

func (m *Manager) openLocked(ctx context.Context, siteID string) (*Handle, error) {
	initLock := m.siteInitLock(siteID)
	if err := initLock.LockContext(ctx); err != nil {
		return nil, err
	}
	defer initLock.Unlock()

	m.mu.Lock()
	if existing, ok := m.entries[siteID]; ok {
		existing.refs++
		existing.lastUsed = m.now()
		m.mu.Unlock()
		<-m.sem // This caller's reserved slot is unused.
		return &Handle{DB: existing.db, SiteID: siteID, WriteMu: existing.writeLock, manager: m, entry: existing}, nil
	}
	m.mu.Unlock()

	path := m.SiteDBPath(siteID)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("sitedb: create site directory: %w", err)
	}
	db, err := sqlite.OpenSiteDB(path, m.options.BusyTimeout, m.options.Synchronous, m.options.QuotaBytes)
	if err != nil {
		return nil, fmt.Errorf("sitedb: open: %w", err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxIdleTime(2 * time.Minute)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sitedb: ping: %w", err)
	}
	if err := ensureServiceTables(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	_ = os.Chmod(path, 0o600)

	entry := &entry{db: db, refs: 1, lastUsed: m.now(), openToken: true, writeLock: newContextMutex(), schemaChange: make(chan struct{}, 1)}
	m.mu.Lock()
	m.entries[siteID] = entry
	m.opened++
	m.mu.Unlock()
	return &Handle{DB: db, SiteID: siteID, WriteMu: entry.writeLock, manager: m, entry: entry}, nil
}

// Release drops one reference; the database may be closed when unused.
func (h *Handle) Release() {
	if h == nil || h.released {
		return
	}
	h.released = true
	m := h.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := h.entry
	if entry == nil {
		return
	}
	entry.refs--
	entry.lastUsed = m.now()
	if entry.refs < 0 {
		entry.refs = 0
	}
}

// EvictIdleForTest exposes eviction to tests that assert leases are returned.
// It evicts only an unreferenced database, so it cannot disturb a live handle.
func (m *Manager) EvictIdleForTest(siteID string) bool {
	m.mu.Lock()
	entry, ok := m.entries[siteID]
	referenced := ok && entry.refs > 0
	m.mu.Unlock()
	if !ok || referenced {
		return false
	}
	return m.evictIdle()
}

// evictIdle closes the least recently used unreferenced database.
func (m *Manager) evictIdle() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	var victimID string
	var victim *entry
	for siteID, candidate := range m.entries {
		if candidate.refs > 0 {
			continue
		}
		if victim == nil || candidate.lastUsed.Before(victim.lastUsed) {
			victimID, victim = siteID, candidate
		}
	}
	if victim == nil {
		return false
	}
	delete(m.entries, victimID)
	_ = victim.db.Close()
	m.evicted++
	if victim.openToken {
		<-m.sem
	}
	return true
}

// Sweep closes idle databases. It returns the number of closed handles.
func (m *Manager) Sweep() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	closed := 0
	cutoff := m.now().Add(-m.options.IdleTimeout)
	for siteID, candidate := range m.entries {
		if candidate.refs > 0 || candidate.lastUsed.After(cutoff) {
			continue
		}
		delete(m.entries, siteID)
		_ = candidate.db.Close()
		m.evicted++
		closed++
		if candidate.openToken {
			<-m.sem
		}
	}
	return closed
}

// Stats reports manager counters.
type Stats struct {
	Open    int   `json:"open"`
	MaxOpen int   `json:"max_open"`
	Evicted int64 `json:"evicted_total"`
	Busy    int64 `json:"busy_total"`
	Opened  int64 `json:"opened_total"`
}

// Stats returns current counters.
func (m *Manager) Stats() Stats {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Stats{Open: len(m.entries), MaxOpen: m.options.MaxOpen, Evicted: m.evicted, Busy: m.busy, Opened: m.opened}
}

// Close closes all databases.
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true
	for siteID, candidate := range m.entries {
		_ = candidate.db.Close()
		delete(m.entries, siteID)
		if candidate.openToken {
			<-m.sem
		}
	}
	return nil
}

// DataSize reports the on-disk size of the site database including WAL.
func (m *Manager) DataSize(siteID string) int64 {
	var total int64
	for _, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Stat(m.SiteDBPath(siteID) + suffix)
		if err == nil {
			total += info.Size()
		}
	}
	return total
}

// CheckQuota returns ErrQuotaExceeded when the site database grows beyond the
// configured quota (file + WAL, ADR-0016 §5).
func (m *Manager) CheckQuota(siteID string, extra int64) error {
	if m.options.QuotaBytes <= 0 {
		return nil
	}
	if m.DataSize(siteID)+extra > m.options.QuotaBytes {
		return ErrQuotaExceeded
	}
	return nil
}

// QuotaBytes returns the configured per-site quota.
func (m *Manager) QuotaBytes() int64 { return m.options.QuotaBytes }

// ensureServiceTables creates the platform-owned tables of a site database.
func ensureServiceTables(ctx context.Context, db *sql.DB) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS _schema (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			revision INTEGER NOT NULL,
			collections_json TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS _revision_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			revision INTEGER NOT NULL,
			applied_at TEXT NOT NULL,
			source TEXT NOT NULL,
			diff_json TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS _journal (
			id TEXT PRIMARY KEY,
			release_id TEXT NOT NULL,
			base_revision INTEGER NOT NULL,
			target_revision INTEGER NOT NULL,
			state TEXT NOT NULL,
			steps TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS _media (
			id TEXT PRIMARY KEY,
			mime TEXT NOT NULL,
			size INTEGER NOT NULL,
			sha256 TEXT NOT NULL,
			public INTEGER NOT NULL DEFAULT 0,
			ref_count INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL,
			published_at TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS _release_forms (
			deployment_id TEXT PRIMARY KEY,
			forms_json TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS _release_commerce (
			deployment_id TEXT PRIMARY KEY,
			commerce_json TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS _release_integrations (
			deployment_id TEXT PRIMARY KEY,
			integrations_json TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS _commerce_carts (
			id TEXT PRIMARY KEY,
			session_token_hash BLOB NOT NULL UNIQUE,
			currency TEXT NOT NULL,
			catalog_fingerprint TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			expires_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS _commerce_carts_expiry ON _commerce_carts (expires_at)`,
		`CREATE TABLE IF NOT EXISTS _commerce_cart_items (
			id TEXT PRIMARY KEY,
			cart_id TEXT NOT NULL REFERENCES _commerce_carts(id) ON DELETE CASCADE,
			product_id TEXT NOT NULL,
			quantity_units INTEGER NOT NULL CHECK (quantity_units > 0),
			quantity_scale INTEGER NOT NULL CHECK (quantity_scale >= 0 AND quantity_scale <= 6),
			UNIQUE (cart_id, product_id)
		)`,
		`CREATE TABLE IF NOT EXISTS _commerce_orders (
			id TEXT PRIMARY KEY,
			number TEXT NOT NULL UNIQUE,
			status TEXT NOT NULL CHECK (status IN ('new','processing','completed','cancelled')),
			customer_data TEXT,
			customer_redacted_at TEXT,
			total_minor INTEGER NOT NULL CHECK (total_minor >= 0),
			currency TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			version INTEGER NOT NULL DEFAULT 1
		)`,
		`CREATE INDEX IF NOT EXISTS _commerce_orders_created ON _commerce_orders (created_at, id)`,
		`CREATE INDEX IF NOT EXISTS _commerce_orders_status ON _commerce_orders (status, created_at)`,
		`CREATE TABLE IF NOT EXISTS _commerce_order_items (
			id TEXT PRIMARY KEY,
			order_id TEXT NOT NULL REFERENCES _commerce_orders(id) ON DELETE RESTRICT,
			product_id TEXT NOT NULL,
			product_snapshot TEXT NOT NULL,
			price_minor INTEGER NOT NULL CHECK (price_minor >= 0),
			quantity_units INTEGER NOT NULL CHECK (quantity_units > 0),
			quantity_scale INTEGER NOT NULL CHECK (quantity_scale >= 0 AND quantity_scale <= 6),
			total_minor INTEGER NOT NULL CHECK (total_minor >= 0)
		)`,
		`CREATE INDEX IF NOT EXISTS _commerce_order_items_order ON _commerce_order_items (order_id)`,
		`CREATE TABLE IF NOT EXISTS _commerce_checkout_requests (
			session_token_hash BLOB NOT NULL,
			key_hash BLOB NOT NULL,
			request_fingerprint TEXT NOT NULL,
			order_id TEXT NOT NULL REFERENCES _commerce_orders(id) ON DELETE RESTRICT,
			created_at TEXT NOT NULL,
			PRIMARY KEY (session_token_hash, key_hash)
		)`,
		`CREATE TABLE IF NOT EXISTS _forms (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			deployment_id TEXT NOT NULL DEFAULT '',
			forms_json TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS _form_idempotency (
			scope TEXT NOT NULL,
			key TEXT NOT NULL,
			request_hash TEXT NOT NULL,
			submission_id TEXT NOT NULL,
			created_at TEXT NOT NULL,
			PRIMARY KEY (scope, key)
		)`,
		`CREATE TABLE IF NOT EXISTS _outbox (
			id TEXT PRIMARY KEY,
			event_type TEXT NOT NULL,
			payload_json TEXT NOT NULL,
			status TEXT NOT NULL,
			attempts INTEGER NOT NULL DEFAULT 0,
			available_at TEXT NOT NULL,
			last_error TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS _outbox_pending ON _outbox (status, available_at)`,
		// Stage 012: one durable, self-contained delivery per event and target.
		// The event payload is intentionally stored in each row: the worker must
		// never re-read editable business records after commit (FR-339).
		`CREATE TABLE IF NOT EXISTS _integration_deliveries (
			id TEXT PRIMARY KEY,
			event_id TEXT NOT NULL,
			event_type TEXT NOT NULL,
			subject_id TEXT NOT NULL DEFAULT '',
			integration_id TEXT NOT NULL,
			integration_type TEXT NOT NULL,
			config_snapshot TEXT NOT NULL,
			config_fingerprint TEXT NOT NULL,
			payload TEXT NOT NULL,
			payload_sha256 TEXT NOT NULL,
			status TEXT NOT NULL CHECK (status IN ('pending','running','delivered','failed')),
			attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
			total_attempts INTEGER NOT NULL DEFAULT 0 CHECK (total_attempts >= 0),
			retry_round INTEGER NOT NULL DEFAULT 0 CHECK (retry_round >= 0),
			next_attempt_at TEXT,
			last_error TEXT NOT NULL DEFAULT '',
			lease_owner TEXT,
			lease_until TEXT,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			finished_at TEXT,
			UNIQUE (event_id, integration_id)
		)`,
		`CREATE INDEX IF NOT EXISTS _integration_deliveries_due ON _integration_deliveries (status, next_attempt_at)`,
		`CREATE INDEX IF NOT EXISTS _integration_deliveries_lease ON _integration_deliveries (status, lease_until)`,
		`CREATE INDEX IF NOT EXISTS _integration_deliveries_retention ON _integration_deliveries (status, finished_at)`,
		`CREATE INDEX IF NOT EXISTS _integration_deliveries_event ON _integration_deliveries (event_id)`,
		`CREATE INDEX IF NOT EXISTS _integration_deliveries_target ON _integration_deliveries (integration_id, created_at)`,
		`CREATE INDEX IF NOT EXISTS _integration_deliveries_subject ON _integration_deliveries (subject_id)`,
	}
	for _, statement := range statements {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("sitedb: ensure service tables: %w", err)
		}
	}
	empty, err := schemacontract.EmptySchema().Encode()
	if err != nil {
		return fmt.Errorf("sitedb: encode empty schema: %w", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO _schema (id, revision, collections_json, updated_at)
		 VALUES (1, 1, ?, ?) ON CONFLICT (id) DO NOTHING`,
		string(empty), formatTime(time.Now())); err != nil {
		return fmt.Errorf("sitedb: initialize schema revision: %w", err)
	}
	return nil
}

const timestampLayout = "2006-01-02T15:04:05.000Z"

func formatTime(t time.Time) string { return t.UTC().Format(timestampLayout) }

func parseTime(raw string) (time.Time, error) {
	parsed, err := time.Parse(timestampLayout, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("sitedb: parse timestamp %q: %w", raw, err)
	}
	return parsed.UTC(), nil
}

// ListSiteIDs returns the identifiers of site databases present on disk.
func (m *Manager) ListSiteIDs(ctx context.Context) ([]string, error) {
	root := filepath.Join(m.options.DataDir, "sites")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, entry.Name(), "data.sqlite")); err == nil {
			ids = append(ids, entry.Name())
		}
	}
	sort.Strings(ids)
	return ids, nil
}
