package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"mcp-hosting/internal/platform/model"
)

// InsertAudit appends an audit event outside a domain transaction (used for
// denials and operator actions).
func (s *Store) InsertAudit(ctx context.Context, e model.AuditEvent) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: begin audit: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := insertAudit(ctx, tx, e); err != nil {
		return err
	}
	return tx.Commit()
}

func insertAudit(ctx context.Context, tx *sql.Tx, e model.AuditEvent) error {
	if e.OccurredAt.IsZero() {
		return errors.New("storage: audit event without timestamp")
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO audit_events
		   (occurred_at, actor_principal_id, actor_account_id, site_id, action, result, request_id, note)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		formatTime(e.OccurredAt), nullableString(e.ActorPrincipalID), nullableString(e.ActorAccountID),
		nullableString(e.SiteID), e.Action, e.Result, e.RequestID, nullableString(e.Note))
	if err != nil {
		return fmt.Errorf("storage: insert audit event: %w", err)
	}
	return nil
}

// ListAudit returns audit events, newest first. Empty filters match everything.
// It exists for operator diagnostics and tests; no HTTP endpoint exposes audit
// data in stage 001.
func (s *Store) ListAudit(ctx context.Context, siteID string, limit int) ([]model.AuditEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	query := `SELECT occurred_at, COALESCE(actor_principal_id, ''), COALESCE(actor_account_id, ''),
	                 COALESCE(site_id, ''), action, result, request_id, COALESCE(note, '')
	          FROM audit_events`
	args := []any{}
	if siteID != "" {
		query += ` WHERE site_id = ?`
		args = append(args, siteID)
	}
	query += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: list audit: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]model.AuditEvent, 0)
	for rows.Next() {
		var e model.AuditEvent
		var occurredAt string
		if err := rows.Scan(&occurredAt, &e.ActorPrincipalID, &e.ActorAccountID, &e.SiteID,
			&e.Action, &e.Result, &e.RequestID, &e.Note); err != nil {
			return nil, fmt.Errorf("storage: scan audit event: %w", err)
		}
		t, err := parseTime(occurredAt)
		if err != nil {
			return nil, err
		}
		e.OccurredAt = t
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate audit: %w", err)
	}
	return out, nil
}

// ListAuditEvents returns recent audit events for a site (or the installation
// when siteID is empty). Notes are not returned to avoid leaking content.
func (s *Store) ListAuditEvents(ctx context.Context, siteID string, limit int) ([]model.AuditEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	query := `SELECT occurred_at, COALESCE(actor_principal_id,''), COALESCE(actor_account_id,''),
	                 COALESCE(site_id,''), action, result, COALESCE(request_id,'')
	          FROM audit_events`
	args := []any{}
	if siteID != "" {
		query += ` WHERE site_id = ?`
		args = append(args, siteID)
	}
	query += ` ORDER BY occurred_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: list audit: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []model.AuditEvent
	for rows.Next() {
		var event model.AuditEvent
		var occurred string
		if err := rows.Scan(&occurred, &event.ActorPrincipalID, &event.ActorAccountID,
			&event.SiteID, &event.Action, &event.Result, &event.RequestID); err != nil {
			return nil, err
		}
		event.OccurredAt, _ = parseTime(occurred)
		out = append(out, event)
	}
	return out, rows.Err()
}

// CountSites returns the number of sites in the installation.
func (s *Store) CountSites(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sites`).Scan(&count)
	return count, err
}
