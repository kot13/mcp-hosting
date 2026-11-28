package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// A site has exactly one public domain. Two pieces of state enforce it:
//
//   - at most one domain per site is "active" — the custom domain that serves;
//   - the serving index (`site_domain_routes`) names the host a site answers
//     on, so the slug host can be retired atomically with the activation.
//
// The index is not derivable from the domains table alone: a retired slug host
// and an active custom domain look identical there.

// SetDomainServing records (serving=true) or retires (serving=false) the host a
// site answers on. Retiring removes the row only if it still describes the same
// host, so a concurrent activation is never lost.
func (s *Store) SetDomainServing(ctx context.Context, siteID, hostname string, serving bool, now time.Time) error {
	if serving {
		if _, err := s.db.ExecContext(ctx,
			`INSERT INTO site_domain_routes (site_id, hostname, created_at, updated_at)
			 VALUES (?, ?, ?, ?)
			 ON CONFLICT(site_id) DO UPDATE SET hostname = excluded.hostname, updated_at = excluded.updated_at`,
			siteID, hostname, formatTime(now), formatTime(now)); err != nil {
			return fmt.Errorf("storage: set serving host: %w", err)
		}
		return nil
	}
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM site_domain_routes WHERE site_id = ? AND hostname = ?`,
		siteID, hostname); err != nil {
		return fmt.Errorf("storage: retire serving host: %w", err)
	}
	return nil
}

// ServingHost returns the host a site answers on (empty for the slug host).
func (s *Store) ServingHost(ctx context.Context, siteID string) string {
	var hostname sql.NullString
	if err := s.db.QueryRowContext(ctx,
		`SELECT hostname FROM site_domain_routes WHERE site_id = ?`, siteID).Scan(&hostname); err != nil {
		return ""
	}
	return hostname.String
}
