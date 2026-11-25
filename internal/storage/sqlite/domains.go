package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"mcp-hosting/internal/platform/domain"
	"mcp-hosting/internal/platform/model"
)

const domainColumns = `id, site_id, hostname, status, challenge, target, is_primary, revision,
	auto_verified, last_error, COALESCE(verified_at,''), created_at, updated_at`

// InsertDomain stores a new domain.
func (s *Store) InsertDomain(ctx context.Context, record domain.DomainRecord) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO domains (id, site_id, hostname, status, challenge, target, is_primary, revision,
		   auto_verified, last_error, verified_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, 0, 1, 0, '', NULL, ?, ?)`,
		record.ID, record.SiteID, record.Hostname, record.Status, record.Challenge, record.Target,
		formatTime(record.CreatedAt), formatTime(record.CreatedAt))
	if err != nil {
		if isUniqueViolation(err) {
			return model.ErrUniqueViolation
		}
		return fmt.Errorf("storage: insert domain: %w", err)
	}
	return nil
}

// DomainByHostname loads one domain.
func (s *Store) DomainByHostname(ctx context.Context, hostname string) (domain.DomainRecord, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+domainColumns+` FROM domains WHERE hostname = ?`, hostname)
	return scanDomain(row)
}

// ListDomainsBySite lists domains of a site.
func (s *Store) ListDomainsBySite(ctx context.Context, siteID string) ([]domain.DomainRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+domainColumns+` FROM domains WHERE site_id = ? ORDER BY created_at`, siteID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []domain.DomainRecord
	for rows.Next() {
		record, err := scanDomain(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, record)
	}
	return out, rows.Err()
}

// UpdateDomainStatus performs a compare-and-swap on the status.
func (s *Store) UpdateDomainStatus(ctx context.Context, id, from, to, lastError string, verified bool, now time.Time) (bool, error) {
	verifiedAt := sql.NullString{}
	if verified {
		verifiedAt = sql.NullString{String: formatTime(now), Valid: true}
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE domains SET status = ?, last_error = ?, revision = revision + 1,
		   verified_at = COALESCE(?, verified_at), updated_at = ?
		 WHERE id = ? AND status = ?`,
		to, lastError, verifiedAt, formatTime(now), id, from)
	if err != nil {
		return false, fmt.Errorf("storage: update domain: %w", err)
	}
	affected, _ := result.RowsAffected()
	return affected == 1, nil
}

// DeleteDomain removes a domain.
func (s *Store) DeleteDomain(ctx context.Context, id string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM domains WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return model.ErrNotFound
	}
	return nil
}

// SetPrimaryDomain atomically moves the primary flag inside one site.
func (s *Store) SetPrimaryDomain(ctx context.Context, siteID, domainID string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`UPDATE domains SET is_primary = 0, updated_at = ? WHERE site_id = ? AND is_primary = 1`,
		formatTime(now), siteID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE domains SET is_primary = 1, updated_at = ? WHERE id = ? AND site_id = ?`,
		formatTime(now), domainID, siteID)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return model.ErrNotFound
	}
	return tx.Commit()
}

// CountDomainsBySite returns the number of domains of a site.
func (s *Store) CountDomainsBySite(ctx context.Context, siteID string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM domains WHERE site_id = ?`, siteID).Scan(&count)
	return count, err
}

type domainScanner interface{ Scan(dest ...any) error }

func scanDomain(row domainScanner) (domain.DomainRecord, error) {
	var record domain.DomainRecord
	var primary int
	var verifiedAt, createdAt, updatedAt string
	if err := row.Scan(&record.ID, &record.SiteID, &record.Hostname, &record.Status, &record.Challenge,
		&record.Target, &primary, &record.Revision, &record.AutoVerified, &record.LastError, &verifiedAt,
		&createdAt, &updatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.DomainRecord{}, model.ErrNotFound
		}
		return domain.DomainRecord{}, err
	}
	record.IsPrimary = primary == 1
	record.CreatedAt, _ = parseTime(createdAt)
	record.UpdatedAt, _ = parseTime(updatedAt)
	if verifiedAt != "" {
		parsed, _ := parseTime(verifiedAt)
		record.VerifiedAt = &parsed
	}
	return record, nil
}
