package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"mcp-hosting/internal/platform/model"
)

// NewJob is the write model for enqueuing a durable job.
type NewJob struct {
	ID          string
	Type        string
	Payload     []byte
	MaxAttempts int
	NextRunAt   time.Time
	DedupKey    string
}

// EnqueueJob inserts a pending job. When DedupKey is set and already present, the
// existing job is returned with created=false and nothing is written.
func (s *Store) EnqueueJob(ctx context.Context, job NewJob) (model.Job, bool, error) {
	now := time.Now().UTC()
	if job.NextRunAt.IsZero() {
		job.NextRunAt = now
	}
	maxAttempts := job.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	var dedup any
	if job.DedupKey != "" {
		dedup = job.DedupKey
	}

	res, err := s.db.ExecContext(ctx,
		`INSERT INTO jobs (id, type, payload, state, attempt, max_attempts, next_run_at, dedup_key, created_at, updated_at)
		 VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?, ?)
		 ON CONFLICT DO NOTHING`,
		job.ID, job.Type, string(job.Payload), model.JobStatePending, maxAttempts,
		formatTime(job.NextRunAt), dedup, formatTime(now), formatTime(now))
	if err != nil {
		return model.Job{}, false, fmt.Errorf("storage: enqueue job: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return model.Job{}, false, fmt.Errorf("storage: enqueue job rows: %w", err)
	}
	if affected == 0 {
		if job.DedupKey != "" {
			existing, err := s.jobByDedupKey(ctx, job.DedupKey)
			if err != nil {
				return model.Job{}, false, err
			}
			return existing, false, nil
		}
		return model.Job{}, false, errors.New("storage: enqueue job was ignored unexpectedly")
	}
	created, err := s.GetJob(ctx, job.ID)
	if err != nil {
		return model.Job{}, false, err
	}
	return created, true, nil
}

func (s *Store) jobByDedupKey(ctx context.Context, key string) (model.Job, error) {
	row := s.db.QueryRowContext(ctx, jobSelect+` WHERE dedup_key = ?`, key)
	return scanJob(row)
}

// ClaimJob atomically leases the next due job or a job whose lease expired, which
// is how work is recovered after a crash (ADR-0008).
func (s *Store) ClaimJob(ctx context.Context, now time.Time, lease time.Duration, owner string) (model.Job, bool, error) {
	leaseUntil := now.Add(lease)
	row := s.db.QueryRowContext(ctx,
		`UPDATE jobs
		 SET state = ?, lease_owner = ?, lease_until = ?, attempt = attempt + 1, updated_at = ?
		 WHERE id = (
		     SELECT id FROM jobs
		     WHERE (state = ? AND next_run_at <= ?)
		        OR (state = ? AND lease_until IS NOT NULL AND lease_until <= ?)
		     ORDER BY next_run_at ASC, id ASC
		     LIMIT 1
		 )
		 RETURNING id, type, payload, state, lease_owner, lease_until, attempt, max_attempts,
		           next_run_at, COALESCE(dedup_key, ''), COALESCE(last_error, ''),
		           created_at, updated_at, COALESCE(finished_at, '')`,
		model.JobStateRunning, owner, formatTime(leaseUntil), formatTime(now),
		model.JobStatePending, formatTime(now),
		model.JobStateRunning, formatTime(now))

	job, err := scanJob(row)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return model.Job{}, false, nil
		}
		return model.Job{}, false, fmt.Errorf("storage: claim job: %w", err)
	}
	return job, true, nil
}

// CompleteJob marks a leased job as completed. Losing the lease is ErrConflict.
func (s *Store) CompleteJob(ctx context.Context, id, owner string, now time.Time) error {
	return s.finishJob(ctx, id, owner, model.JobStateCompleted, now, nil, "")
}

// RetryJob returns a leased job to the pending queue with a new run time.
func (s *Store) RetryJob(ctx context.Context, id, owner string, nextRun time.Time, lastError string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE jobs SET state = ?, lease_owner = NULL, lease_until = NULL,
		        next_run_at = ?, last_error = ?, updated_at = ?
		 WHERE id = ? AND lease_owner = ? AND state = ?`,
		model.JobStatePending, formatTime(nextRun), truncateError(lastError), formatTime(time.Now().UTC()),
		id, owner, model.JobStateRunning)
	if err != nil {
		return fmt.Errorf("storage: retry job: %w", err)
	}
	return requireAffected(res, "retry job")
}

// FailJob marks a leased job as permanently failed.
func (s *Store) FailJob(ctx context.Context, id, owner string, now time.Time, lastError string) error {
	return s.finishJob(ctx, id, owner, model.JobStateFailed, now, nil, lastError)
}

func (s *Store) finishJob(ctx context.Context, id, owner, state string, now time.Time, leaseUntil *time.Time, lastError string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE jobs SET state = ?, lease_owner = NULL, lease_until = ?, finished_at = ?,
		        last_error = ?, updated_at = ?
		 WHERE id = ? AND lease_owner = ? AND state = ?`,
		state, leaseUntil, formatTime(now), truncateError(lastError), formatTime(now),
		id, owner, model.JobStateRunning)
	if err != nil {
		return fmt.Errorf("storage: finish job: %w", err)
	}
	return requireAffected(res, "finish job")
}

func requireAffected(res sql.Result, op string) error {
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("storage: %s rows: %w", op, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: %s lost its lease", ErrConflict, op)
	}
	return nil
}

const jobSelect = `SELECT id, type, payload, state, COALESCE(lease_owner, ''), COALESCE(lease_until, ''),
	attempt, max_attempts, next_run_at, COALESCE(dedup_key, ''), COALESCE(last_error, ''),
	created_at, updated_at, COALESCE(finished_at, '') FROM jobs`

// GetJob returns one job by ID.
func (s *Store) GetJob(ctx context.Context, id string) (model.Job, error) {
	row := s.db.QueryRowContext(ctx, jobSelect+` WHERE id = ?`, id)
	return scanJob(row)
}

func scanJob(row rowScanner) (model.Job, error) {
	var job model.Job
	var payload, leaseUntil, nextRunAt, createdAt, updatedAt, finishedAt string
	if err := row.Scan(&job.ID, &job.Type, &payload, &job.State, &job.LeaseOwner, &leaseUntil,
		&job.Attempt, &job.MaxAttempts, &nextRunAt, &job.DedupKey, &job.LastError,
		&createdAt, &updatedAt, &finishedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Job{}, ErrNotFound
		}
		return model.Job{}, fmt.Errorf("storage: scan job: %w", err)
	}
	job.Payload = []byte(payload)

	var err error
	if job.LeaseUntil, err = parseOptionalTime(leaseUntil); err != nil {
		return model.Job{}, err
	}
	if job.NextRunAt, err = parseTime(nextRunAt); err != nil {
		return model.Job{}, err
	}
	if job.CreatedAt, err = parseTime(createdAt); err != nil {
		return model.Job{}, err
	}
	if job.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return model.Job{}, err
	}
	if job.FinishedAt, err = parseOptionalTime(finishedAt); err != nil {
		return model.Job{}, err
	}
	return job, nil
}

func truncateError(msg string) string {
	const max = 512
	if len(msg) > max {
		return msg[:max]
	}
	return msg
}
