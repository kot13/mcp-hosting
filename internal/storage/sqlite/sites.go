package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"mcp-hosting/internal/platform/model"
)

// CreateSite inserts a site, its audit event and (optionally) the idempotency
// record in one transaction. When the idempotency key already exists, nothing is
// written and the existing record is returned for replay.
func (s *Store) CreateSite(ctx context.Context, site model.Site, audit model.AuditEvent, idem *model.IdempotencyRecord) (*model.IdempotencyRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("storage: begin create site: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if idem != nil {
		record, err := findIdempotency(ctx, tx, idem.PrincipalID, idem.Operation, idem.Key)
		switch {
		case err == nil:
			return &record, nil
		case !errors.Is(err, ErrNotFound):
			return nil, err
		}
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO sites (id, account_id, slug, name, status, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		site.ID, site.AccountID, site.Slug, site.Name, site.Status,
		formatTime(site.CreatedAt), formatTime(site.UpdatedAt))
	if err != nil {
		if isUniqueViolation(err) {
			return nil, fmt.Errorf("%w: site slug %q", ErrUniqueViolation, site.Slug)
		}
		return nil, fmt.Errorf("storage: insert site: %w", err)
	}
	if err := insertAudit(ctx, tx, audit); err != nil {
		return nil, err
	}
	if idem != nil {
		if err := insertIdempotency(ctx, tx, *idem); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("storage: commit create site: %w", err)
	}
	return nil, nil
}

// UpdateSite applies only the provided fields (COALESCE keeps the others), plus
// audit and idempotency record, in one transaction. Concurrent edits of
// different fields therefore never overwrite each other. It returns the stored
// site after the update.
func (s *Store) UpdateSite(ctx context.Context, siteID string, patch model.SitePatch, audit model.AuditEvent, idem *model.IdempotencyRecord) (*model.IdempotencyRecord, model.Site, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, model.Site{}, fmt.Errorf("storage: begin update site: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if idem != nil {
		record, err := findIdempotency(ctx, tx, idem.PrincipalID, idem.Operation, idem.Key)
		switch {
		case err == nil:
			return &record, model.Site{}, nil
		case !errors.Is(err, ErrNotFound):
			return nil, model.Site{}, err
		}
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE sites SET name = COALESCE(?, name), slug = COALESCE(?, slug), updated_at = ? WHERE id = ?`,
		patch.Name, patch.Slug, formatTime(patch.UpdatedAt), siteID)
	if err != nil {
		if isUniqueViolation(err) {
			slug := ""
			if patch.Slug != nil {
				slug = *patch.Slug
			}
			return nil, model.Site{}, fmt.Errorf("%w: site slug %q", ErrUniqueViolation, slug)
		}
		return nil, model.Site{}, fmt.Errorf("storage: update site: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, model.Site{}, fmt.Errorf("storage: update site rows: %w", err)
	}
	if affected == 0 {
		return nil, model.Site{}, ErrNotFound
	}
	updated, err := scanSite(tx.QueryRowContext(ctx,
		`SELECT id, account_id, slug, name, status, COALESCE(active_deployment_id, ''), COALESCE(previous_deployment_id, ''), created_at, updated_at FROM sites WHERE id = ?`, siteID))
	if err != nil {
		return nil, model.Site{}, err
	}
	if err := insertAudit(ctx, tx, audit); err != nil {
		return nil, model.Site{}, err
	}
	if idem != nil {
		if err := insertIdempotency(ctx, tx, *idem); err != nil {
			return nil, model.Site{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, model.Site{}, fmt.Errorf("storage: commit update site: %w", err)
	}
	return nil, updated, nil
}

// GetSite returns one site by opaque ID.
func (s *Store) GetSite(ctx context.Context, id string) (model.Site, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, account_id, slug, name, status, COALESCE(active_deployment_id, ''), COALESCE(previous_deployment_id, ''), created_at, updated_at FROM sites WHERE id = ?`, id)
	return scanSite(row)
}

// SiteBySlug returns one site by slug (slugs are unique installation-wide).
func (s *Store) SiteBySlug(ctx context.Context, slug string) (model.Site, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, account_id, slug, name, status, COALESCE(active_deployment_id, ''), COALESCE(previous_deployment_id, ''), created_at, updated_at FROM sites WHERE slug = ?`, slug)
	return scanSite(row)
}

// ListSites returns sites of one account, or all sites when all is true
// (operator/admin view).
func (s *Store) ListSites(ctx context.Context, accountID string, all bool) ([]model.Site, error) {
	query := `SELECT id, account_id, slug, name, status, COALESCE(active_deployment_id, ''), COALESCE(previous_deployment_id, ''), created_at, updated_at FROM sites`
	args := []any{}
	if !all {
		query += ` WHERE account_id = ?`
		args = append(args, accountID)
	}
	query += ` ORDER BY created_at ASC, id ASC`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: list sites: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]model.Site, 0)
	for rows.Next() {
		site, err := scanSite(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, site)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate sites: %w", err)
	}
	return out, nil
}

// ListSiteIDsAfter returns a bounded page in primary-key order for background reconciliation.
func (s *Store) ListSiteIDsAfter(ctx context.Context, after string, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM sites WHERE id > ? ORDER BY id LIMIT ?`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list site ids: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var siteIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		siteIDs = append(siteIDs, id)
	}
	return siteIDs, rows.Err()
}

func scanSite(row rowScanner) (model.Site, error) {
	var site model.Site
	var createdAt, updatedAt string
	if err := row.Scan(&site.ID, &site.AccountID, &site.Slug, &site.Name, &site.Status,
		&site.ActiveDeploymentID, &site.PreviousDeploymentID, &createdAt, &updatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Site{}, ErrNotFound
		}
		return model.Site{}, fmt.Errorf("storage: scan site: %w", err)
	}
	var err error
	if site.CreatedAt, err = parseTime(createdAt); err != nil {
		return model.Site{}, err
	}
	if site.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return model.Site{}, err
	}
	return site, nil
}

// PatchSiteReleasePointers is reserved for recovery: it repairs release
// pointers without changing audit or deployment rows.
func (s *Store) PatchSiteReleasePointers(ctx context.Context, siteID, activeID, previousID string, now time.Time) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE sites SET active_deployment_id = ?, previous_deployment_id = ?, updated_at = ? WHERE id = ?`,
		nullableString(activeID), nullableString(previousID), formatTime(now), siteID)
	if err != nil {
		return fmt.Errorf("storage: patch site release pointers: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("storage: patch site release pointers rows: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}
