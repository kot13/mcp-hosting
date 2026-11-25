package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"mcp-hosting/internal/platform/model"
)

// FindIdempotency resolves a stored idempotency record. ErrNotFound means the key
// has not been used yet.
func (s *Store) FindIdempotency(ctx context.Context, principalID, operation, key string) (model.IdempotencyRecord, error) {
	return findIdempotency(ctx, s.db, principalID, operation, key)
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func findIdempotency(ctx context.Context, q queryer, principalID, operation, key string) (model.IdempotencyRecord, error) {
	row := q.QueryRowContext(ctx,
		`SELECT principal_id, operation, key, request_hash, status_code, resource_id, created_at
		 FROM idempotency_keys WHERE principal_id = ? AND operation = ? AND key = ?`,
		principalID, operation, key)

	var record model.IdempotencyRecord
	var createdAt string
	if err := row.Scan(&record.PrincipalID, &record.Operation, &record.Key, &record.RequestHash,
		&record.StatusCode, &record.ResourceID, &createdAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.IdempotencyRecord{}, ErrNotFound
		}
		return model.IdempotencyRecord{}, fmt.Errorf("storage: find idempotency record: %w", err)
	}
	t, err := parseTime(createdAt)
	if err != nil {
		return model.IdempotencyRecord{}, err
	}
	record.CreatedAt = t
	return record, nil
}

func insertIdempotency(ctx context.Context, tx *sql.Tx, record model.IdempotencyRecord) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO idempotency_keys
		   (principal_id, operation, key, request_hash, status_code, resource_id, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		record.PrincipalID, record.Operation, record.Key, record.RequestHash,
		record.StatusCode, record.ResourceID, formatTime(record.CreatedAt))
	if err != nil {
		if isUniqueViolation(err) {
			// A concurrent request with the same key won the race. The caller
			// re-reads the record and replays or rejects the request.
			return ErrConflict
		}
		return fmt.Errorf("storage: insert idempotency record: %w", err)
	}
	return nil
}
