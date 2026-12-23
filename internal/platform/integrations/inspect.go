package integrations

import (
	"context"
	"database/sql"
	"time"
)

// inspectQueue skips databases created by prior versions without installing
// tables merely to discover an empty queue.
func (s *Service) inspectQueue(ctx context.Context, siteID string, inspect func(*sql.DB) error) error {
	return s.cfg.Manager.InspectExisting(ctx, siteID, func(db *sql.DB) error {
		var exists bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = '_integration_deliveries'
		)`).Scan(&exists)
		if err != nil || !exists {
			return err
		}
		return inspect(db)
	})
}

func (s *Service) inspectSite(ctx context.Context, siteID string, now time.Time) (due, retentionDue bool, err error) {
	err = s.inspectQueue(ctx, siteID, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT
			EXISTS (SELECT 1 FROM _integration_deliveries WHERE status = 'pending' AND next_attempt_at <= ?)
				OR EXISTS (SELECT 1 FROM _integration_deliveries WHERE status = 'running' AND lease_until <= ?),
			EXISTS (SELECT 1 FROM _integration_deliveries WHERE status = 'delivered' AND finished_at < ?)
				OR EXISTS (SELECT 1 FROM _integration_deliveries WHERE status = 'failed' AND finished_at < ?)`,
			eventTime(now), eventTime(now),
			eventTime(now.Add(-s.cfg.RetentionDelivered)), eventTime(now.Add(-s.cfg.RetentionFailed)),
		).Scan(&due, &retentionDue)
	})
	return due, retentionDue, err
}
