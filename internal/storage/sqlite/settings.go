package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// GetSetting reads an installation-level setting. ErrNotFound means unset.
func (s *Store) GetSetting(ctx context.Context, key string) ([]byte, error) {
	var value []byte
	err := s.db.QueryRowContext(ctx, `SELECT value FROM platform_settings WHERE key = ?`, key).Scan(&value)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("storage: get setting: %w", err)
	}
	return value, nil
}

// EnsureSetting atomically stores value if key is absent and returns the stored
// value (existing or new). Used for the preview signing key so all instances
// share one key across restarts.
func (s *Store) EnsureSetting(ctx context.Context, key string, value []byte, now time.Time) ([]byte, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("storage: begin ensure setting: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO platform_settings (key, value, created_at, updated_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT (key) DO NOTHING`,
		key, value, formatTime(now), formatTime(now)); err != nil {
		return nil, fmt.Errorf("storage: insert setting: %w", err)
	}
	var stored []byte
	if err := tx.QueryRowContext(ctx, `SELECT value FROM platform_settings WHERE key = ?`, key).Scan(&stored); err != nil {
		return nil, fmt.Errorf("storage: read setting: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("storage: commit ensure setting: %w", err)
	}
	return stored, nil
}
