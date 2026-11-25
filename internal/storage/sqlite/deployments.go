package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"mcp-hosting/internal/platform/model"
)

const deploymentColumns = `id, site_id, state, requested_size_bytes, requested_sha256,
	COALESCE(uploaded_size_bytes, 0), COALESCE(uploaded_sha256, ''), COALESCE(manifest_name, ''),
	COALESCE(bundle_path, ''), COALESCE(public_path, ''), COALESCE(files_checksum, ''),
	COALESCE(file_count, 0), COALESCE(total_bytes, 0), COALESCE(error_code, ''),
	COALESCE(error_message, ''), COALESCE(validation_report, ''), COALESCE(manifest_json, ''), COALESCE(created_by, ''),
	created_at, updated_at, COALESCE(validated_at, ''), COALESCE(published_at, ''),
	COALESCE(expires_at, ''), upload_token_hash, COALESCE(upload_token_prefix, ''),
	COALESCE(upload_expires_at, ''), upload_max_bytes, COALESCE(rollback_of, ''), COALESCE(last_step, '')`

// CreateDeployment inserts a pending_upload deployment, its audit event and the
// optional idempotency record atomically.
func (s *Store) CreateDeployment(ctx context.Context, dep model.Deployment, audit model.AuditEvent, idem *model.IdempotencyRecord) (*model.IdempotencyRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("storage: begin create deployment: %w", err)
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
		`INSERT INTO deployments (id, site_id, state, requested_size_bytes, requested_sha256,
		    upload_token_hash, upload_token_prefix, upload_expires_at, upload_max_bytes,
		    created_by, created_at, updated_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		dep.ID, dep.SiteID, model.DeploymentStatePendingUpload, dep.RequestedSizeBytes, dep.RequestedSHA256,
		dep.UploadTokenHash, dep.UploadTokenPrefix, timePtr(dep.UploadExpiresAt), dep.UploadMaxBytes,
		nullableString(dep.CreatedBy), formatTime(dep.CreatedAt), formatTime(dep.UpdatedAt), timePtr(dep.ExpiresAt))
	if err != nil {
		return nil, fmt.Errorf("storage: insert deployment: %w", err)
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
		return nil, fmt.Errorf("storage: commit create deployment: %w", err)
	}
	return nil, nil
}

// GetDeployment returns one deployment of a site.
func (s *Store) GetDeployment(ctx context.Context, siteID, deploymentID string) (model.Deployment, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+deploymentColumns+` FROM deployments WHERE id = ? AND site_id = ?`, deploymentID, siteID)
	return scanDeployment(row)
}

// GetDeploymentByID returns one deployment regardless of site (recovery/worker).
func (s *Store) GetDeploymentByID(ctx context.Context, deploymentID string) (model.Deployment, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+deploymentColumns+` FROM deployments WHERE id = ?`, deploymentID)
	return scanDeployment(row)
}

// FindDeploymentByUploadToken resolves a scoped upload credential.
func (s *Store) FindDeploymentByUploadToken(ctx context.Context, tokenHash []byte) (model.Deployment, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+deploymentColumns+` FROM deployments WHERE upload_token_hash = ?`, tokenHash)
	return scanDeployment(row)
}

// ListDeployments returns the newest deployments of a site.
func (s *Store) ListDeployments(ctx context.Context, siteID string, limit int) ([]model.Deployment, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+deploymentColumns+` FROM deployments WHERE site_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`,
		siteID, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list deployments: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]model.Deployment, 0)
	for rows.Next() {
		dep, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, dep)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate deployments: %w", err)
	}
	return out, nil
}

// MarkUploaded moves pending_upload -> uploaded. It reports false when the
// deployment was not in pending_upload (concurrent or repeated upload).
func (s *Store) MarkUploaded(ctx context.Context, id, sha256 string, size int64, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE deployments SET state = ?, uploaded_sha256 = ?, uploaded_size_bytes = ?, updated_at = ?, last_step = ?
		 WHERE id = ? AND state = ?`,
		model.DeploymentStateUploaded, sha256, size, formatTime(now), "uploaded",
		id, model.DeploymentStatePendingUpload)
	if err != nil {
		return false, fmt.Errorf("storage: mark deployment uploaded: %w", err)
	}
	return affected(res)
}

// BeginValidation moves uploaded -> validating.
func (s *Store) BeginValidation(ctx context.Context, id string, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE deployments SET state = ?, updated_at = ?, last_step = ?
		 WHERE id = ? AND state = ?`,
		model.DeploymentStateValidating, formatTime(now), "validating",
		id, model.DeploymentStateUploaded)
	if err != nil {
		return false, fmt.Errorf("storage: begin validation: %w", err)
	}
	return affected(res)
}

// MarkValidated stores the immutable release metadata and moves
// validating -> ready.
func (s *Store) MarkValidated(ctx context.Context, id string, release model.ReleaseMetadata) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE deployments SET state = ?, manifest_name = ?, bundle_path = ?, public_path = ?,
		    files_checksum = ?, file_count = ?, total_bytes = ?, validation_report = ?, manifest_json = ?,
		    error_code = NULL, error_message = NULL, validated_at = ?, updated_at = ?, last_step = ?
		 WHERE id = ? AND state = ?`,
		model.DeploymentStateReady, release.ManifestName, release.BundlePath, release.PublicPath,
		release.FilesChecksum, release.FileCount, release.TotalBytes, release.Report, release.ManifestJSON,
		formatTime(release.Now), formatTime(release.Now), "ready",
		id, model.DeploymentStateValidating)
	if err != nil {
		return fmt.Errorf("storage: mark deployment validated: %w", err)
	}
	ok, err := affected(res)
	if err != nil {
		return err
	}
	if !ok {
		return model.ErrInvalidState
	}
	return nil
}

// MarkFailed moves a deployment to failed from an expected state.
func (s *Store) MarkFailed(ctx context.Context, id, fromState, code, message, report string, now time.Time) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE deployments SET state = ?, error_code = ?, error_message = ?, validation_report = ?,
		    updated_at = ?, last_step = ?
		 WHERE id = ? AND state = ?`,
		model.DeploymentStateFailed, code, message, report, formatTime(now), "failed",
		id, fromState)
	if err != nil {
		return fmt.Errorf("storage: mark deployment failed: %w", err)
	}
	ok, err := affected(res)
	if err != nil {
		return err
	}
	if !ok {
		return model.ErrInvalidState
	}
	return nil
}

// ActivateDeployment performs the CAS switch of the active release. expectedActive
// is the release the caller saw; the empty string means "no active release".
func (s *Store) ActivateDeployment(ctx context.Context, siteID, deploymentID, expectedActive, rollbackOf string, audit model.AuditEvent, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: begin activate deployment: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var active, previous string
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(active_deployment_id, ''), COALESCE(previous_deployment_id, '') FROM sites WHERE id = ?`,
		siteID).Scan(&active, &previous); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("storage: read site release pointers: %w", err)
	}
	if active != expectedActive {
		return fmt.Errorf("%w: expected active %q, found %q", model.ErrConflict, expectedActive, active)
	}

	var state string
	if err := tx.QueryRowContext(ctx,
		`SELECT state FROM deployments WHERE id = ? AND site_id = ?`, deploymentID, siteID).Scan(&state); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("storage: read deployment state: %w", err)
	}
	switch state {
	case model.DeploymentStateReady, model.DeploymentStateSuperseded:
	case model.DeploymentStateActive:
		// Idempotent repeat of the same activation.
		if active == deploymentID {
			return nil
		}
		return fmt.Errorf("%w: deployment is active for another pointer", model.ErrInvalidState)
	case model.DeploymentStatePublishing:
		return fmt.Errorf("%w: another publish is in progress", model.ErrConflict)
	default:
		return fmt.Errorf("%w: deployment is %s", model.ErrInvalidState, state)
	}

	if active != "" {
		if _, err := tx.ExecContext(ctx,
			`UPDATE deployments SET state = ?, updated_at = ?, last_step = ? WHERE id = ? AND state = ?`,
			model.DeploymentStateSuperseded, formatTime(now), "superseded", active, model.DeploymentStateActive); err != nil {
			return fmt.Errorf("storage: supersede previous deployment: %w", err)
		}
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE deployments SET state = ?, published_at = COALESCE(published_at, ?), updated_at = ?, last_step = ?,
		    rollback_of = CASE WHEN ? = '' THEN rollback_of ELSE ? END
		 WHERE id = ? AND site_id = ?`,
		model.DeploymentStateActive, formatTime(now), formatTime(now), "active",
		rollbackOf, nullableString(rollbackOf), deploymentID, siteID)
	if err != nil {
		return fmt.Errorf("storage: activate deployment: %w", err)
	}
	if ok, err := affected(res); err != nil {
		return err
	} else if !ok {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE sites SET active_deployment_id = ?, previous_deployment_id = ?, updated_at = ? WHERE id = ?`,
		deploymentID, nullableString(active), formatTime(now), siteID); err != nil {
		return fmt.Errorf("storage: switch site active deployment: %w", err)
	}
	if err := insertAudit(ctx, tx, audit); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: commit activate deployment: %w", err)
	}
	return nil
}

// ExpireStaleDeployments marks abandoned uploads/validations as expired and
// returns their IDs so the caller can remove files.
func (s *Store) ExpireStaleDeployments(ctx context.Context, now time.Time, ttl time.Duration) ([]string, error) {
	cutoff := formatTime(now.Add(-ttl))
	rows, err := s.db.QueryContext(ctx,
		`SELECT id FROM deployments
		 WHERE (state IN (?, ?, ?) AND updated_at <= ?)
		    OR (state = ? AND upload_expires_at IS NOT NULL AND upload_expires_at <= ?)`,
		model.DeploymentStatePendingUpload, model.DeploymentStateUploaded, model.DeploymentStateValidating, cutoff,
		model.DeploymentStatePendingUpload, formatTime(now))
	if err != nil {
		return nil, fmt.Errorf("storage: select stale deployments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("storage: scan stale deployment: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate stale deployments: %w", err)
	}
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx,
			`UPDATE deployments SET state = ?, updated_at = ?, last_step = ? WHERE id = ? AND state IN (?, ?, ?)`,
			model.DeploymentStateExpired, formatTime(now), "expired", id,
			model.DeploymentStatePendingUpload, model.DeploymentStateUploaded, model.DeploymentStateValidating); err != nil {
			return nil, fmt.Errorf("storage: expire deployment %s: %w", id, err)
		}
	}
	return ids, nil
}

// ListUnfinishedDeployments returns deployments that may need recovery.
func (s *Store) ListUnfinishedDeployments(ctx context.Context) ([]model.Deployment, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+deploymentColumns+` FROM deployments WHERE state IN (?, ?, ?, ?) ORDER BY created_at`,
		model.DeploymentStatePendingUpload, model.DeploymentStateUploaded,
		model.DeploymentStateValidating, model.DeploymentStatePublishing)
	if err != nil {
		return nil, fmt.Errorf("storage: list unfinished deployments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []model.Deployment
	for rows.Next() {
		dep, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, dep)
	}
	return out, rows.Err()
}

// DeleteDeploymentRow removes one deployment row (files are removed by the
// caller only after this succeeds).
func (s *Store) DeleteDeploymentRow(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM deployments WHERE id = ?`, id); err != nil {
		return fmt.Errorf("storage: delete deployment row: %w", err)
	}
	return nil
}

// ConfirmPublishing finalizes a deployment that was already switched to active
// before a crash (state publishing with sites.active_deployment_id == id).
func (s *Store) ConfirmPublishing(ctx context.Context, id string, now time.Time) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE deployments SET state = ?, published_at = COALESCE(published_at, ?), updated_at = ?, last_step = ?
		 WHERE id = ? AND state = ?`,
		model.DeploymentStateActive, formatTime(now), formatTime(now), "active",
		id, model.DeploymentStatePublishing)
	if err != nil {
		return fmt.Errorf("storage: confirm publishing: %w", err)
	}
	ok, err := affected(res)
	if err != nil {
		return err
	}
	if !ok {
		return model.ErrInvalidState
	}
	return nil
}

// InsertIdempotency records the result of an idempotent operation after it
// succeeded. Duplicate keys from concurrent callers are ignored.
func (s *Store) InsertIdempotency(ctx context.Context, record model.IdempotencyRecord) error {
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO idempotency_keys (principal_id, operation, key, request_hash, status_code, resource_id, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (principal_id, operation, key) DO NOTHING`,
		record.PrincipalID, record.Operation, record.Key, record.RequestHash,
		record.StatusCode, record.ResourceID, formatTime(record.CreatedAt)); err != nil {
		return fmt.Errorf("storage: insert idempotency record: %w", err)
	}
	return nil
}

// SetDeploymentLastStep records a journal step without changing the state.
func (s *Store) SetDeploymentLastStep(ctx context.Context, id, step string, now time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE deployments SET last_step = ?, updated_at = ? WHERE id = ?`, step, formatTime(now), id)
	if err != nil {
		return fmt.Errorf("storage: set deployment step: %w", err)
	}
	return nil
}

func scanDeployment(row rowScanner) (model.Deployment, error) {
	var dep model.Deployment
	var createdAt, updatedAt, validatedAt, publishedAt, expiresAt, uploadExpiresAt string
	if err := row.Scan(&dep.ID, &dep.SiteID, &dep.State, &dep.RequestedSizeBytes, &dep.RequestedSHA256,
		&dep.UploadedSizeBytes, &dep.UploadedSHA256, &dep.ManifestName, &dep.BundlePath, &dep.PublicPath,
		&dep.FilesChecksum, &dep.FileCount, &dep.TotalBytes, &dep.ErrorCode, &dep.ErrorMessage,
		&dep.ValidationReport, &dep.ManifestJSON, &dep.CreatedBy, &createdAt, &updatedAt, &validatedAt, &publishedAt,
		&expiresAt, &dep.UploadTokenHash, &dep.UploadTokenPrefix, &uploadExpiresAt,
		&dep.UploadMaxBytes, &dep.RollbackOf, &dep.LastStep); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Deployment{}, ErrNotFound
		}
		return model.Deployment{}, fmt.Errorf("storage: scan deployment: %w", err)
	}
	var err error
	if dep.CreatedAt, err = parseTime(createdAt); err != nil {
		return model.Deployment{}, err
	}
	if dep.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return model.Deployment{}, err
	}
	if dep.ValidatedAt, err = parseOptionalTime(validatedAt); err != nil {
		return model.Deployment{}, err
	}
	if dep.PublishedAt, err = parseOptionalTime(publishedAt); err != nil {
		return model.Deployment{}, err
	}
	if dep.ExpiresAt, err = parseOptionalTime(expiresAt); err != nil {
		return model.Deployment{}, err
	}
	if dep.UploadExpiresAt, err = parseOptionalTime(uploadExpiresAt); err != nil {
		return model.Deployment{}, err
	}
	return dep, nil
}

func affected(res sql.Result) (bool, error) {
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("storage: rows affected: %w", err)
	}
	return n > 0, nil
}

func timePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return formatTime(*t)
}
