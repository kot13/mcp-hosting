package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"mcp-hosting/internal/platform/model"
)

const backupColumns = `id, kind, state, file_name, size_bytes, sha256, encrypted, external_state,
	site_id, created_at, COALESCE(verified_at,''), last_error`

// InsertBackup stores snapshot metadata.
func (s *Store) InsertBackup(ctx context.Context, record model.BackupRecord) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO backups (id, kind, state, file_name, size_bytes, sha256, encrypted, external_state,
		   site_id, created_at, verified_at, last_error)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		record.ID, record.Kind, record.State, record.FileName, record.SizeBytes, record.SHA256,
		boolToInt(record.Encrypted), record.ExternalState, record.SiteID,
		formatTime(record.CreatedAt), nullableBackupTime(record.VerifiedAt), record.LastError)
	if err != nil {
		return fmt.Errorf("storage: insert backup: %w", err)
	}
	return nil
}

// ListBackups returns recent installation snapshots. Site exports have their own lifecycle.
func (s *Store) ListBackups(ctx context.Context, limit int) ([]model.BackupRecord, error) {
	if limit <= 0 || limit > 1000 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+backupColumns+` FROM backups WHERE kind = 'installation' ORDER BY created_at DESC, rowid DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []model.BackupRecord
	for rows.Next() {
		record, err := scanBackup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, record)
	}
	return out, rows.Err()
}

// GetBackup returns one snapshot.
func (s *Store) GetBackup(ctx context.Context, id string) (model.BackupRecord, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+backupColumns+` FROM backups WHERE id = ?`, id)
	record, err := scanBackup(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.BackupRecord{}, model.ErrNotFound
	}
	return record, err
}

// MarkBackupVerified records a successful verification.
func (s *Store) MarkBackupVerified(ctx context.Context, id string, now time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE backups SET state = 'verified', verified_at = ?, last_error = '' WHERE id = ?`,
		formatTime(now), id)
	return err
}

// MarkBackupFailed records a failed verification.
func (s *Store) MarkBackupFailed(ctx context.Context, id, reason string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE backups SET state = 'failed', last_error = ? WHERE id = ?`, reason, id)
	return err
}

// DeleteBackup removes snapshot metadata.
func (s *Store) DeleteBackup(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM backups WHERE id = ?`, id)
	return err
}

func scanBackup(row rowScanner) (model.BackupRecord, error) {
	var record model.BackupRecord
	var encrypted int
	var createdAt, verifiedAt string
	if err := row.Scan(&record.ID, &record.Kind, &record.State, &record.FileName, &record.SizeBytes,
		&record.SHA256, &encrypted, &record.ExternalState, &record.SiteID, &createdAt, &verifiedAt,
		&record.LastError); err != nil {
		return model.BackupRecord{}, err
	}
	record.Encrypted = encrypted == 1
	record.CreatedAt, _ = parseTime(createdAt)
	if verifiedAt != "" {
		parsed, _ := parseTime(verifiedAt)
		record.VerifiedAt = &parsed
	}
	return record, nil
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func nullableBackupTime(value *time.Time) any {
	if value == nil {
		return nil
	}
	return formatTime(*value)
}
