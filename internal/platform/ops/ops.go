// Package ops exposes bounded operational read models: installation usage and
// sanitized audit events (stage 006D, A006-09). It never returns credentials,
// request bodies or other tenants' data.
package ops

import (
	"context"
	"time"

	"mcp-hosting/internal/platform/analytics"
	"mcp-hosting/internal/platform/backup"
	"mcp-hosting/internal/platform/model"
	"mcp-hosting/internal/platform/sitedb"
)

// Store is the platform persistence port.
type Store interface {
	ListSites(ctx context.Context, accountID string, all bool) ([]model.Site, error)
	CountSites(ctx context.Context) (int, error)
	ListAuditEvents(ctx context.Context, siteID string, limit int) ([]model.AuditEvent, error)
}

// Usage is the operator-facing health snapshot.
type Usage struct {
	DataDir           string   `json:"data_dir"`
	Sites             int      `json:"sites"`
	OpenSiteDatabases int      `json:"open_site_databases"`
	StorageBytes      int64    `json:"storage_bytes"`
	BackupID          string   `json:"backup_id,omitempty"`
	BackupState       string   `json:"backup_state"`
	BackupExternal    string   `json:"backup_external_state"`
	BackupAgeSeconds  int64    `json:"backup_age_seconds"`
	AnalyticsDropped  uint64   `json:"analytics_dropped_events"`
	Degraded          []string `json:"degraded,omitempty"`
}

// LogEntry is a sanitized audit event.
type LogEntry struct {
	OccurredAt time.Time `json:"occurred_at"`
	Action     string    `json:"action"`
	Result     string    `json:"result"`
	RequestID  string    `json:"request_id,omitempty"`
}

// Service implements the read models.
type Service struct {
	store     Store
	backup    *backup.Service
	analytics *analytics.Service
	sites     *sitedb.Manager
	dataDir   string
	now       func() time.Time
}

// New creates the service.
func New(store Store, backups *backup.Service, analyticsService *analytics.Service, sites *sitedb.Manager, dataDir string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{store: store, backup: backups, analytics: analyticsService, sites: sites, dataDir: dataDir, now: now}
}

// Usage builds the installation snapshot.
func (s *Service) Usage(ctx context.Context) Usage {
	usage := Usage{DataDir: s.dataDir}
	if s.sites != nil {
		usage.OpenSiteDatabases = s.sites.Stats().Open
	}
	if count, err := s.store.CountSites(ctx); err == nil {
		usage.Sites = count
	}
	if sites, err := s.store.ListSites(ctx, "", true); err == nil && s.sites != nil {
		for _, site := range sites {
			usage.StorageBytes += s.sites.DataSize(site.ID)
		}
	}
	if s.backup != nil {
		if records, err := s.backup.List(ctx, 1); err == nil && len(records) > 0 {
			latest := records[0]
			usage.BackupID = latest.ID
			usage.BackupState = latest.State
			usage.BackupExternal = latest.ExternalState
			age := int64(s.now().Sub(latest.CreatedAt).Seconds())
			if age < 0 {
				age = 0
			}
			usage.BackupAgeSeconds = age
		}
	}
	if usage.BackupState == "" {
		usage.BackupState = "none"
	}
	if usage.BackupExternal == "" {
		usage.BackupExternal = "none"
	}
	if usage.BackupState == "none" || usage.BackupState == "failed" {
		usage.Degraded = append(usage.Degraded, "backup_missing_or_failed")
	}
	if usage.BackupExternal != "verified" {
		usage.Degraded = append(usage.Degraded, "external_backup_not_verified")
	}
	if s.analytics != nil {
		if report, err := s.analytics.Report(ctx, "", 1); err == nil {
			usage.AnalyticsDropped = report.Dropped
		}
	}
	return usage
}

// Logs returns audit events for a site (or the installation when siteID is empty).
func (s *Service) Logs(ctx context.Context, siteID string, limit int) ([]LogEntry, error) {
	events, err := s.store.ListAuditEvents(ctx, siteID, limit)
	if err != nil {
		return nil, err
	}
	entries := make([]LogEntry, 0, len(events))
	for _, event := range events {
		entries = append(entries, LogEntry{
			OccurredAt: event.OccurredAt, Action: event.Action, Result: event.Result, RequestID: event.RequestID,
		})
	}
	return entries, nil
}
