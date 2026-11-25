// Package analytics implements first-party, server-side navigation and form
// submission counters in a separate SQLite database (stage 006D). Aggregates are
// written in batches; a slow or failed analytics store never blocks HTTP.
package analytics

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

// Report is the bounded analytics view of one site.
type Report struct {
	SiteID            string          `json:"site_id"`
	Days              int             `json:"days"`
	From              string          `json:"from"`
	To                string          `json:"to"`
	Pageviews         int64           `json:"pageviews"`
	Submissions       int64           `json:"submissions"`
	ConversionRatio   float64         `json:"conversion_ratio"`
	TopPaths          []PathCount     `json:"top_paths"`
	Referrers         []ReferrerCount `json:"referrers"`
	SubmissionsByForm []FormCount     `json:"submissions_by_form"`
	Dropped           uint64          `json:"dropped_events"`
	Enabled           bool            `json:"enabled"`
}

// PathCount is one aggregated page path.
type PathCount struct {
	Path  string `json:"path"`
	Views int64  `json:"views"`
}

// ReferrerCount is one aggregated referrer domain.
type ReferrerCount struct {
	Referrer string `json:"referrer"`
	Views    int64  `json:"views"`
}

// FormCount is submissions per form.
type FormCount struct {
	Form  string `json:"form"`
	Count int64  `json:"count"`
}

type navigationEvent struct {
	siteID   string
	day      string
	path     string
	referrer string
}

type submissionEvent struct {
	siteID string
	day    string
	form   string
}

// Service owns the analytics database and the batching worker.
type Service struct {
	db      *sql.DB
	now     func() time.Time
	events  chan any
	done    chan struct{}
	dropped atomic.Uint64

	mu      sync.RWMutex
	enabled map[string]bool
	closed  bool
	wg      sync.WaitGroup
}

// Open creates the analytics store and starts the batching worker.
func Open(dataDir string, now func() time.Time) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, "analytics.sqlite")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(3000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS navigation (
		site_id TEXT NOT NULL, day TEXT NOT NULL, path TEXT NOT NULL, referrer TEXT NOT NULL,
		views INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (site_id, day, path, referrer))`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("analytics: create navigation: %w", err)
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS submissions (
		site_id TEXT NOT NULL, day TEXT NOT NULL, form TEXT NOT NULL,
		total INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (site_id, day, form))`); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS settings (
		site_id TEXT PRIMARY KEY, enabled INTEGER NOT NULL DEFAULT 1)`); err != nil {
		_ = db.Close()
		return nil, err
	}
	service := &Service{
		db: db, now: now, events: make(chan any, 2048), done: make(chan struct{}),
		enabled: make(map[string]bool),
	}
	service.prune(now().UTC())
	service.wg.Add(1)
	go service.run()
	return service, nil
}

// RetentionDays bounds how long aggregates are kept.
const RetentionDays = 400

// prune removes aggregates older than the retention window.
func (s *Service) prune(now time.Time) {
	cutoff := now.AddDate(0, 0, -RetentionDays).Format("2006-01-02")
	_, _ = s.db.Exec(`DELETE FROM navigation WHERE day < ?`, cutoff)
	_, _ = s.db.Exec(`DELETE FROM submissions WHERE day < ?`, cutoff)
}

// Close flushes pending events and closes the database.
func (s *Service) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.events)
	s.mu.Unlock()
	s.wg.Wait()
	return s.db.Close()
}

// RecordNavigation counts one HTML navigation. It never blocks: when the queue
// is full the event is dropped and counted.
func (s *Service) RecordNavigation(siteID, rawPath, referrer string) {
	if !s.isEnabled(siteID) {
		return
	}
	path := NormalizePath(rawPath)
	if path == "" {
		return
	}
	event := navigationEvent{
		siteID: siteID, day: s.now().UTC().Format("2006-01-02"),
		path: path, referrer: NormalizeReferrer(referrer),
	}
	s.enqueue(event)
}

// RecordSubmission counts an accepted form submission.
func (s *Service) RecordSubmission(siteID, form string) {
	if !s.isEnabled(siteID) {
		return
	}
	s.enqueue(submissionEvent{siteID: siteID, day: s.now().UTC().Format("2006-01-02"), form: form})
}

func (s *Service) enqueue(event any) {
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return
	}
	select {
	case s.events <- event:
	default:
		s.dropped.Add(1)
	}
}

func (s *Service) run() {
	defer s.wg.Done()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	batch := make([]any, 0, 200)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		_ = s.writeBatch(context.Background(), batch)
		batch = batch[:0]
	}
	for {
		select {
		case event, ok := <-s.events:
			if !ok {
				flush()
				return
			}
			batch = append(batch, event)
			if len(batch) >= cap(batch) {
				flush()
			}
		case <-ticker.C:
			flush()
			s.prune(s.now().UTC())
		}
	}
}

func (s *Service) writeBatch(ctx context.Context, batch []any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, raw := range batch {
		switch event := raw.(type) {
		case navigationEvent:
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO navigation (site_id, day, path, referrer, views) VALUES (?, ?, ?, ?, 1)
				 ON CONFLICT(site_id, day, path, referrer) DO UPDATE SET views = views + 1`,
				event.siteID, event.day, event.path, event.referrer); err != nil {
				return err
			}
		case submissionEvent:
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO submissions (site_id, day, form, total) VALUES (?, ?, ?, 1)
				 ON CONFLICT(site_id, day, form) DO UPDATE SET total = total + 1`,
				event.siteID, event.day, event.form); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// Flush writes queued events synchronously (used by tests and shutdown).
func (s *Service) Flush(ctx context.Context) error {
	for {
		batch := make([]any, 0, 200)
		for len(batch) < cap(batch) {
			select {
			case event, ok := <-s.events:
				if !ok {
					return s.writeBatch(ctx, batch)
				}
				batch = append(batch, event)
			default:
				return s.writeBatch(ctx, batch)
			}
		}
		if err := s.writeBatch(ctx, batch); err != nil {
			return err
		}
	}
}

// Report returns aggregates for the last days (UTC).
func (s *Service) Report(ctx context.Context, siteID string, days int) (Report, error) {
	if days <= 0 || days > 90 {
		days = 7
	}
	now := s.now().UTC()
	from := now.AddDate(0, 0, -(days - 1)).Format("2006-01-02")
	to := now.Format("2006-01-02")
	report := Report{
		SiteID: siteID, Days: days, From: from, To: to,
		Enabled: s.isEnabled(siteID), Dropped: s.dropped.Load(),
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT path, SUM(views) FROM navigation WHERE site_id = ? AND day >= ? AND day <= ?
		 GROUP BY path ORDER BY SUM(views) DESC, path LIMIT 10`, siteID, from, to)
	if err != nil {
		return Report{}, err
	}
	for rows.Next() {
		var item PathCount
		if err := rows.Scan(&item.Path, &item.Views); err != nil {
			_ = rows.Close()
			return Report{}, err
		}
		report.TopPaths = append(report.TopPaths, item)
		report.Pageviews += item.Views
	}
	_ = rows.Close()
	referrers, err := s.db.QueryContext(ctx,
		`SELECT referrer, SUM(views) FROM navigation WHERE site_id = ? AND day >= ? AND day <= ?
		 GROUP BY referrer ORDER BY SUM(views) DESC, referrer LIMIT 10`, siteID, from, to)
	if err != nil {
		return Report{}, err
	}
	for referrers.Next() {
		var item ReferrerCount
		if err := referrers.Scan(&item.Referrer, &item.Views); err != nil {
			_ = referrers.Close()
			return Report{}, err
		}
		report.Referrers = append(report.Referrers, item)
	}
	_ = referrers.Close()
	forms, err := s.db.QueryContext(ctx,
		`SELECT form, SUM(total) FROM submissions WHERE site_id = ? AND day >= ? AND day <= ?
		 GROUP BY form ORDER BY SUM(total) DESC, form`, siteID, from, to)
	if err != nil {
		return Report{}, err
	}
	for forms.Next() {
		var item FormCount
		if err := forms.Scan(&item.Form, &item.Count); err != nil {
			_ = forms.Close()
			return Report{}, err
		}
		report.SubmissionsByForm = append(report.SubmissionsByForm, item)
		report.Submissions += item.Count
	}
	_ = forms.Close()
	if report.Pageviews > 0 {
		report.ConversionRatio = float64(report.Submissions) / float64(report.Pageviews)
	}
	if report.TopPaths == nil {
		report.TopPaths = []PathCount{}
	}
	if report.Referrers == nil {
		report.Referrers = []ReferrerCount{}
	}
	if report.SubmissionsByForm == nil {
		report.SubmissionsByForm = []FormCount{}
	}
	return report, nil
}

// SetEnabled turns collection on or off for a site. Disabling stops collection;
// existing aggregates remain until retention cleanup.
func (s *Service) SetEnabled(ctx context.Context, siteID string, enabled bool) error {
	value := 0
	if enabled {
		value = 1
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (site_id, enabled) VALUES (?, ?)
		 ON CONFLICT(site_id) DO UPDATE SET enabled = excluded.enabled`, siteID, value); err != nil {
		return err
	}
	s.mu.Lock()
	s.enabled[siteID] = enabled
	s.mu.Unlock()
	return nil
}

func (s *Service) isEnabled(siteID string) bool {
	s.mu.RLock()
	value, known := s.enabled[siteID]
	s.mu.RUnlock()
	if known {
		return value
	}
	var stored int
	err := s.db.QueryRow(`SELECT enabled FROM settings WHERE site_id = ?`, siteID).Scan(&stored)
	enabled := err != nil || stored == 1
	s.mu.Lock()
	s.enabled[siteID] = enabled
	s.mu.Unlock()
	return enabled
}

// NormalizePath keeps only a bounded, non-sensitive path segment set.
func NormalizePath(raw string) string {
	path := strings.TrimSpace(raw)
	if path == "" {
		return ""
	}
	if index := strings.IndexAny(path, "?#"); index >= 0 {
		path = path[:index]
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if len(path) > 200 {
		path = path[:200]
		for len(path) > 0 && !utf8.ValidString(path) {
			path = path[:len(path)-1]
		}
	}
	return path
}

// NormalizeReferrer keeps only the domain part, never the full URL.
func NormalizeReferrer(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "direct"
	}
	if index := strings.Index(trimmed, "://"); index >= 0 {
		trimmed = trimmed[index+3:]
	}
	if index := strings.IndexAny(trimmed, "/?#"); index >= 0 {
		trimmed = trimmed[:index]
	}
	if strings.ContainsAny(trimmed, " \t\r\n") || trimmed == "" || len(trimmed) > 100 {
		return "other"
	}
	for _, char := range trimmed {
		if char > 0x7f {
			return "other"
		}
	}
	lowered := strings.ToLower(trimmed)
	if len(lowered) > 100 {
		return "other"
	}
	return lowered
}
